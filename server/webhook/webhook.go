// Package webhook sends a server's document events to an HTTP endpoint in
// the format of Hocuspocus's webhook extension (@hocuspocus/extension-
// webhook), so a receiver written for Hocuspocus (a Laravel, Rails or Node
// backend that saves documents, authorizes connections, reacts to
// changes) works with a ygo server unchanged.
//
// Each event is a POST of {"event": ..., "payload": {...}} with the
// X-Hocuspocus-Signature-256 header, the HMAC-SHA256 of the body:
//
//   - change: the document, by default as Hocuspocus's TiptapTransformer
//     writes it (ProseMirrorJSON), sent once changes have paused for
//     Debounce, at the latest DebounceMaxWait after the first, with the
//     context and request of the connection that made the last of them.
//   - connect: sent while a connection is admitted; an answer that is not
//     2xx refuses it, a JSON object answer becomes its context.
//   - disconnect: sent when a connection leaves, with its context.
//   - update (ygo's own): the V1 updates of the change window, merged.
//   - create: sent when a document becomes resident and its first
//     connection is admitted; each empty root the answer names is seeded
//     from its ProseMirror JSON (ProseMirrorToYdoc, server.Options.OnSeed).
//
// Install it on the server's options:
//
//	wh, err := webhook.New(webhook.Config{URL: "https://api.example.com/collab", Secret: secret,
//		Events: []webhook.Event{webhook.Connect, webhook.Change, webhook.Disconnect}})
//	srv := server.New(wh.Options(server.Options{Store: store}))
//
// On shutdown, stop taking connections (http.Server.Shutdown), close each
// document with force so its connections leave through the hooks
// (srv.CloseDocument(ctx, name, true) for each of srv.Stats().Docs), close
// the server, then the webhook, which sends what is still waiting. An
// event that comes after the webhook's Close is not sent.
//
// Where it departs from Hocuspocus 4 (the package's tests compare with
// the extension's own requests): requestHeaders holds the upgrade
// request's headers as Hocuspocus 2 and 3 sent them (4 sends {};
// NoRequestHeaders does that); a failed request is retried; requests of
// one document go one at a time; the format cleanup the server's
// document runs after a change does not replace that change's context;
// create runs beside the first connection's sync instead of before it, so
// a client that syncs meanwhile sees the document empty and then gets the
// seed, which is stored and reported as a change. Changes an instance
// received over the Backplane are sent by the instance their client wrote
// to.
package webhook

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	ygo "github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/server"
)

// Event is the kind of a webhook request, the body's "event".
type Event string

const (
	// Change sends the document after changes to it (Hocuspocus's change).
	Change Event = "change"
	// Connect asks the receiver whether a connection may open its
	// document (Hocuspocus's connect).
	Connect Event = "connect"
	// Disconnect tells the receiver a connection left (Hocuspocus's
	// disconnect).
	Disconnect Event = "disconnect"
	// Update sends the V1 updates of a change window, merged into one,
	// base64 in the payload's "update" (ygo's; Hocuspocus has none).
	Update Event = "update"
	// Create asks the receiver for the content of a document that became
	// resident, and seeds each empty root the answer names (Hocuspocus's
	// create, sent from onLoadDocument).
	Create Event = "create"
)

