package webhook

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	ygo "github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/encoding"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/internal/types"
	"github.com/Deln0r/ygo/server"
	"github.com/Deln0r/ygo/server/backplane"
)

// fakeClock is a clock tests move by hand.
type fakeClock struct {
	mu     sync.Mutex
	t      time.Time
	seq    int
	timers []*fakeTimer
}

type fakeTimer struct {
	c       *fakeClock
	at      time.Time
	seq     int
	f       func()
	stopped bool
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_000_000, 0)} }

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) afterFunc(d time.Duration, f func()) stopper {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	t := &fakeTimer{c: c, at: c.t.Add(d), seq: c.seq, f: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped
	t.stopped = true
	return was
}

// pending is the number of timers set and not fired or stopped.
func (c *fakeClock) pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if !t.stopped {
			n++
		}
	}
	return n
}

// lastSeq is the number of the newest timer set.
func (c *fakeClock) lastSeq() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seq
}

// pendingAfter is the number of timers set after the one numbered seq and
// not fired or stopped.
func (c *fakeClock) pendingAfter(seq int) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if !t.stopped && t.seq > seq {
			n++
		}
	}
	return n
}

// advance moves the clock to to, firing the timers due on the way in
// order, each at its own time.
func (c *fakeClock) advance(to time.Time) {
	for {
		c.mu.Lock()
		sort.SliceStable(c.timers, func(i, j int) bool {
			if !c.timers[i].at.Equal(c.timers[j].at) {
				return c.timers[i].at.Before(c.timers[j].at)
			}
			return c.timers[i].seq < c.timers[j].seq
		})
		var next *fakeTimer
		for len(c.timers) > 0 {
			t := c.timers[0]
			if t.stopped {
				c.timers = c.timers[1:]
				continue
			}
			if t.at.After(to) {
				break
			}
			c.timers = c.timers[1:]
			next = t
			break
		}
		if next == nil {
			c.t = to
			c.mu.Unlock()
			return
		}
		next.stopped = true
		c.t = next.at
		c.mu.Unlock()
		next.f()
	}
}

func (c *fakeClock) add(d time.Duration) { c.advance(c.now().Add(d)) }

// TestDebounce_Fixtures: a document's change windows close when
// Hocuspocus's own debounce sends, run on the same virtual clock: after
// Debounce without a change, or at once for a change DebounceMaxWait
// after the window's first, carrying the last change's data.
func TestDebounce_Fixtures(t *testing.T) {
	f := loadFixtures(t)
	for _, sc := range f.Debounces {
		w, err := New(Config{URL: "http://x.invalid/", Debounce: time.Duration(sc.Debounce) * time.Millisecond, DebounceMaxWait: time.Duration(sc.MaxWait) * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		clk := newFakeClock()
		base := clk.now()
		w.clk = clk
		type sent struct {
			at   int64
			last int
		}
		var got []sent
		w.dispatched = func(_ string, win *window) {
			got = append(got, sent{clk.now().Sub(base).Milliseconds(), win.context.(int)})
		}
		for i, at := range sc.Calls {
			clk.advance(base.Add(time.Duration(at) * time.Millisecond))
			w.changed(server.Change{DocName: "doc", Context: i, Doc: &server.DocRef{}, Source: server.SourceConnection})
		}
		clk.add(time.Hour)
		want := make([]sent, len(sc.Sent))
		for i, s := range sc.Sent {
			want[i] = sent{s.At, s.Last}
		}
		if len(got) != len(want) {
			t.Fatalf("debounce %d max %d calls %v: sent %v, want %v", sc.Debounce, sc.MaxWait, sc.Calls, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("debounce %d max %d calls %v: sent %v, want %v", sc.Debounce, sc.MaxWait, sc.Calls, got, want)
			}
		}
	}
}

// received is one request the test receiver got.
type received struct {
	event     string
	body      []byte
	signature string
	header    http.Header
}

// receiver is an HTTP endpoint that records what it gets and answers
// with answer (200 and no body when nil).
type receiver struct {
	*httptest.Server
	mu     sync.Mutex
	got    []received
	answer func(event string, n int) (status int, contentType, body string)
	arrive chan struct{}
	// stop is closed when the test ends, before the server closes: an
	// answer held on a channel (block) lets go then, so a test that
	// failed does not hang in the server's Close.
	stop chan struct{}
}

// block waits for ch, or the end of the test.
func (r *receiver) block(ch chan struct{}) {
	select {
	case <-ch:
	case <-r.stop:
	}
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{arrive: make(chan struct{}, 1024), stop: make(chan struct{})}
	r.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var env struct {
			Event string `json:"event"`
		}
		_ = json.Unmarshal(body, &env)
		r.mu.Lock()
		r.got = append(r.got, received{env.Event, body, req.Header.Get(SignatureHeader), req.Header.Clone()})
		n := 0
		for _, g := range r.got {
			if g.event == env.Event {
				n++
			}
		}
		answer := r.answer
		r.mu.Unlock()
		status, ctype, out := 200, "", ""
		if answer != nil {
			status, ctype, out = answer(env.Event, n)
		}
		if ctype != "" {
			rw.Header().Set("Content-Type", ctype)
		}
		rw.WriteHeader(status)
		_, _ = io.WriteString(rw, out)
		r.arrive <- struct{}{}
	}))
	t.Cleanup(r.Close)
	t.Cleanup(func() { close(r.stop) }) // runs first
	return r
}

func (r *receiver) events(event string) []received {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []received
	for _, g := range r.got {
		if g.event == event {
			out = append(out, g)
		}
	}
	return out
}