// Config configures a Webhook. URL is required.
type Config struct {
	// URL receives every request: http or https, with a host.
	URL string
	// Secret is the key of the signature (SignatureHeader). An empty
	// secret signs with an empty key, as Hocuspocus does.
	Secret string
	// Events are the events sent; nil sends Change only, Hocuspocus's
	// default.
	Events []Event
	// Debounce is how long changes to a document must pause before its
	// change and update requests go: 0 is Hocuspocus's 2 seconds, a
	// negative value sends at every change.
	Debounce time.Duration
	// DebounceMaxWait is how long changes may keep a document's requests
	// waiting: a change that comes this long after the first one of its
	// window sends at once. 0 is Hocuspocus's 10 seconds.
	DebounceMaxWait time.Duration
	// Transformer, when set, writes the change payload's document in place
	// of ProseMirrorJSON: it is given a private copy of the document and
	// its result is written as JSON. It is called on the webhook's own
	// goroutine; an error sends nothing for that change.
	Transformer func(d *ygo.Doc) (any, error)
	// NoRequestHeaders sends requestHeaders as {}, as Hocuspocus 4 does
	// (its hooks get a web Request, whose Headers JSON.stringify writes as
	// {}). By default they are the upgrade request's headers, as
	// Hocuspocus 2 and 3 sent them, cookies and Authorization included.
	NoRequestHeaders bool
	// Retries is how many times a change, update or disconnect request
	// that failed (a network error, a timeout, 429 or 5xx) is sent again,
	// after 1, 2, 4... seconds with ±20 % jitter. 0 is 3; a negative value
	// sends once. Connect is never retried: the connection waits for it.
	Retries int
	// Timeout bounds each request. 0 is 10 seconds.
	Timeout time.Duration
	// Client sends the requests; nil uses a new http.Client.
	Client *http.Client
	// Header is added to every request (an Authorization the receiver
	// checks, say).
	Header http.Header
	// Logger gets the lines of requests that failed or were dropped. nil
	// is slog.Default().
	Logger *slog.Logger
	// Schema is the ProseMirror schema a create answer is read against;
	// nil is StarterKitSchema, as Hocuspocus's TiptapTransformer uses.
	Schema *Schema
	// ToYdoc, when set, converts one field of a create answer (its JSON
	// value) into the V1 update of a document holding that root, in place
	// of ProseMirrorToYdoc (Hocuspocus's transformer.toYdoc). An error stops
	// the answer's fields there; the ones before it are seeded.
	ToYdoc func(field string, value json.RawMessage) ([]byte, error)
}

const (
	defaultDebounce = 2 * time.Second
	defaultMaxWait  = 10 * time.Second
	defaultRetries  = 3
	defaultTimeout  = 10 * time.Second
	retryBase       = time.Second
	maxAnswer       = 1 << 20 // the longest connect answer taken
)

// ErrForbidden is what a connection refused by the connect request fails
// with: a Hocuspocus provider gets it as the reason of its
// PermissionDenied, as Hocuspocus sends "Forbidden". errors.Unwrap gives
// the cause.
var ErrForbidden = errors.New("Forbidden")

// errConnectNotJSON is the cause of a refusal whose JSON answer did not
// parse.
var errConnectNotJSON = errors.New("webhook: the connect answer is not JSON")

type refusal struct{ cause error }

func (r refusal) Error() string        { return ErrForbidden.Error() }
func (r refusal) Unwrap() []error      { return []error{ErrForbidden, r.cause} }
func (r refusal) Is(target error) bool { return target == ErrForbidden }

// Webhook sends a server's events. Make one with New, install it with
// Options, and Close it after the server.
type Webhook struct {
	cfg    Config
	events map[Event]bool
	client *http.Client
	log    *slog.Logger
	clk    clock
	backup time.Duration // the first retry's delay

	mu      sync.Mutex
	windows map[string]*window
	lanes   map[string]*lane
	closed  bool
	running sync.WaitGroup

	closing  chan struct{}   // closed when Close begins: ends retry waits
	stop     context.Context // ends the requests in flight when Close gives up
	stopNow  context.CancelFunc
	limiters [numLines]limiter

	// dispatched, in tests, is told of each window sent instead of
	// sending it.
	dispatched func(name string, win *window)
}

// New checks cfg and returns a Webhook.
func New(cfg Config) (*Webhook, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		// Not quoted: the URL can hold credentials (userinfo, a token in
		// its path or query), and this error is often logged.
		return nil, errors.New("webhook: Config.URL must be an http or https URL with a host")
	}
	events := map[Event]bool{}
	if cfg.Events == nil {
		events[Change] = true
	}
	for _, e := range cfg.Events {
		switch e {
		case Change, Connect, Disconnect, Update, Create:
			events[e] = true
		default:
			return nil, fmt.Errorf("webhook: unknown event %q", e)
		}
	}
	if cfg.Debounce == 0 {
		cfg.Debounce = defaultDebounce
	}
	if cfg.DebounceMaxWait == 0 {
		cfg.DebounceMaxWait = defaultMaxWait
	}
	switch {
	case cfg.Retries == 0:
		cfg.Retries = defaultRetries
	case cfg.Retries < 0:
		cfg.Retries = 0
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	w := &Webhook{
		cfg:     cfg,
		events:  events,
		client:  cfg.Client,
		log:     cfg.Logger,
		clk:     realClock{},
		backup:  retryBase,
		windows: map[string]*window{},
		lanes:   map[string]*lane{},
	}
	if w.client == nil {
		w.client = &http.Client{CheckRedirect: checkRedirect}
	}
	if w.log == nil {
		w.log = slog.Default()
	}
	w.closing = make(chan struct{})
	w.stop, w.stopNow = context.WithCancel(context.Background())
	return w, nil
}

// Options returns o with the webhook's hooks added around the ones o has:
// OnChangeFrom (change, update), OnConnectContext (connect) and
// OnDisconnectContext (disconnect), each for the events configured. The
// application's own hooks keep running: an OnConnect or OnConnectContext
// of o runs first, and its error refuses the connection without a
// connect request.
func (w *Webhook) Options(o server.Options) server.Options {
	if w.events[Change] || w.events[Update] {
		prev := o.OnChangeFrom
		o.OnChangeFrom = func(c server.Change) {
			w.changed(c)
			if prev != nil {
				prev(c)
			}
		}
	}
	if w.events[Connect] {
		prevCtx, prev := o.OnConnectContext, o.OnConnect
		o.OnConnect = nil
		o.OnConnectContext = func(ci server.ConnectInfo) (any, error) {
			var app any
			switch {
			case prevCtx != nil:
				v, err := prevCtx(ci)
				if err != nil {
					return nil, err
				}
				app = v
			case prev != nil:
				if err := prev(ci.ConnID, ci.DocName, ci.Request); err != nil {
					return nil, err
				}
			}
			answer, err := w.connect(ci)
			if err != nil {
				return nil, err
			}
			return mergeContext(answerContext(answer), app), nil
		}
	}
	if w.events[Create] {
		prev := o.OnSeed
		o.OnSeed = func(ctx context.Context, info server.SeedInfo) ([]server.Seed, error) {
			// The webhook's seeds first, as Hocuspocus runs its extensions
			// before the configured hook; the application's hook reads
			// the document with them in it (a private copy), and its
			// seeds are applied after them, each into a root still empty
			// then.
			seeds := w.create(ctx, info)
			if prev != nil {
				if len(seeds) > 0 && info.Doc != nil {
					info.Doc = info.Doc.Seeded(seeds)
				}
				more, err := prev(ctx, info)
				if err != nil {
					return seeds, err
				}
				seeds = append(seeds, more...)
			}
			return seeds, nil
		}
	}
	if w.events[Disconnect] {
		prev := o.OnDisconnectContext
		o.OnDisconnectContext = func(di server.DisconnectInfo) {
			if prev != nil {
				prev(di)
			}
			w.disconnected(di)
		}
	}
	return o
}

// mergeContext is the context of a connection the connect answer
// admitted: Hocuspocus spreads each hook's result into the context, the
// server's own hooks after its extensions', so the application's keys win
// over the answer's. A context of the application's that is not a
// map[string]any cannot be spread: it is kept as it is.
func mergeContext(answer map[string]any, app any) any {
	switch a := app.(type) {
	case nil:
		return answer
	case map[string]any:
		for k, v := range a {
			answer[k] = v
		}
		return answer
	}
	return app
}

// window is a document's change window: what its next change and update
// requests carry.
type window struct {
	gen     uint64
	start   time.Time
	timer   stopper
	ref     *server.DocRef
	context any
	request *http.Request
	client  bool // context and request are a client change's
	updates [][]byte
}

// isFollowUp reports a change the server's document made itself after an
// update (the format cleanup): SourceServer with no origin.
func isFollowUp(c server.Change) bool {
	return c.Source == server.SourceServer && c.Origin == nil
}