// wait waits until the receiver holds n requests of event.
func (r *receiver) wait(t *testing.T, event string, n int) []received {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := r.events(event); len(got) >= n {
			return got
		}
		select {
		case <-r.arrive:
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("%d %s requests, want %d", len(r.events(event)), event, n)
	return nil
}

// startServer runs a ygo server with the webhook installed.
func startServer(t *testing.T, w *Webhook, opts server.Options) (string, *server.Server) {
	t.Helper()
	s := server.New(w.Options(opts))
	hs := httptest.NewServer(s.Handler())
	t.Cleanup(func() {
		hs.Close()
		_ = s.Close(context.Background())
		_ = w.Close(context.Background())
	})
	return "ws://" + strings.TrimPrefix(hs.URL, "http://"), s
}

// client is a y-websocket client of a test.
type client struct {
	ws  *websocket.Conn
	ctx context.Context
}

func dial(t *testing.T, url string) *client {
	t.Helper()
	c := dialRaw(t, url)
	ws, ctx := c.ws, c.ctx
	go func() {
		for {
			if _, _, err := ws.Read(ctx); err != nil {
				return
			}
		}
	}()
	return c
}

// dialRaw is dial without the reader that drains what the server sends:
// the test reads it.
func dialRaw(t *testing.T, url string) *client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	ws, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	return &client{ws, ctx}
}

func (c *client) send(t *testing.T, frame []byte) {
	t.Helper()
	if err := c.ws.Write(c.ctx, websocket.MessageBinary, frame); err != nil {
		t.Fatal(err)
	}
}

// editor makes the updates of one writer's edits to a nested text.
type editor struct {
	d *ygo.Doc
}

func newEditor(clientID uint64) *editor {
	return &editor{d: ygo.NewDocWithOptions(ygo.Options{ClientID: clientID})}
}

// paragraph appends a paragraph with text to the fragment "default" and
// returns the update.
func (e *editor) paragraph(text string) []byte {
	var u []byte
	off := e.d.OnUpdate(func(b []byte, _ any) { u = append([]byte(nil), b...) })
	defer off()
	f := types.NewXmlFragment(e.d.Branch("default"))
	txn := e.d.WriteTxn()
	p := f.InsertXmlElement(txn, f.Length(), "paragraph")
	x := p.InsertXmlText(txn, 0)
	_ = x.Insert(txn, 0, text)
	txn.Commit()
	return u
}