// changed records a change in its document's window, as Hocuspocus's
// onChange and debounce do.
func (w *Webhook) changed(c server.Change) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || c.Doc == nil {
		return
	}
	now := w.clk.now()
	win := w.windows[c.DocName]
	if win == nil {
		win = &window{start: now}
		w.windows[c.DocName] = win
	}
	win.ref = c.Doc
	if follow := isFollowUp(c); !follow || !win.client {
		win.context, win.request, win.client = c.Context, c.Request, !follow
	}
	if w.events[Update] && len(c.Update) > 0 {
		win.updates = w.boundUpdates(c.DocName, append(win.updates, append([]byte(nil), c.Update...)))
	}
	if win.timer != nil {
		win.timer.Stop()
		win.timer = nil
	}
	win.gen++
	if w.cfg.Debounce < 0 || now.Sub(win.start) >= w.cfg.DebounceMaxWait {
		delete(w.windows, c.DocName)
		w.dispatchLocked(c.DocName, win)
		return
	}
	name, gen := c.DocName, win.gen
	win.timer = w.clk.afterFunc(w.cfg.Debounce, func() { w.fire(name, win, gen) })
}

// fire sends a window whose debounce ran out, unless a later change took
// it over.
func (w *Webhook) fire(name string, win *window, gen uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.windows[name] != win || win.gen != gen {
		return
	}
	delete(w.windows, name)
	w.dispatchLocked(name, win)
}

// lane holds a document's requests that wait for the one in flight:
// they go one at a time, in the order they were queued.
type lane struct {
	queue []*delivery
	busy  bool
	// wake is signalled, under Webhook.mu, when a request is queued, so
	// a wait between retries can see whether it makes the failing one
	// moot (mootLocked).
	wake chan struct{}
	// delay is the wait after the lane's last failure (doubling up to
	// maxBackoff), 0 after a success, and retryAt when it ends: a
	// receiver that keeps failing is not sent each new window at once. A
	// lane whose wait has not ended stays in Webhook.lanes when it runs
	// out of requests, so the next one still waits.
	delay   time.Duration
	retryAt time.Time
}

// delivery is one request to send.
type delivery struct {
	event   Event
	doc     string
	ref     *server.DocRef
	context any
	request *http.Request
	updates [][]byte
	body    []byte // disconnect: written when queued
}

func (w *Webhook) dispatchLocked(name string, win *window) {
	if w.dispatched != nil {
		w.dispatched(name, win)
		return
	}
	if w.events[Change] {
		w.queueLocked(&delivery{event: Change, doc: name, ref: win.ref, context: win.context, request: win.request})
	}
	if w.events[Update] && len(win.updates) > 0 {
		w.queueLocked(&delivery{event: Update, doc: name, context: win.context, request: win.request, updates: win.updates})
	}
}

// lastQueued is the index of the last request of event in queue, -1 for
// none.
func lastQueued(queue []*delivery, event Event) int {
	for i := len(queue) - 1; i >= 0; i-- {
		if queue[i].event == event {
			return i
		}
	}
	return -1
}

// queueLocked adds d to its document's lane: a change takes the place of
// a change still waiting (it carries a newer state) at the end of the
// queue, an update is merged into one still waiting, a disconnect waits
// its turn. It starts the lane's goroutine when none runs.
func (w *Webhook) queueLocked(d *delivery) {
	l := w.lanes[d.doc]
	if l == nil {
		l = &lane{wake: make(chan struct{}, 1)}
		w.lanes[d.doc] = l
	}
	switch i := lastQueued(l.queue, d.event); {
	case d.event == Change && i >= 0:
		l.queue = append(l.queue[:i:i], l.queue[i+1:]...)
		l.queue = append(l.queue, d)
	case d.event == Update && i >= 0:
		q := l.queue[i]
		q.updates = w.boundUpdates(d.doc, append(q.updates, d.updates...))
		q.context, q.request = d.context, d.request
	default:
		l.queue = append(l.queue, d)
	}
	select {
	case l.wake <- struct{}{}:
	default:
	}
	if !l.busy {
		l.busy = true
		w.running.Add(1)
		go w.runLane(d.doc, l)
	}
}

func (w *Webhook) runLane(doc string, l *lane) {
	defer w.running.Done()
	for {
		w.mu.Lock()
		if len(l.queue) == 0 {
			l.busy = false
			if w.lanes[doc] == l {
				if rest := l.retryAt.Sub(w.clk.now()); l.delay > 0 && rest > 0 {
					// Kept until its wait ends, so a request queued
					// meanwhile still waits; then let go.
					w.clk.afterFunc(rest, func() { w.retire(doc, l) })
				} else {
					delete(w.lanes, doc)
				}
			}
			w.mu.Unlock()
			return
		}
		pause := time.Duration(0)
		if l.delay > 0 {
			pause = l.retryAt.Sub(w.clk.now())
		}
		w.mu.Unlock()
		if pause > 0 && !w.pause(pause) {
			// Closing: what waits goes now, once.
			w.mu.Lock()
			l.delay = 0
			w.mu.Unlock()
			continue
		}
		w.mu.Lock()
		d := l.queue[0]
		l.queue[0] = nil
		l.queue = l.queue[1:]
		w.mu.Unlock()
		ok := w.deliver(l, d)
		w.mu.Lock()
		switch {
		case ok:
			l.delay = 0
		case l.delay == 0:
			l.delay = w.backup
		case l.delay < maxBackoff:
			l.delay *= 2
		}
		l.retryAt = w.clk.now().Add(l.delay)
		w.mu.Unlock()
	}
}

// retire lets go of a lane kept for its wait, unless it took a request
// since.
func (w *Webhook) retire(doc string, l *lane) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lanes[doc] == l && !l.busy && len(l.queue) == 0 {
		delete(w.lanes, doc)
	}
}

// maxBackoff bounds a lane's wait after failures.
const maxBackoff = time.Minute

// deliver writes d's body once and sends it, again after a failure that
// may pass, until it succeeds, the retries are spent, or a newer change of
// the document waiting makes a failing change moot (it carries a newer
// state; an update or a disconnect is never moot: its bytes are its own).
// It reports false after a failure that may pass, which makes the lane
// back off.
func (w *Webhook) deliver(l *lane, d *delivery) bool {
	body, err := w.body(d)
	if err != nil {
		w.logf(lineNotWritten, slog.LevelError, "webhook request not written", d, slog.String("err", err.Error()))
		return true // nothing to retry: the receiver is not at fault
	}
	sig := sign(w.cfg.Secret, body)
	delay := w.backup
	for attempt := 0; ; attempt++ {
		status, _, _, err := w.post(w.stop, body, sig, false)
		if err == nil && status >= 200 && status < 300 {
			return true
		}
		retry := err != nil || status == http.StatusTooManyRequests || status >= 500
		w.mu.Lock()
		stopping := w.closed
		moot := retry && w.mootLocked(l, d)
		w.mu.Unlock()
		if moot {
			return false
		}
		if !retry || stopping || attempt >= w.cfg.Retries {
			attrs := []slog.Attr{slog.Int("attempts", attempt+1)}
			if err != nil {
				attrs = append(attrs, slog.String("err", err.Error()))
			} else {
				attrs = append(attrs, slog.Int("status", status))
			}
			w.logf(lineFailed, slog.LevelWarn, "webhook request failed", d, attrs...)
			// A refusal (4xx) is the receiver's answer to this request,
			// not a sign it is down: the lane does not back off for it.
			return !retry
		}
		jitter := time.Duration((rand.Float64()*0.4 - 0.2) * float64(delay))
		switch w.wait(l, d, delay+jitter) {
		case waitClosing:
			w.logf(lineFailed, slog.LevelWarn, "webhook request failed", d, slog.Int("attempts", attempt+1), slog.String("err", "closed before a retry"))
			return false
		case waitMoot:
			return false
		}
		delay *= 2
	}
}

// mootLocked reports whether a newer request in l makes d moot: a change
// waiting behind a change. When it does not, it takes the lane's queue
// signal, so a wait that follows hears only of requests queued after this
// look (queueLocked signals under the same lock).
func (w *Webhook) mootLocked(l *lane, d *delivery) bool {
	if d.event == Change && lastQueued(l.queue, Change) >= 0 {
		return true
	}
	select {
	case <-l.wake:
	default:
	}
	return false
}

type waitEnd int

const (
	waitDone waitEnd = iota
	waitClosing
	waitMoot
)