// documentOf is the document a change body carries.
func documentOf(t *testing.T, body []byte) string {
	t.Helper()
	var env struct {
		Payload struct {
			Document json.RawMessage `json:"document"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	return string(env.Payload.Document)
}

func payload(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var env struct {
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatal(err)
	}
	return env.Payload
}

// TestLive_Hocuspocus: a Hocuspocus provider's session with a ygo server
// gives the requests a running Hocuspocus 4 server sent for the same
// session (fixtures "live"): the connect request byte for byte with its
// signature, the change and disconnect requests with the same values.
func TestLive_Hocuspocus(t *testing.T) {
	f := loadFixtures(t)
	rcv := newReceiver(t)
	rcv.answer = func(event string, _ int) (int, string, string) {
		if event == "connect" {
			return 200, "application/json", f.Live.ConnectAnswer
		}
		return 200, "", ""
	}
	w, err := New(Config{URL: rcv.URL, Secret: f.Secret, Debounce: -1, NoRequestHeaders: true, Events: []Event{Connect, Change, Disconnect}})
	if err != nil {
		t.Fatal(err)
	}
	url, _ := startServer(t, w, server.Options{})
	// The handler serves Hocuspocus sessions at an empty document name.
	c := dial(t, url+"/"+f.Live.Query)
	key := f.Live.DocumentName
	c.send(t, append(syncpkg.EncodeRoute(key), syncpkg.EncodeAuthToken("tok")...))
	rcv.wait(t, "connect", 1)
	c.send(t, append(syncpkg.EncodeRoute(key), syncpkg.EncodeSyncStep1([]byte{0})...))
	c.send(t, append(syncpkg.EncodeRoute(key), syncpkg.EncodeSyncUpdate(mustHex(t, f.BodyState))...))
	rcv.wait(t, "change", 1)
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	rcv.wait(t, "disconnect", 1)

	byEvent := map[string]request{}
	for _, r := range f.Live.Requests {
		var env struct {
			Event string `json:"event"`
		}
		_ = json.Unmarshal([]byte(r.Body), &env)
		byEvent[env.Event] = r
	}
	connect := rcv.events("connect")[0]
	if string(connect.body) != byEvent["connect"].Body || connect.signature != byEvent["connect"].Signature {
		t.Fatalf("connect\n got  %s %s\n want %s %s", connect.body, connect.signature, byEvent["connect"].Body, byEvent["connect"].Signature)
	}
	if ct := connect.header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type %q", ct)
	}
	sameBody(t, "change", string(rcv.events("change")[0].body), byEvent["change"].Body)
	sameBody(t, "disconnect", string(rcv.events("disconnect")[0].body), byEvent["disconnect"].Body)
	for _, ev := range []string{"connect", "change", "disconnect"} {
		g := rcv.events(ev)[0]
		if !VerifySignature(g.body, f.Secret, g.signature) {
			t.Fatalf("%s: the signature does not verify", ev)
		}
	}
}

// TestChange_WindowAndLatestState: changes within the debounce go as one
// change request, sent when they pause, with the document as it is then
// and the context of the connection that made the last change.
func TestChange_WindowAndLatestState(t *testing.T) {
	rcv := newReceiver(t)
	w, _ := New(Config{URL: rcv.URL})
	clk := newFakeClock()
	w.clk = clk
	url, _ := startServer(t, w, server.Options{OnConnectContext: func(ci server.ConnectInfo) (any, error) {
		return map[string]any{"user": ci.Request.URL.Query().Get("user")}, nil
	}})
	a, b := dial(t, url+"/doc?user=ann"), dial(t, url+"/doc?user=bob")
	ea, eb := newEditor(1), newEditor(2)
	ua := ea.paragraph("one")
	if err := ygo.ApplyUpdate(eb.d, ua); err != nil {
		t.Fatal(err)
	}
	a.send(t, syncpkg.EncodeSyncUpdate(ua))
	waitPending(t, clk, 1)
	clk.add(time.Second)
	b.send(t, syncpkg.EncodeSyncUpdate(eb.paragraph("two")))
	waitFor(t, func() bool { return clk.pending() == 1 && w.windowGen("doc") == 2 })
	clk.add(1999 * time.Millisecond)
	if n := len(rcv.events("change")); n != 0 {
		t.Fatalf("%d change requests before the pause ended", n)
	}
	clk.add(time.Millisecond)
	got := rcv.wait(t, "change", 1)
	doc := documentOf(t, got[0].body)
	if doc != `{"default":{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"one"}]},{"type":"paragraph","content":[{"type":"text","text":"two"}]}]}}` {
		t.Fatalf("document %s", doc)
	}
	p := payload(t, got[0].body)
	if p["context"].(map[string]any)["user"] != "bob" || p["requestParameters"].(map[string]any)["user"] != "bob" {
		t.Fatalf("payload %v: want bob's context and request", p)
	}
	if p["requestHeaders"].(map[string]any)["host"] == nil {
		t.Fatalf("no request headers: %v", p["requestHeaders"])
	}
}

// waitPending waits until clk has n timers set.
func waitPending(t *testing.T, clk *fakeClock, n int) {
	t.Helper()
	waitFor(t, func() bool { return clk.pending() == n })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(time.Millisecond)
	}
}

// windowGen is the number of changes in name's open window, 0 for none.
func (w *Webhook) windowGen(name string) uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	if win := w.windows[name]; win != nil {
		return win.gen
	}
	return 0
}

// TestChange_AfterTheDocumentLeft: the last client leaves inside the
// window and the server lets the document go (no Store, no idle
// timeout). The change request still carries the document's last state,
// read from the copy the change was made to.
func TestChange_AfterTheDocumentLeft(t *testing.T) {
	rcv := newReceiver(t)
	w, _ := New(Config{URL: rcv.URL})
	clk := newFakeClock()
	w.clk = clk
	url, s := startServer(t, w, server.Options{})
	c := dial(t, url+"/gone")
	c.send(t, syncpkg.EncodeSyncUpdate(newEditor(1).paragraph("last words")))
	waitPending(t, clk, 1)
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	waitFor(t, func() bool { return s.Stats().Documents == 0 })
	clk.add(2 * time.Second)
	got := rcv.wait(t, "change", 1)
	if doc := documentOf(t, got[0].body); !strings.Contains(doc, "last words") {
		t.Fatalf("document %s", doc)
	}
}

// TestChange_FollowUpKeepsTheClient: the format cleanup the server's
// document runs after a client's change is the window's last change; the
// request keeps that client's context and request (Hocuspocus empties
// them), and the update request holds the cleanup too.
func TestChange_FollowUpKeepsTheClient(t *testing.T) {
	rcv := newReceiver(t)
	w, _ := New(Config{URL: rcv.URL, Debounce: time.Hour, Events: []Event{Change, Update}})
	url, _ := startServer(t, w, server.Options{OnConnectContext: func(server.ConnectInfo) (any, error) { return "ann", nil }})
	start, boldA, boldB := boldTwice(t)
	c := dial(t, url+"/doc?who=ann")
	for _, u := range [][]byte{start, boldA, boldB} {
		c.send(t, syncpkg.EncodeSyncUpdate(u))
	}
	// Three updates and the cleanup.
	waitFor(t, func() bool { return w.windowGen("doc") == 4 })
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := rcv.wait(t, "change", 1)
	p := payload(t, got[0].body)
	if p["context"] != "ann" || p["requestParameters"].(map[string]any)["who"] != "ann" {
		t.Fatalf("payload %v, want the client's context and request", p)
	}
	upd := rcv.wait(t, "update", 1)
	var env struct {
		Payload struct {
			Update string `json:"update"`
		} `json:"payload"`
	}
	_ = json.Unmarshal(upd[0].body, &env)
	raw, _ := base64.StdEncoding.DecodeString(env.Payload.Update)
	check := ygo.NewDoc()
	if err := ygo.ApplyUpdate(check, raw); err != nil {
		t.Fatal(err)
	}
	want := ygo.NewDoc()
	for _, u := range [][]byte{start, boldA, boldB, mustHex(t, "0001d689cf8101010001")} {
		if err := ygo.ApplyUpdate(want, u); err != nil {
			t.Fatal(err)
		}
	}
	if string(ygo.EncodeStateAsUpdate(check)) != string(ygo.EncodeStateAsUpdate(want)) {
		t.Fatal("the update request does not hold the updates and the cleanup")
	}
}

// boldTwice returns a nested text's start and two concurrent bolds of it;
// a document that applies both runs a format cleanup (yjs 13.6.33 writes
// it as 0001d689cf8101010001).
func boldTwice(t *testing.T) (start, boldA, boldB []byte) {
	t.Helper()
	a := ygo.NewDocWithOptions(ygo.Options{ClientID: 3141592653})
	b := ygo.NewDocWithOptions(ygo.Options{ClientID: 271828182})
	ma := types.NewMap(a.Branch("m"))
	txn := a.WriteTxn()
	ta := ma.SetText(txn, "t")
	_ = ta.Insert(txn, 0, "xy")
	txn.Commit()
	start = encoding.EncodeStateAsUpdate(a)
	if err := encoding.ApplyUpdate(b, start); err != nil {
		t.Fatal(err)
	}
	tb := types.NewMap(b.Branch("m")).Get("t").(*types.Text)
	for _, x := range []struct {
		d   *ygo.Doc
		t   *types.Text
		out *[]byte
	}{{a, ta, &boldA}, {b, tb, &boldB}} {
		off := x.d.OnUpdate(func(u []byte, _ any) { *x.out = append([]byte(nil), u...) })
		txn := x.d.WriteTxn()
		_ = x.t.Format(txn, 0, 2, types.Attrs{"bold": true})
		txn.Commit()
		off()
	}
	return start, boldA, boldB
}

// TestRetries: a change request answered 500 is sent again after 1 and
// 2 seconds, the same bytes each time; one answered 400 is not; a newer
// window waiting makes a failing change moot.
func TestRetries(t *testing.T) {
	t.Run("same bytes after backoff", func(t *testing.T) {
		rcv := newReceiver(t)
		rcv.answer = func(_ string, n int) (int, string, string) {
			if n < 3 {
				return 500, "", ""
			}
			return 200, "", ""
		}
		w, _ := New(Config{URL: rcv.URL, Debounce: -1})
		clk := newFakeClock()
		w.clk = clk
		url, _ := startServer(t, w, server.Options{})
		dial(t, url+"/doc").send(t, syncpkg.EncodeSyncUpdate(newEditor(1).paragraph("x")))
		rcv.wait(t, "change", 1)
		waitPending(t, clk, 1)
		clk.add(800 * time.Millisecond) // the jitter is at most 20 %
		if len(rcv.events("change")) != 1 {
			t.Fatal("retried before the backoff")
		}
		clk.add(400 * time.Millisecond)
		rcv.wait(t, "change", 2)
		waitPending(t, clk, 1)
		clk.add(2400 * time.Millisecond)
		got := rcv.wait(t, "change", 3)
		for _, g := range got[1:] {
			if string(g.body) != string(got[0].body) || g.signature != got[0].signature {
				t.Fatal("a retry sent other bytes")
			}
		}
	})
	t.Run("no retry for 4xx", func(t *testing.T) {
		rcv := newReceiver(t)
		rcv.answer = func(string, int) (int, string, string) { return 400, "", "" }
		w, _ := New(Config{URL: rcv.URL, Debounce: -1})
		clk := newFakeClock()
		w.clk = clk
		url, _ := startServer(t, w, server.Options{})
		dial(t, url+"/doc").send(t, syncpkg.EncodeSyncUpdate(newEditor(1).paragraph("x")))
		rcv.wait(t, "change", 1)
		waitFor(t, func() bool { return w.lanesIdle() })
		if clk.pending() != 0 {
			t.Fatal("a retry was set for a 400")
		}
	})
	t.Run("a newer window supersedes", func(t *testing.T) {
		rcv := newReceiver(t)
		release := make(chan struct{})
		rcv.answer = func(event string, n int) (int, string, string) {
			if event == "change" && n == 1 {
				rcv.block(release)
				return 503, "", ""
			}
			return 200, "", ""
		}
		w, _ := New(Config{URL: rcv.URL, Debounce: -1, Events: []Event{Change, Update}})
		clk := newFakeClock()
		w.clk = clk
		url, s := startServer(t, w, server.Options{})
		c := dial(t, url+"/doc")
		e := newEditor(1)
		c.send(t, syncpkg.EncodeSyncUpdate(e.paragraph("first")))
		rcv.wait(t, "change", 1)
		// The first change is in flight; its update and the second
		// window wait behind it: one update holding both, one change.
		c.send(t, syncpkg.EncodeSyncUpdate(e.paragraph("second")))
		waitFor(t, func() bool { return w.queued("doc", Change) == 1 && w.queued("doc", Update) == 1 })
		close(release)
		// The failed change is moot; the lane backs off once, then sends.
		waitPending(t, clk, 1)
		clk.add(time.Second)
		changes := rcv.wait(t, "change", 2)
		updates := rcv.wait(t, "update", 1)
		if !strings.Contains(documentOf(t, changes[1].body), "second") {
			t.Fatal("the second change request lacks the second paragraph")
		}
		waitFor(t, func() bool { return w.lanesIdle() })
		if n := len(rcv.events("change")); n != 2 {
			t.Fatalf("%d change requests: the failed one was retried", n)
		}
		var env struct {
			Payload struct {
				Update string `json:"update"`
			} `json:"payload"`
		}
		_ = json.Unmarshal(updates[0].body, &env)
		raw, _ := base64.StdEncoding.DecodeString(env.Payload.Update)
		got := ygo.NewDoc()
		if err := ygo.ApplyUpdate(got, raw); err != nil {
			t.Fatal(err)
		}
		d, _ := s.OpenDocument(context.Background(), "doc")
		state, _ := d.State()
		d.Close()
		if string(ygo.EncodeStateAsUpdate(got)) != string(state) {
			t.Fatal("the update request does not hold both windows")
		}
	})
	t.Run("a failed update is sent again, the next after it", func(t *testing.T) {
		rcv := newReceiver(t)
		release := make(chan struct{})
		rcv.answer = func(event string, n int) (int, string, string) {
			if n == 1 {
				rcv.block(release)
				return 500, "", ""
			}
			return 200, "", ""
		}
		w, _ := New(Config{URL: rcv.URL, Debounce: -1, Events: []Event{Update}})
		clk := newFakeClock()
		w.clk = clk
		url, s := startServer(t, w, server.Options{})
		c := dial(t, url+"/doc")
		e := newEditor(1)
		c.send(t, syncpkg.EncodeSyncUpdate(e.paragraph("first")))
		rcv.wait(t, "update", 1)
		c.send(t, syncpkg.EncodeSyncUpdate(e.paragraph("second")))
		waitFor(t, func() bool { return w.queued("doc", Update) == 1 })
		close(release)
		// An update waiting does not make the failed one moot.
		waitPending(t, clk, 1)
		clk.add(1200 * time.Millisecond)
		got := rcv.wait(t, "update", 3)
		if string(got[1].body) != string(got[0].body) || string(got[2].body) == string(got[0].body) {
			t.Fatal("want the failed update again, then the next")
		}
		check := ygo.NewDoc()
		for _, g := range got[1:] {
			var env struct {
				Payload struct {
					Update string `json:"update"`
				} `json:"payload"`
			}
			_ = json.Unmarshal(g.body, &env)
			raw, _ := base64.StdEncoding.DecodeString(env.Payload.Update)
			if err := ygo.ApplyUpdate(check, raw); err != nil {
				t.Fatal(err)
			}
		}
		d, _ := s.OpenDocument(context.Background(), "doc")
		state, _ := d.State()
		d.Close()
		if string(ygo.EncodeStateAsUpdate(check)) != string(state) {
			t.Fatal("the two update requests do not hold the document")
		}
	})
	t.Run("a newer window during the wait", func(t *testing.T) {
		rcv := newReceiver(t)
		rcv.answer = func(event string, n int) (int, string, string) {
			if n == 1 {
				return 503, "", ""
			}
			return 200, "", ""
		}
		w, _ := New(Config{URL: rcv.URL, Debounce: -1})
		clk := newFakeClock()
		w.clk = clk
		url, _ := startServer(t, w, server.Options{})
		c := dial(t, url+"/doc")
		e := newEditor(1)
		c.send(t, syncpkg.EncodeSyncUpdate(e.paragraph("first")))
		rcv.wait(t, "change", 1)
		waitPending(t, clk, 1) // waiting to retry
		retry := clk.lastSeq()
		c.send(t, syncpkg.EncodeSyncUpdate(e.paragraph("second")))
		// The newer change ends the wait and makes the first moot; the
		// lane backs off once before sending it. Wait for that backoff's
		// timer, not the retry's, which stays set until the lane stops it:
		// moving the clock before the backoff's timer is set would leave it
		// due a second after the moved clock, never reached.
		waitFor(t, func() bool { return clk.pending() == 1 && clk.pendingAfter(retry) == 1 })
		clk.add(time.Second)
		got := rcv.wait(t, "change", 2)
		if !strings.Contains(documentOf(t, got[1].body), "second") {
			t.Fatal("the request after the wait is not the newer change")
		}
		waitFor(t, func() bool { return w.lanesIdle() })
		if n := len(rcv.events("change")); n != 2 {
			t.Fatalf("%d change requests, want the failed one and the newer one", n)
		}
	})
}

// queued is how many requests of event wait in doc's lane.
func (w *Webhook) queued(doc string, e Event) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	if l := w.lanes[doc]; l != nil {
		for _, d := range l.queue {
			if d.event == e {
				n++
			}
		}
	}
	return n
}

// lanesIdle reports that no lane has a request queued or in flight.
func (w *Webhook) lanesIdle() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, l := range w.lanes {
		if l.busy || len(l.queue) > 0 {
			return false
		}
	}
	return true
}

// TestConnect: the connect request decides: a JSON object answer is
// merged with the application's context (the application's keys win), a
// refusal closes a y-websocket connection with 1008 and answers a
// Hocuspocus key PermissionDenied "Forbidden", the application's own
// refusal sends no request.
func TestConnect(t *testing.T) {
	rcv := newReceiver(t)
	rcv.answer = func(string, int) (int, string, string) {
		return 200, "application/json; charset=utf-8", `{"user":"from the receiver","role":"editor"}`
	}
	w, _ := New(Config{URL: rcv.URL, Events: []Event{Connect, Disconnect}})
	var mu sync.Mutex
	var contexts []any
	url, _ := startServer(t, w, server.Options{
		OnConnectContext: func(ci server.ConnectInfo) (any, error) {
			if ci.DocName == "nope" {
				return nil, errors.New("the application says no")
			}
			return map[string]any{"user": "from the application"}, nil
		},
		OnDisconnectContext: func(di server.DisconnectInfo) {
			mu.Lock()
			contexts = append(contexts, di.Context)
			mu.Unlock()
		},
	})
	c := dial(t, url+"/doc")
	rcv.wait(t, "connect", 1)
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	got := rcv.wait(t, "disconnect", 1)
	ctx := payload(t, got[0].body)["context"].(map[string]any)
	if ctx["user"] != "from the application" || ctx["role"] != "editor" {
		t.Fatalf("context %v", ctx)
	}
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(contexts) == 1 })

	// The application refuses: no request.
	ctx2, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx2, url+"/nope", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = ws.Read(ctx2)
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("refused by the application: %v", err)
	}
	if n := len(rcv.events("connect")); n != 1 {
		t.Fatalf("%d connect requests, want none for the application's refusal", n)
	}

	// The receiver refuses.
	rcv.mu.Lock()
	rcv.answer = func(string, int) (int, string, string) { return 403, "application/json", `{"error":"no"}` }
	rcv.mu.Unlock()
	ws, _, err = websocket.Dial(ctx2, url+"/doc", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = ws.Read(ctx2)
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("refused by the receiver: %v", err)
	}
	h := dialRaw(t, url)
	h.send(t, append(syncpkg.EncodeRoute("key"), syncpkg.EncodeAuthToken("t")...))
	for {
		_, raw, err := h.ws.Read(h.ctx)
		if err != nil {
			t.Fatal(err)
		}
		key, rest, err := syncpkg.DecodeRoute(raw)
		if err != nil || key != "key" {
			continue
		}
		f, _, err := syncpkg.DecodeEnvelope(rest)
		if err == nil && f.Type == syncpkg.MessageAuth {
			if f.AuthSub != syncpkg.AuthPermissionDenied || string(f.Payload) != "Forbidden" {
				t.Fatalf("Hocuspocus refusal %+v %q", f, f.Payload)
			}
			break
		}
	}
	// An application's OnConnect (not the Context form) runs first too.
	w2, _ := New(Config{URL: rcv.URL, Events: []Event{Connect}})
	before := len(rcv.events("connect"))
	url2, _ := startServer(t, w2, server.Options{OnConnect: func(_, _ string, r *http.Request) error {
		return errors.New("the application says no")
	}})
	ws, _, err = websocket.Dial(ctx2, url2+"/doc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = ws.Read(ctx2); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("refused by the application's OnConnect: %v", err)
	}
	if n := len(rcv.events("connect")); n != before {
		t.Fatalf("a connect request went for a connection the application's OnConnect refused")
	}
	var r error = refusal{cause: errors.New("x")}
	if !errors.Is(r, ErrForbidden) || r.Error() != "Forbidden" {
		t.Fatal("refusal is not ErrForbidden")
	}
}

// TestClose_SendsWhatWaits: Close sends a window still waiting for its
// debounce at once and takes no change after.
func TestClose_SendsWhatWaits(t *testing.T) {
	rcv := newReceiver(t)
	w, _ := New(Config{URL: rcv.URL, Debounce: time.Hour})
	url, _ := startServer(t, w, server.Options{})
	dial(t, url+"/doc").send(t, syncpkg.EncodeSyncUpdate(newEditor(1).paragraph("x")))
	waitFor(t, func() bool { return w.windowGen("doc") == 1 })
	if err := w.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(rcv.events("change")); n != 1 {
		t.Fatalf("%d change requests after Close, want the waiting one", n)
	}
	w.changed(server.Change{DocName: "doc", Doc: &server.DocRef{}})
	if w.windowGen("doc") != 0 {
		t.Fatal("a change after Close opened a window")
	}
}

// TestCluster: two instances share a document over the Backplane, each
// with its webhook. A change goes out from the instance its client wrote
// to, with that instance's copy, which holds the other instance's edits
// by then; the other instance sends nothing for it.
func TestCluster(t *testing.T) {
	hub := backplane.NewMemory()
	t.Cleanup(func() { _ = hub.Close() })
	rcvA, rcvB := newReceiver(t), newReceiver(t)
	wa, _ := New(Config{URL: rcvA.URL, Debounce: -1})
	wb, _ := New(Config{URL: rcvB.URL, Debounce: -1})
	urlA, _ := startServer(t, wa, server.Options{Backplane: hub.Conn()})
	urlB, sB := startServer(t, wb, server.Options{Backplane: hub.Conn()})
	ea, eb := newEditor(1), newEditor(2)
	b := dial(t, urlB+"/doc")
	ub := eb.paragraph("from b")
	b.send(t, syncpkg.EncodeSyncUpdate(ub))
	rcvB.wait(t, "change", 1)
	a := dial(t, urlA+"/doc")
	waitFor(t, func() bool { return sB.Stats().Documents == 1 })
	if err := ygo.ApplyUpdate(ea.d, ub); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // A's copy loads with B's edit over the Backplane or not: either way A's change comes after
	a.send(t, syncpkg.EncodeSyncUpdate(ub))
	a.send(t, syncpkg.EncodeSyncUpdate(ea.paragraph("from a")))
	// A may first send B's paragraph (when its copy loaded before it
	// came over the Backplane); its own change comes after, holding both.
	var doc string
	waitFor(t, func() bool {
		for _, g := range rcvA.events("change") {
			if d := documentOf(t, g.body); strings.Contains(d, "from a") {
				doc = d
				return true
			}
		}
		return false
	})
	if !strings.Contains(doc, "from b") {
		t.Fatalf("A's document %s", doc)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(rcvB.events("change")); n != 1 {
		t.Fatalf("B sent %d change requests, want only its own client's", n)
	}
}

// TestTransformer: Config.Transformer writes the document from a private
// copy; its error sends nothing.
func TestTransformer(t *testing.T) {
	rcv := newReceiver(t)
	var fail atomic.Bool
	w, _ := New(Config{URL: rcv.URL, Debounce: -1, Transformer: func(d *ygo.Doc) (any, error) {
		if fail.Load() {
			return nil, errors.New("no")
		}
		f := types.NewXmlFragment(d.Branch("default"))
		return map[string]any{"html": f.ToString(), "n": 1}, nil
	}})
	url, _ := startServer(t, w, server.Options{})
	c := dial(t, url+"/doc")
	e := newEditor(1)
	c.send(t, syncpkg.EncodeSyncUpdate(e.paragraph("x")))
	got := rcv.wait(t, "change", 1)
	if doc := documentOf(t, got[0].body); doc != `{"html":"<paragraph>x</paragraph>","n":1}` {
		t.Fatalf("document %s", doc)
	}
	fail.Store(true)
	c.send(t, syncpkg.EncodeSyncUpdate(e.paragraph("y")))
	time.Sleep(100 * time.Millisecond)
	if n := len(rcv.events("change")); n != 1 {
		t.Fatalf("%d change requests: the failing transformer's was sent", n)
	}
}

// TestNew_Checks: New refuses what cannot work.
func TestNew_Checks(t *testing.T) {
	for _, c := range []Config{{URL: ""}, {URL: "ftp://x/"}, {URL: "http:///path"}, {URL: "http://x/", Events: []Event{"nope"}}} {
		if _, err := New(c); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
	w, err := New(Config{URL: "https://x/"})
	if err != nil || !w.events[Change] || len(w.events) != 1 || w.cfg.Debounce != 2*time.Second || w.cfg.DebounceMaxWait != 10*time.Second || w.cfg.Retries != 3 {
		t.Fatalf("defaults: %+v %v", w.cfg, w.events)
	}
	if w, _ := New(Config{URL: "https://x/", Retries: -1}); w.cfg.Retries != 0 {
		t.Fatal("negative Retries")
	}
}

// TestHeader: Config.Header goes with every request, and the signature
// header cannot be overridden by it.
func TestHeader(t *testing.T) {
	rcv := newReceiver(t)
	w, _ := New(Config{URL: rcv.URL, Secret: "s", Debounce: -1, Header: http.Header{"Authorization": {"Bearer x"}, SignatureHeader: {"forged"}}})
	url, _ := startServer(t, w, server.Options{})
	dial(t, url+"/doc").send(t, syncpkg.EncodeSyncUpdate(newEditor(1).paragraph("x")))
	got := rcv.wait(t, "change", 1)
	if got[0].header.Get("Authorization") != "Bearer x" || !VerifySignature(got[0].body, "s", got[0].signature) {
		t.Fatalf("headers %v", got[0].header)
	}
}

// TestRetries_Exhausted: with Retries 1 a request that keeps failing goes
// twice, then is given up.
func TestRetries_Exhausted(t *testing.T) {
	rcv := newReceiver(t)
	rcv.answer = func(string, int) (int, string, string) { return 502, "", "" }
	w, _ := New(Config{URL: rcv.URL, Debounce: -1, Retries: 1})
	clk := newFakeClock()
	w.clk = clk
	url, _ := startServer(t, w, server.Options{})
	dial(t, url+"/doc").send(t, syncpkg.EncodeSyncUpdate(newEditor(1).paragraph("x")))
	rcv.wait(t, "change", 1)
	waitPending(t, clk, 1)
	clk.add(2 * time.Second)
	rcv.wait(t, "change", 2)
	waitFor(t, func() bool { return w.lanesIdle() })
	clk.add(time.Minute)
	if n := len(rcv.events("change")); n != 2 {
		t.Fatalf("%d requests, want 2", n)
	}
}

// TestChange_LatestCopy: a window spans two copies of a document (the
// first let go, another loaded for a new client, no Store): the request
// carries the copy of the window's last change.
func TestChange_LatestCopy(t *testing.T) {
	rcv := newReceiver(t)
	w, _ := New(Config{URL: rcv.URL})
	clk := newFakeClock()
	w.clk = clk
	url, s := startServer(t, w, server.Options{})
	a := dial(t, url+"/doc")
	a.send(t, syncpkg.EncodeSyncUpdate(newEditor(1).paragraph("first copy")))
	waitPending(t, clk, 1)
	_ = a.ws.Close(websocket.StatusNormalClosure, "")
	waitFor(t, func() bool { return s.Stats().Documents == 0 })
	b := dial(t, url+"/doc")
	b.send(t, syncpkg.EncodeSyncUpdate(newEditor(2).paragraph("second copy")))
	waitFor(t, func() bool { return w.windowGen("doc") == 2 })
	clk.add(2 * time.Second)
	got := rcv.wait(t, "change", 1)
	if doc := documentOf(t, got[0].body); !strings.Contains(doc, "second copy") || strings.Contains(doc, "first copy") {
		t.Fatalf("document %s, want the second copy's", doc)
	}
}

// TestConnect_Answers: a connect answer is read as fetch reads it (a
// byte order mark dropped, UTF-8 decoded); an answer past 1 MiB or JSON
// that does not parse refuses the connection.
func TestConnect_Answers(t *testing.T) {
	var answer atomic.Value
	rcv := newReceiver(t)
	rcv.answer = func(string, int) (int, string, string) {
		a := answer.Load().([2]string)
		return 200, a[0], a[1]
	}
	w, _ := New(Config{URL: rcv.URL, Events: []Event{Connect}})
	for _, c := range []struct {
		ctype, body string
		want        any
		refused     bool
	}{
		{"application/json", "\xef\xbb\xbf{\"role\":\"editor\"}", map[string]any{"role": "editor"}, false},
		{"text/plain", "\xef\xbb\xbfok", "ok", false},
		{"text/plain", "caf\xe9", "caf�", false},
		{"application/json", "", "", false},
		{"application/json", "{not json", nil, true},
		{"application/json", "{}" + strings.Repeat(" ", 1<<20), nil, true},
		{"text/plain", strings.Repeat("x", 1<<20), strings.Repeat("x", 1<<20), false},
	} {
		answer.Store([2]string{c.ctype, c.body})
		got, err := w.connect(server.ConnectInfo{DocName: "d"})
		if c.refused {
			if !errors.Is(err, ErrForbidden) {
				t.Errorf("%q: %v, want a refusal", c.body[:min(len(c.body), 20)], err)
			}
			continue
		}
		if err != nil || !jsonEqual(got, c.want) {
			t.Errorf("%q: %v %v, want %v", c.body[:min(len(c.body), 20)], got, err, c.want)
		}
	}
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// TestLane_BackoffAndOrder: after a failure the document's next request
// waits the backoff, also a newer window's (a receiver that is down is
// not sent every window at once); a disconnect waits for the change in
// flight before it.
func TestLane_BackoffAndOrder(t *testing.T) {
	rcv := newReceiver(t)
	release := make(chan struct{})
	rcv.answer = func(event string, n int) (int, string, string) {
		switch {
		case event == "change" && n == 1:
			return 503, "", ""
		case event == "change" && n == 2:
			rcv.block(release)
		}
		return 200, "", ""
	}
	w, _ := New(Config{URL: rcv.URL, Debounce: -1, Retries: -1, Events: []Event{Change, Disconnect}})
	clk := newFakeClock()
	w.clk = clk
	url, _ := startServer(t, w, server.Options{})
	c := dial(t, url+"/doc")
	e := newEditor(1)
	c.send(t, syncpkg.EncodeSyncUpdate(e.paragraph("first")))
	rcv.wait(t, "change", 1)
	c.send(t, syncpkg.EncodeSyncUpdate(e.paragraph("second")))
	// The second change waits in the queue for the lane's backoff (a timer
	// to let the lane go may be set too, if it ran dry first).
	waitFor(t, func() bool { return w.queued("doc", Change) == 1 && clk.pending() >= 1 })
	time.Sleep(20 * time.Millisecond)
	if n := len(rcv.events("change")); n != 1 {
		t.Fatalf("%d change requests before the backoff ended", n)
	}
	clk.add(time.Second)
	rcv.wait(t, "change", 2) // in flight, held
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	waitFor(t, func() bool { return w.queued("doc", Disconnect) == 1 })
	time.Sleep(20 * time.Millisecond)
	if n := len(rcv.events("disconnect")); n != 0 {
		t.Fatal("the disconnect went while the change before it was in flight")
	}
	close(release)
	rcv.wait(t, "disconnect", 1)
}

// TestUpdates_Exhausted: an update request that keeps failing is sent
// Retries+1 times, the same bytes, then given up; the updates queued
// behind it go after, each with its own retries, however many windows
// keep coming.
func TestUpdates_Exhausted(t *testing.T) {
	rcv := newReceiver(t)
	rcv.answer = func(string, int) (int, string, string) { return 500, "", "" }
	w, _ := New(Config{URL: rcv.URL, Debounce: -1, Retries: 1, Events: []Event{Update}})
	clk := newFakeClock()
	w.clk = clk
	url, _ := startServer(t, w, server.Options{})
	c := dial(t, url+"/doc")
	e := newEditor(1)
	for i := 0; i < 4; i++ {
		c.send(t, syncpkg.EncodeSyncUpdate(e.paragraph(fmt.Sprint("p", i))))
		waitFor(t, func() bool { return len(rcv.events("update")) > 0 })
	}
	for i := 0; i < 40 && !w.lanesIdle(); i++ {
		waitFor(t, func() bool { return clk.pending() > 0 || w.lanesIdle() })
		clk.add(time.Minute)
	}
	waitFor(t, func() bool { return w.lanesIdle() })
	count := map[string]int{}
	for _, g := range rcv.events("update") {
		count[string(g.body)]++
	}
	for body, n := range count {
		if n != 2 {
			t.Fatalf("a body sent %d times, want 2: %.80s", n, body)
		}
	}
}

// TestBoundUpdates: a document's waiting update bytes stay under the
// limit: merged when that is enough, the oldest dropped when not.
func TestBoundUpdates(t *testing.T) {
	old := maxPending
	defer func() { maxPending = old }()
	w, _ := New(Config{URL: "http://x.invalid/"})
	e := newEditor(1)
	var ups [][]byte
	for i := 0; i < 6; i++ {
		ups = append(ups, e.paragraph(fmt.Sprint("p", i)))
	}
	size := func(us [][]byte) int {
		n := 0
		for _, u := range us {
			n += len(u)
		}
		return n
	}
	merged, _ := ygo.MergeUpdates(ups)
	maxPending = len(merged)
	got := w.boundUpdates("d", append([][]byte(nil), ups...))
	if len(got) != 1 || string(got[0]) != string(merged) {
		t.Fatalf("under the limit once merged: %d updates", len(got))
	}
	maxPending = len(ups[5]) + len(ups[4])
	got = w.boundUpdates("d", append([][]byte(nil), ups...))
	if size(got) > maxPending || len(got) != 2 || string(got[1]) != string(ups[5]) {
		t.Fatalf("past the limit: %d updates, %d bytes", len(got), size(got))
	}
	maxPending = 1
	if got = w.boundUpdates("d", append([][]byte(nil), ups...)); got != nil {
		t.Fatalf("one update past the limit kept: %d", len(got))
	}
}

// TestLane_Retired: a lane kept for its backoff after a last failure is
// let go once the backoff ends.
func TestLane_Retired(t *testing.T) {
	rcv := newReceiver(t)
	rcv.answer = func(string, int) (int, string, string) { return 503, "", "" }
	w, _ := New(Config{URL: rcv.URL, Debounce: -1, Retries: -1})
	clk := newFakeClock()
	w.clk = clk
	url, _ := startServer(t, w, server.Options{})
	dial(t, url+"/doc").send(t, syncpkg.EncodeSyncUpdate(newEditor(1).paragraph("x")))
	rcv.wait(t, "change", 1)
	waitFor(t, func() bool { return w.lanesIdle() && clk.pending() == 1 })
	w.mu.Lock()
	n := len(w.lanes)
	w.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d lanes kept for the backoff, want 1", n)
	}
	clk.add(time.Second)
	waitFor(t, func() bool { w.mu.Lock(); defer w.mu.Unlock(); return len(w.lanes) == 0 })
}

// TestRetry_UnrelatedRequestKeepsTheWait: a disconnect queued while a
// failed change waits to be sent again neither ends the wait nor makes
// the change moot.
func TestRetry_UnrelatedRequestKeepsTheWait(t *testing.T) {
	rcv := newReceiver(t)
	rcv.answer = func(event string, n int) (int, string, string) {
		if event == "change" && n == 1 {
			return 503, "", ""
		}
		return 200, "", ""
	}
	w, _ := New(Config{URL: rcv.URL, Debounce: -1, Events: []Event{Change, Disconnect}})
	clk := newFakeClock()
	w.clk = clk
	url, _ := startServer(t, w, server.Options{})
	c := dial(t, url+"/doc")
	c.send(t, syncpkg.EncodeSyncUpdate(newEditor(1).paragraph("x")))
	rcv.wait(t, "change", 1)
	waitPending(t, clk, 1)
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	waitFor(t, func() bool { return w.queued("doc", Disconnect) == 1 })
	time.Sleep(30 * time.Millisecond)
	if n := len(rcv.events("change")); n != 1 {
		t.Fatalf("%d change requests: the disconnect ended the wait", n)
	}
	clk.add(1200 * time.Millisecond)
	rcv.wait(t, "change", 2)
	rcv.wait(t, "disconnect", 1)
}

// TestShutdown: the sequence the package documents sends the last
// change and the disconnect of a client still connected: each document
// closed with force (its connections leave through the hooks), the
// server closed, then the webhook.
func TestShutdown(t *testing.T) {
	rcv := newReceiver(t)
	w, _ := New(Config{URL: rcv.URL, Debounce: time.Hour, Events: []Event{Change, Disconnect}})
	url, s := startServer(t, w, server.Options{})
	c := dial(t, url+"/doc")
	c.send(t, syncpkg.EncodeSyncUpdate(newEditor(1).paragraph("x")))
	waitFor(t, func() bool { return w.windowGen("doc") == 1 })
	ctx := context.Background()
	for _, d := range s.Stats().Docs {
		if err := s.CloseDocument(ctx, d.Name, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rcv.events("change")) != 1 || len(rcv.events("disconnect")) != 1 {
		t.Fatalf("change %d, disconnect %d, want both", len(rcv.events("change")), len(rcv.events("disconnect")))
	}
}