// wait waits dur before d is sent again: to its end, unless the webhook
// closes or a request queued meanwhile makes d moot. A request queued that
// does not (a disconnect, an update) leaves the wait as it was.
func (w *Webhook) wait(l *lane, d *delivery, dur time.Duration) waitEnd {
	done := make(chan struct{})
	t := w.clk.afterFunc(dur, func() { close(done) })
	defer t.Stop()
	for {
		select {
		case <-done:
			return waitDone
		case <-w.closing:
			return waitClosing
		case <-l.wake:
			w.mu.Lock()
			moot := w.mootLocked(l, d)
			w.mu.Unlock()
			if moot {
				return waitMoot
			}
		}
	}
}

// pause waits a lane's backoff before its next request; false when the
// webhook closes.
func (w *Webhook) pause(dur time.Duration) bool {
	done := make(chan struct{})
	t := w.clk.afterFunc(dur, func() { close(done) })
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-w.closing:
		return false
	}
}

// maxPending is the most update bytes a document keeps waiting (in its
// window and its queue): past it they are merged, and when the merge is
// still past it the oldest are dropped, with a line. A variable so tests
// can lower it.
var maxPending = 16 << 20

// boundUpdates keeps updates under maxPending.
func (w *Webhook) boundUpdates(doc string, updates [][]byte) [][]byte {
	size := 0
	for _, u := range updates {
		size += len(u)
	}
	if size <= maxPending {
		return updates
	}
	if merged, err := ygo.MergeUpdates(updates); err == nil && len(merged) <= maxPending {
		return [][]byte{merged}
	}
	dropped := 0
	for len(updates) > 1 && size > maxPending {
		size -= len(updates[0])
		updates[0] = nil
		updates = updates[1:]
		dropped++
	}
	if size > maxPending {
		dropped += len(updates)
		updates = nil
	}
	w.logf(lineFailed, slog.LevelWarn, "webhook request failed", &delivery{event: Update, doc: doc}, slog.Int("dropped", dropped), slog.String("err", "more update bytes waiting than the limit"))
	return updates
}

// body writes a delivery's request body.
func (w *Webhook) body(d *delivery) ([]byte, error) {
	if d.body != nil {
		return d.body, nil
	}
	req := requestInfoOf(d.request, w.cfg.NoRequestHeaders)
	ctx, ok := contextJSON(d.context)
	if !ok {
		w.logf(lineContext, slog.LevelWarn, "webhook context not written", d)
	}
	switch d.event {
	case Change:
		document, err := w.document(d.ref)
		if err != nil {
			return nil, err
		}
		return changeBody(d.doc, document, ctx, req), nil
	case Update:
		merged, err := ygo.MergeUpdates(d.updates)
		if err != nil {
			return nil, err
		}
		return updateBody(d.doc, merged, ctx, req), nil
	}
	return nil, fmt.Errorf("webhook: no body for %q", d.event)
}

// document is a change payload's document: the copy's state now.
func (w *Webhook) document(ref *server.DocRef) ([]byte, error) {
	if w.cfg.Transformer == nil {
		var out []byte
		var err error
		ref.Read(func(t *doc.Transaction) { out, err = proseMirror(t) })
		return out, err
	}
	d := ygo.NewDoc()
	if err := ygo.ApplyUpdate(d, ref.State()); err != nil {
		return nil, err
	}
	v, err := w.cfg.Transformer(d)
	if err != nil {
		return nil, err
	}
	if _, err := json.Marshal(v); err != nil {
		return nil, err
	}
	return anyval.AppendStringify(nil, v), nil
}

// connect sends a connect request and returns the answer: parsed JSON
// when the answer says it is JSON and is not empty, else its text. Any
// failure is a refusal (ErrForbidden), as the extension throws Forbidden.
func (w *Webhook) connect(ci server.ConnectInfo) (any, error) {
	body := connectBody(ci.DocName, requestInfoOf(ci.Request, w.cfg.NoRequestHeaders))
	ctx := context.Background()
	if ci.Request != nil {
		ctx = ci.Request.Context()
	}
	status, header, answer, err := w.post(ctx, body, sign(w.cfg.Secret, body), true)
	switch {
	case err == nil && (status < 200 || status > 299):
		err = fmt.Errorf("webhook: connect answered %d", status)
	case err == nil && len(answer) > maxAnswer:
		err = fmt.Errorf("webhook: the connect answer is longer than %d bytes", maxAnswer)
	}
	if err != nil {
		w.logf(lineRefused, slog.LevelInfo, "webhook refused a connection", &delivery{event: Connect, doc: ci.DocName}, slog.String("err", err.Error()))
		return nil, refusal{cause: err}
	}
	text := answerText(answer)
	if strings.Contains(header.Get("Content-Type"), "application/json") && text != "" {
		var v any
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			// Not the decoder's text: it quotes the answer.
			w.logf(lineRefused, slog.LevelInfo, "webhook refused a connection", &delivery{event: Connect, doc: ci.DocName}, slog.String("err", errConnectNotJSON.Error()))
			return nil, refusal{cause: errConnectNotJSON}
		}
		return v, nil
	}
	return text, nil
}

// create sends the create request of a document that became resident and
// converts its answer, as Hocuspocus's onLoadDocument does: for each key of
// the answer in JavaScript's for...in order (an object's keys, an array's
// and a string's indexes) whose root is empty, the value converted
// (ToYdoc, or ProseMirrorToYdoc with Schema). A failed request, an answer
// other than 2xx or a falsy answer seeds nothing; a conversion error stops
// the loop, keeping the seeds before it. Every failure is logged, none
// stops the document (Hocuspocus logs and goes on).
func (w *Webhook) create(ctx context.Context, info server.SeedInfo) []server.Seed {
	d := &delivery{event: Create, doc: info.DocName}
	body := createBody(info.DocName, requestInfoOf(info.Request, w.cfg.NoRequestHeaders))
	status, header, answer, err := w.post(ctx, body, sign(w.cfg.Secret, body), true)
	switch {
	case err == nil && (status < 200 || status > 299):
		err = fmt.Errorf("webhook: create answered %d", status)
	case err == nil && len(answer) > maxAnswer:
		err = fmt.Errorf("webhook: the create answer is longer than %d bytes", maxAnswer)
	}
	if err != nil {
		w.logf(lineFailed, slog.LevelWarn, "webhook request failed", d, slog.String("err", err.Error()))
		return nil
	}
	var value any = answerText(answer)
	if strings.Contains(header.Get("Content-Type"), "application/json") && value != "" {
		if value, err = anyval.ParseJSON([]byte(value.(string))); err != nil {
			w.logf(lineFailed, slog.LevelWarn, "webhook request failed", d, slog.String("err", "webhook: the create answer is not JSON"))
			return nil
		}
	}
	if !truthy(value) {
		return nil
	}
	keys, vals := forInFields(value)
	var seeds []server.Seed
	for _, k := range keys {
		empty := true
		info.Doc.Read(func(txn *doc.Transaction) {
			br := txn.RootBranches()[k]
			empty = br == nil || (br.Start == nil && len(br.Map) == 0)
		})
		if !empty {
			continue
		}
		u, err := w.toYdoc(info.DocName, k, vals[k])
		if err != nil {
			w.logf(lineNotSeeded, slog.LevelWarn, "webhook create answer not seeded", d, slog.String("field", cut(k, 256)), slog.String("err", err.Error()))
			break
		}
		seeds = append(seeds, server.Seed{Root: k, Update: u})
	}
	return seeds
}

// forInFields are the keys for...in visits on a create answer and their
// values: an object's keys (in JavaScript's order, as anyval.ParseJSON
// keeps them), an array's indexes, a string's (each a one-unit string).
func forInFields(v any) ([]string, map[string]any) {
	switch x := v.(type) {
	case *anyval.Object:
		return x.Keys, x.Vals
	case []any:
		keys := make([]string, len(x))
		vals := make(map[string]any, len(x))
		for i, el := range x {
			keys[i] = strconv.Itoa(i)
			vals[keys[i]] = el
		}
		return keys, vals
	case string:
		units := wtf8Units(x)
		keys := make([]string, len(units))
		vals := make(map[string]any, len(units))
		for i, u := range units {
			keys[i] = strconv.Itoa(i)
			vals[keys[i]] = u
		}
		return keys, vals
	}
	return nil, nil
}

// wtf8Units is a JavaScript string held as WTF-8 (anyval.ParseJSON's form)
// split into its UTF-16 code units, each a one-unit string in the same
// form: a character beyond the BMP gives its two surrogates, as s[i] does
// in JavaScript, and a lone surrogate stays itself.
func wtf8Units(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		if _, ok := surrogate(s, i); ok {
			out = append(out, s[i:i+3])
			i += 3
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		if r1, r2 := utf16.EncodeRune(r); r1 != utf8.RuneError || r2 != utf8.RuneError {
			// utf8 refuses to write a surrogate: its three WTF-8 bytes.
			for _, h := range []rune{r1, r2} {
				out = append(out, string([]byte{0xE0 | byte(h>>12), 0x80 | byte(h>>6)&0x3F, 0x80 | byte(h)&0x3F}))
			}
		} else {
			out = append(out, s[i:i+n])
		}
		i += n
	}
	return out
}

// toYdoc converts one field of a create answer. With ToYdoc unset it is
// ProseMirrorToYdoc with a client ID taken from the seed's own bytes (built
// first with a fixed ID, then hashed: 53 bits, bit 52 set), so two servers
// converting the same answer seed the same items, which the second apply
// of either then finds known.
func (w *Webhook) toYdoc(docName, field string, v any) ([]byte, error) {
	if w.cfg.ToYdoc != nil {
		return w.cfg.ToYdoc(field, json.RawMessage(anyval.AppendStringify(nil, v)))
	}
	if !truthy(v) {
		// TiptapTransformer.toYdoc throws before Node.fromJSON reads it.
		return nil, errors.New("webhook: an empty or invalid document passed to the transformer")
	}
	// The parsed value itself, as Hocuspocus passes it: -0 and an
	// Infinity would not survive JSON text.
	probe, err := proseMirrorValueToYdoc(w.cfg.Schema, field, v, seedProbeClient)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(append([]byte(docName+"\x00"), probe...))
	id := binary.BigEndian.Uint64(sum[:8])&(1<<52-1) | 1<<52
	return proseMirrorValueToYdoc(w.cfg.Schema, field, v, id)
}

// seedProbeClient is the client ID a seed is first built with, to take its
// own ID from its bytes.
const seedProbeClient = 1

// disconnected queues a disconnect request.
func (w *Webhook) disconnected(di server.DisconnectInfo) {
	d := &delivery{event: Disconnect, doc: di.DocName}
	ctx, ok := contextJSON(di.Context)
	if !ok {
		w.logf(lineContext, slog.LevelWarn, "webhook context not written", d)
	}
	d.body = disconnectBody(di.DocName, ctx, requestInfoOf(di.Request, w.cfg.NoRequestHeaders))
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.queueLocked(d)
}

// post sends one request. With answer it returns up to maxAnswer bytes of
// the answer; otherwise the answer is read and dropped. Its errors name
// the kind of failure only (requestError): their text never holds the URL.
func (w *Webhook) post(ctx context.Context, body []byte, sig string, answer bool) (int, http.Header, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, w.cfg.Timeout)
	defer cancel()
	stop := context.AfterFunc(w.stop, cancel)
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, requestError(err, false)
	}
	for k, vs := range w.cfg.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SignatureHeader, sig)
	resp, err := w.client.Do(req)
	if err != nil {
		return 0, nil, nil, requestError(err, false)
	}
	defer resp.Body.Close()
	var out []byte
	if answer {
		// One byte more than the limit, so a longer answer shows.
		out, err = io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
		if err != nil {
			return 0, nil, nil, requestError(err, true)
		}
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAnswer))
	}
	return resp.StatusCode, resp.Header, out, nil
}

// Close sends the change and update requests still waiting for their
// debounce at once, waits for the requests in flight (a failed one is not
// retried from now on), and takes no event after. When ctx ends first,
// the requests still running are cancelled and ctx's error returned.
// Close the server's documents and the server first (see the package
// documentation): their connections' last changes and disconnects come
// through them.
func (w *Webhook) Close(ctx context.Context) error {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.closing)
		for name, win := range w.windows {
			if win.timer != nil {
				win.timer.Stop()
			}
			delete(w.windows, name)
			w.dispatchLocked(name, win)
		}
	}
	w.mu.Unlock()
	done := make(chan struct{})
	go func() {
		w.running.Wait()
		close(done)
	}()
	select {
	case <-done:
		w.stopNow()
		return nil
	case <-ctx.Done():
		w.stopNow()
		<-done
		return ctx.Err()
	}
}
