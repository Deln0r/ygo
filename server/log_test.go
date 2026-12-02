package server_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"log"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo/client"
	"github.com/Deln0r/ygo/internal/memstore"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/persist"
	"github.com/Deln0r/ygo/server"
)

// logRecord is one captured line.
type logRecord struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

// captureHandler keeps every line. onRecord, when set, runs for each line
// on the goroutine that logs it.
type captureHandler struct {
	mu       sync.Mutex
	recs     []logRecord
	onRecord func()
	// srv, when set, has Stats called on every line, as a Handler that
	// calls back into the server would.
	srv atomic.Pointer[server.Server]
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]string{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.recs = append(h.recs, logRecord{r.Level, r.Message, attrs})
	h.mu.Unlock()
	if h.onRecord != nil {
		h.onRecord()
	}
	if s := h.srv.Load(); s != nil {
		_ = s.Stats()
	}
	return nil
}

// setSlogDefault makes l the default for the test, then restores the
// default and the log package's output.
func setSlogDefault(t *testing.T, l *slog.Logger) {
	prev, w, flags, prefix := slog.Default(), log.Writer(), log.Flags(), log.Prefix()
	slog.SetDefault(l)
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(w)
		log.SetFlags(flags)
		log.SetPrefix(prefix)
	})
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) all() []logRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]logRecord(nil), h.recs...)
}

func (h *captureHandler) find(msg string) []logRecord {
	var out []logRecord
	for _, r := range h.all() {
		if r.msg == msg {
			out = append(out, r)
		}
	}
	return out
}

// wait returns the first line with msg whose attributes include want.
func (h *captureHandler) wait(t *testing.T, msg string, want map[string]string) logRecord {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range h.find(msg) {
			if hasAttrs(r, want) {
				return r
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no %q line with %v; got %v", msg, want, h.all())
	return logRecord{}
}

func (h *captureHandler) text() string {
	var b strings.Builder
	for _, r := range h.all() {
		fmt.Fprintf(&b, "%s %s %v\n", r.level, r.msg, r.attrs)
	}
	return b.String()
}

func hasAttrs(r logRecord, want map[string]string) bool {
	for k, v := range want {
		if r.attrs[k] != v {
			return false
		}
	}
	return true
}

func wantLevel(t *testing.T, r logRecord, level slog.Level) {
	t.Helper()
	if r.level != level {
		t.Fatalf("%q at %s, want %s", r.msg, r.level, level)
	}
}

// failStore is a memory store whose writes fail on demand.
type failStore struct {
	*memstore.Store
	failUpdate, failFlush, failVersion atomic.Bool
	flushes                            atomic.Int64 // Flush calls returned
}

func newFailStore() *failStore { return &failStore{Store: memstore.New()} }

func (f *failStore) StoreUpdate(ctx context.Context, name string, u []byte) error {
	if f.failUpdate.Load() {
		return errors.New("disk full")
	}
	return f.Store.StoreUpdate(ctx, name, u)
}

func (f *failStore) Flush(ctx context.Context, name string) error {
	defer f.flushes.Add(1)
	if f.failFlush.Load() {
		return errors.New("flush refused")
	}
	return f.Store.Flush(ctx, name)
}

func (f *failStore) SaveVersion(ctx context.Context, name, label string, state []byte) (int64, error) {
	if f.failVersion.Load() {
		return 0, errors.New("versions full")
	}
	return f.Store.SaveVersion(ctx, name, label, state)
}

// stepClock steps the log limiter's clock by a second at each call of next.
type stepClock struct{ n atomic.Int64 }

func (c *stepClock) now() int64 { return c.n.Load()*int64(2*time.Second) + 1 }
func (c *stepClock) next()      { c.n.Add(1) }

func TestLog_StoreFailures(t *testing.T) {
	h := &captureHandler{}
	st := newFailStore()
	wsURL, s := startTestServer(t, server.Options{Store: st, Logger: slog.New(h), FlushEvery: 1, DocIdleTimeout: time.Minute})
	clock := &stepClock{}
	server.SetLogClock(s, clock.now)
	h.srv.Store(s)
	c := dialClient(t, wsURL, "doc", 1)
	drain(c)
	st.failUpdate.Store(true)
	pushEdit(t, c, "a")
	r := h.wait(t, "update not stored", map[string]string{"doc": "doc", "err": "disk full"})
	wantLevel(t, r, slog.LevelError)

	st.failUpdate.Store(false)
	st.failFlush.Store(true)
	pushEdit(t, c, "b")
	wantLevel(t, h.wait(t, "auto-flush failed", map[string]string{"doc": "doc", "err": "flush refused"}), slog.LevelError)

	// Parked: the flush on going idle.
	c.close()
	r = h.wait(t, "flush failed", map[string]string{"doc": "doc", "when": "idle"})
	wantLevel(t, r, slog.LevelWarn)
	clock.next() // flush lines share one limit
	_ = s.Close(context.Background())
	h.wait(t, "flush failed", map[string]string{"doc": "doc", "when": "close"})
}

// fakeBackplane delivers what a test hands it and fails publishes on
// demand. With early set, Subscribe delivers it before returning: the
// server buffers it while loading and applies it under its registry lock.
type fakeBackplane struct {
	mu       sync.Mutex
	handlers map[string]func([]byte)
	early    []byte
	failPub  atomic.Bool
}

func (b *fakeBackplane) Publish(context.Context, string, []byte) error {
	if b.failPub.Load() {
		return errors.New("relay down")
	}
	return nil
}

func (b *fakeBackplane) Subscribe(name string, h func([]byte)) (func(), error) {
	b.mu.Lock()
	if b.handlers == nil {
		b.handlers = map[string]func([]byte){}
	}
	b.handlers[name] = h
	early := b.early
	b.mu.Unlock()
	if early != nil {
		h(early)
	}
	return func() {}, nil
}

func (b *fakeBackplane) Close() error { return nil }

func (b *fakeBackplane) deliver(name string, msg []byte) {
	b.mu.Lock()
	h := b.handlers[name]
	b.mu.Unlock()
	h(msg)
}

func TestLog_Backplane(t *testing.T) {
	h := &captureHandler{}
	bp := &fakeBackplane{}
	wsURL, s := startTestServer(t, server.Options{Backplane: bp, Logger: slog.New(h)})
	clock := &stepClock{}
	server.SetLogClock(s, clock.now)
	c := dialClient(t, wsURL, "doc", 1)
	drain(c)
	defer c.close()
	hpAwaitStats(t, s, 1, 1)

	bp.deliver("doc", []byte{9, 1, 2})
	wantLevel(t, h.wait(t, "backplane message of unknown kind", map[string]string{"doc": "doc", "kind": "9"}), slog.LevelWarn)
	bp.deliver("doc", []byte{0, 0xff, 0xff})
	h.wait(t, "backplane update not applied", map[string]string{"doc": "doc"})
	bp.deliver("doc", []byte{1, 0xff})
	h.wait(t, "backplane presence not applied", map[string]string{"doc": "doc"})
	bp.failPub.Store(true)
	pushEdit(t, c, "a")
	wantLevel(t, h.wait(t, "backplane publish failed", map[string]string{"doc": "doc", "kind": "0", "err": "relay down"}), slog.LevelWarn)
}

// TestLog_NotUnderRegistryLock: a line raised while the server holds its
// registry lock (a buffered backplane message drained during the load) is
// written after it, so a Handler may call back into the server.
func TestLog_NotUnderRegistryLock(t *testing.T) {
	h := &captureHandler{}
	bp := &fakeBackplane{early: []byte{9}}
	var srv atomic.Pointer[server.Server]
	h.onRecord = func() {
		if s := srv.Load(); s != nil {
			_ = s.Stats()
		}
	}
	wsURL, s := startTestServer(t, server.Options{Backplane: bp, Logger: slog.New(h)})
	srv.Store(s)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c := dialClient(t, wsURL, "doc", 1)
		c.read(t)
		c.close()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		// The cleanup would wait on the deadlocked server: end the run.
		panic("deadlock: a line written under the registry lock called Stats")
	}
	h.wait(t, "backplane message of unknown kind", map[string]string{"doc": "doc"})
}

func TestLog_Limiter(t *testing.T) {
	h := &captureHandler{}
	bp := &fakeBackplane{}
	wsURL, s := startTestServer(t, server.Options{Backplane: bp, Logger: slog.New(h)})
	clock := &stepClock{}
	server.SetLogClock(s, clock.now)
	c := dialClient(t, wsURL, "doc", 1)
	drain(c)
	defer c.close()
	hpAwaitStats(t, s, 1, 1)
	for i := 0; i < 1000; i++ {
		bp.deliver("doc", []byte{9})
	}
	// Another event has its own slot.
	bp.deliver("doc", []byte{0, 0xff, 0xff})
	h.wait(t, "backplane update not applied", nil)
	if n := len(h.find("backplane message of unknown kind")); n != 1 {
		t.Fatalf("%d lines in one second, want 1", n)
	}
	clock.next()
	bp.deliver("doc", []byte{9})
	got := h.find("backplane message of unknown kind")
	if len(got) != 2 || got[1].attrs["suppressed"] != "999" {
		t.Fatalf("after a second: %v", got)
	}
	clock.next()
	bp.deliver("doc", []byte{9})
	if got := h.find("backplane message of unknown kind"); len(got) != 3 || got[2].attrs["suppressed"] != "" {
		t.Fatalf("suppressed not reset: %v", got)
	}
}

func TestLog_LoadFailedEveryTransport(t *testing.T) {
	h := &captureHandler{}
	wsURL, syncURL, s := startHTTPServer(t, server.Options{
		Logger:         slog.New(h),
		OnHTTPRequest:  openHTTP,
		OnLoadDocument: func(string) ([]byte, error) { return nil, errors.New("seed missing") },
	})
	clock := &stepClock{}
	server.SetLogClock(s, clock.now)
	if got := dialExpectClose(t, wsURL, "w"); got != websocket.StatusInternalError {
		t.Fatalf("ws close %d", got)
	}
	r := h.wait(t, "document load failed", map[string]string{"doc": "w", "transport": "ws"})
	wantLevel(t, r, slog.LevelError)
	if !strings.Contains(r.attrs["err"], "seed missing") {
		t.Fatalf("err %q", r.attrs["err"])
	}
	clock.next()
	x := hpDial(t, wsURL)
	x.send(t, "h", syncpkg.EncodeAuthToken(""))
	_, _, _ = x.ws.Read(x.ctx)
	h.wait(t, "document load failed", map[string]string{"doc": "h", "transport": "hocuspocus"})
	clock.next()
	if r := httpDo(t, http.MethodGet, syncURL+"g", nil, nil); r.status != http.StatusInternalServerError {
		t.Fatalf("http %d", r.status)
	}
	h.wait(t, "document load failed", map[string]string{"doc": "g", "transport": "http"})
}

func TestLog_RefusedAtLimits(t *testing.T) {
	h := &captureHandler{}
	clock := &stepClock{}
	var s *server.Server
	start := func(opts server.Options) (string, string) {
		opts.Logger, opts.OnHTTPRequest = slog.New(h), openHTTP
		ws, sync, srv := startHTTPServer(t, opts)
		server.SetLogClock(srv, clock.now)
		s = srv
		return ws, sync
	}
	// admitted waits until the first connection holds its document: a dial
	// returns after the handshake, and a document is admitted after it, so
	// the next dial could otherwise take the slot first.
	admitted := func() {
		t.Helper()
		waitFor(t, 5*time.Second, func() bool { st := s.Stats(); return st.Documents == 1 && st.Connections == 1 })
	}
	// MaxConns: one ws connection holds the only slot.
	ws, sync := start(server.Options{MaxConns: 1})
	c := dialClient(t, ws, "a", 1)
	drain(c)
	dialExpectClose(t, ws, "b")
	wantLevel(t, h.wait(t, "refused at a limit", map[string]string{"transport": "ws", "cause": "server-conns", "doc": "b"}), slog.LevelWarn)
	clock.next()
	x := hpDial(t, ws)
	_, _, _ = x.ws.Read(x.ctx)
	h.wait(t, "refused at a limit", map[string]string{"transport": "hocuspocus", "cause": "server-conns"})
	clock.next()
	httpDo(t, http.MethodGet, sync+"b", nil, nil)
	h.wait(t, "refused at a limit", map[string]string{"transport": "http", "cause": "server-conns", "doc": "b"})
	c.close()

	// MaxDocs: one document resident.
	clock.next()
	ws, sync = start(server.Options{MaxDocs: 1})
	c = dialClient(t, ws, "a", 1)
	drain(c)
	defer c.close()
	admitted()
	dialExpectClose(t, ws, "b")
	h.wait(t, "refused at a limit", map[string]string{"transport": "ws", "cause": "server-docs", "doc": "b"})
	clock.next()
	x = hpDial(t, ws)
	x.send(t, "b", syncpkg.EncodeAuthToken(""))
	_, _, _ = x.ws.Read(x.ctx)
	h.wait(t, "refused at a limit", map[string]string{"transport": "hocuspocus", "cause": "server-docs", "doc": "b"})
	clock.next()
	httpDo(t, http.MethodGet, sync+"b", nil, nil)
	h.wait(t, "refused at a limit", map[string]string{"transport": "http", "cause": "server-docs", "doc": "b"})

	// MaxConnsPerDoc.
	clock.next()
	ws, _ = start(server.Options{MaxConnsPerDoc: 1})
	d := dialClient(t, ws, "a", 1)
	drain(d)
	defer d.close()
	admitted()
	dialExpectClose(t, ws, "a")
	h.wait(t, "refused at a limit", map[string]string{"transport": "ws", "cause": "doc-conns", "doc": "a"})
	clock.next()
	x = hpDial(t, ws)
	x.send(t, "a", syncpkg.EncodeAuthToken(""))
	_, _, _ = x.ws.Read(x.ctx)
	h.wait(t, "refused at a limit", map[string]string{"transport": "hocuspocus", "cause": "doc-conns", "doc": "a"})
}

const secretToken = "SECRET-TOKEN-4711"

// TestLog_UnauthorizedNeverLogsTheToken: refusals are logged at Debug without
// their text, which here echoes the token, on every transport.
func TestLog_UnauthorizedNeverLogsTheToken(t *testing.T) {
	h := &captureHandler{}
	echo := func(tok string) error { return fmt.Errorf("token %s is not valid", tok) }
	wsURL, syncURL, _ := startHTTPServer(t, server.Options{
		Logger: slog.New(h),
		OnConnect: func(_, _ string, r *http.Request) error {
			return echo(r.URL.Query().Get("token"))
		},
		OnAuthenticate: func(_, tok string) error { return echo(tok) },
		OnHTTPRequest:  func(r *http.Request, _ string, _ bool) error { return echo(r.URL.Query().Get("token")) },
	})
	dialExpectClose(t, wsURL, "w?token="+secretToken)
	wantLevel(t, h.wait(t, "refused: not authorized", map[string]string{"doc": "w", "transport": "ws"}), slog.LevelDebug)
	x := hpDial(t, wsURL)
	x.send(t, "h", syncpkg.EncodeAuthToken(secretToken))
	x.want(t, "h", syncpkg.MessageAuth)
	if r := h.wait(t, "refused: not authorized", map[string]string{"doc": "h", "transport": "hocuspocus"}); !strings.HasPrefix(r.attrs["socket"], "hp-") {
		t.Fatalf("no socket: %v", r.attrs)
	}
	httpDo(t, http.MethodGet, syncURL+"g?token="+secretToken, nil, nil)
	h.wait(t, "refused: not authorized", map[string]string{"doc": "g", "transport": "http"})
	if strings.Contains(h.text(), secretToken) {
		t.Fatalf("the token is in the log:\n%s", h.text())
	}
}

func TestLog_ConnectionLifecycle(t *testing.T) {
	h := &captureHandler{}
	rejected := atomic.Bool{}
	wsURL, _ := startTestServer(t, server.Options{
		Logger: slog.New(h),
		OnConnect: func(_, name string, _ *http.Request) error {
			if name == "no" {
				rejected.Store(true)
				return errors.New("no")
			}
			return nil
		},
	})
	c := dialClient(t, wsURL, "doc", 1)
	opened := h.wait(t, "connection opened", map[string]string{"doc": "doc", "transport": "ws"})
	wantLevel(t, opened, slog.LevelDebug)
	c.read(t)
	c.close()
	closed := h.wait(t, "connection closed", map[string]string{"doc": "doc", "transport": "ws", "conn": opened.attrs["conn"], "cause": "closed by the client"})
	if closed.attrs["duration"] == "" {
		t.Fatal("no duration")
	}
	dialExpectClose(t, wsURL, "no")
	h.wait(t, "refused: not authorized", map[string]string{"doc": "no"})
	time.Sleep(50 * time.Millisecond)
	for _, r := range append(h.find("connection opened"), h.find("connection closed")...) {
		if r.attrs["doc"] == "no" {
			t.Fatalf("a refused connection logged %q", r.msg)
		}
	}

	// A Hocuspocus document: opened, then closed by the client's CLOSE.
	x := hpDial(t, wsURL)
	hpSync(t, x, "hd")
	if r := h.wait(t, "connection opened", map[string]string{"doc": "hd", "transport": "hocuspocus"}); !strings.HasPrefix(r.attrs["socket"], "hp-") {
		t.Fatalf("no socket: %v", r.attrs)
	}
	x.send(t, "hd", syncpkg.EncodeClose("bye"))
	x.want(t, "hd", syncpkg.MessageClose)
	h.wait(t, "connection closed", map[string]string{"doc": "hd", "transport": "hocuspocus", "cause": "closed by the client"})
	hpSync(t, x, "he")
	_ = x.ws.CloseNow()
	h.wait(t, "connection closed", map[string]string{"doc": "he", "cause": "socket closed"})
}

func TestLog_FramesThatEndAConnection(t *testing.T) {
	h := &captureHandler{}
	wsURL, _ := startTestServer(t, server.Options{Logger: slog.New(h)})
	c := dialClient(t, wsURL, "doc", 1)
	c.read(t)
	drain(c)                                          // completes the close handshake
	c.write(t, syncpkg.EncodeSyncUpdate([]byte{255})) // an update that does not decode
	r := h.wait(t, "connection closed: frame not handled", map[string]string{"doc": "doc", "transport": "ws"})
	wantLevel(t, r, slog.LevelDebug)
	if r.attrs["err"] == "" {
		t.Fatal("no err")
	}
	h.wait(t, "connection closed", map[string]string{"conn": r.attrs["conn"], "cause": "closed by the server"})
	c.close()

	// A Hocuspocus provider on the y-websocket endpoint.
	p := dialClient(t, wsURL, "doc", 2)
	p.write(t, append(syncpkg.EncodeRoute("doc"), syncpkg.EncodeAuthToken("")...))
	h.wait(t, "connection closed: Hocuspocus client on the y-websocket endpoint", map[string]string{"doc": "doc"})
	p.close()

	// Hocuspocus: a socket closed for an invalid envelope, a document
	// reset, an update acknowledged without being applied.
	x := hpDial(t, wsURL)
	hpSync(t, x, "u")
	if err := x.ws.Write(x.ctx, websocket.MessageBinary, append(syncpkg.EncodeRoute("u"), 0, 7)); err != nil {
		t.Fatal(err)
	}
	x.want(t, "u", syncpkg.MessageClose)
	h.wait(t, "connection closed", map[string]string{"doc": "u", "cause": "unknown sync message"})
	hpSync(t, x, "a")
	x.send(t, "a", syncpkg.EncodeSyncUpdate([]byte{255}))
	x.want(t, "a", syncpkg.MessageSyncStatus)
	h.wait(t, "update not applied", map[string]string{"doc": "a", "transport": "hocuspocus"})
	x.send(t, "a", syncpkg.EncodeSyncStep1([]byte{128}))
	x.want(t, "a", syncpkg.MessageClose)
	h.wait(t, "document reset: frame not handled", map[string]string{"doc": "a"})
	h.wait(t, "connection closed", map[string]string{"doc": "a", "cause": "frame not handled"})
	if err := x.ws.Write(x.ctx, websocket.MessageBinary, append(syncpkg.EncodeRoute("a"), 0xff)); err != nil {
		t.Fatal(err)
	}
	r = h.wait(t, "connection closed", map[string]string{"transport": "hocuspocus", "cause": "invalid Hocuspocus envelope"})
	if !strings.HasPrefix(r.attrs["conn"], "hp-") || r.attrs["doc"] != "" {
		t.Fatalf("socket line: %v", r.attrs)
	}
}

func TestLog_Handshake(t *testing.T) {
	h := &captureHandler{}
	wsURL, syncURL, _ := startHTTPServer(t, server.Options{Logger: slog.New(h), OnHTTPRequest: openHTTP})
	httpURL := "http" + strings.TrimPrefix(wsURL, "ws")
	httpDo(t, http.MethodGet, httpURL+"/doc", nil, nil)
	h.wait(t, "refused at the handshake", map[string]string{"transport": "ws", "cause": "not a WebSocket handshake"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	evil := "https://evil.example"
	if _, _, err := websocket.Dial(ctx, wsURL+"/doc", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {evil}}}); err == nil {
		t.Fatal("a foreign Origin was accepted")
	}
	h.wait(t, "refused at the handshake", map[string]string{"transport": "ws", "cause": "origin"})
	httpDo(t, http.MethodGet, syncURL+"doc", nil, map[string]string{"Origin": evil})
	h.wait(t, "refused at the handshake", map[string]string{"transport": "http", "cause": "origin"})
	req, _ := http.NewRequest(http.MethodGet, httpURL+"/doc", strings.NewReader("body"))
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
	h.wait(t, "refused at the handshake", map[string]string{"transport": "ws", "cause": "request body"})
	if strings.Contains(h.text(), "evil") {
		t.Fatalf("the Origin is in the log:\n%s", h.text())
	}
	// The cause comes from what the server checks, not the error's text: an
	// Upgrade header naming Origin, and a plain GET with a foreign Origin,
	// are not WebSocket handshakes.
	for _, hdr := range []map[string]string{{"Connection": "Upgrade", "Upgrade": "Origin"}, {"Origin": evil}} {
		n := len(h.find("refused at the handshake"))
		httpDo(t, http.MethodGet, httpURL+"/doc", nil, hdr)
		waitFor(t, 5*time.Second, func() bool { return len(h.find("refused at the handshake")) > n })
		if got := h.find("refused at the handshake")[n]; got.attrs["cause"] != "not a WebSocket handshake" {
			t.Fatalf("%v: cause %q", hdr, got.attrs["cause"])
		}
	}
}

// TestLog_MalformedOriginPattern: one line at New for each malformed entry.
func TestLog_MalformedOriginPattern(t *testing.T) {
	h := &captureHandler{}
	s := server.New(server.Options{Logger: slog.New(h), OriginPatterns: []string{"[bad", "*.good.example"}})
	defer s.Close(context.Background())
	got := h.find("OriginPatterns entry is malformed and never matches")
	if len(got) != 1 || got[0].attrs["pattern"] != "[bad" {
		t.Fatalf("%v", h.all())
	}
	wantLevel(t, got[0], slog.LevelWarn)
}

func TestLog_Versioning(t *testing.T) {
	h := &captureHandler{}
	// A Store without versions: one line, at New.
	plain := server.New(server.Options{Store: &recordingStore{}, VersionInterval: time.Hour, Logger: slog.New(h)})
	defer plain.Close(context.Background())
	wantLevel(t, h.wait(t, "VersionInterval set but the Store keeps no versions (persist.VersionedStore); auto-versioning disabled", nil), slog.LevelWarn)

	st := newFailStore()
	st.failVersion.Store(true)
	wsURL, _ := startTestServer(t, server.Options{Store: st, VersionInterval: 50 * time.Millisecond, Logger: slog.New(h)})
	for i, name := range []string{"a", "b"} {
		c := dialClient(t, wsURL, name, uint64(i+1))
		drain(c)
		pushEdit(t, c, "x")
		defer c.close()
	}
	r := h.wait(t, "auto-version failed", map[string]string{"failed": "2"})
	wantLevel(t, r, slog.LevelError)
	if !strings.Contains(r.attrs["err"], "versions full") {
		t.Fatalf("err %q", r.attrs["err"])
	}
}

// TestLog_NilLoggerReadsTheDefaultAtEachLine: without Options.Logger a line
// goes to slog.Default() as it is when the line is written.
func TestLog_NilLoggerReadsTheDefaultAtEachLine(t *testing.T) {
	st := newFailStore()
	st.failUpdate.Store(true)
	wsURL, _ := startTestServer(t, server.Options{Store: st})
	h := &captureHandler{}
	setSlogDefault(t, slog.New(h))
	c := dialClient(t, wsURL, "doc", 1)
	drain(c)
	defer c.close()
	pushEdit(t, c, "a")
	h.wait(t, "update not stored", map[string]string{"doc": "doc"})
}

// TestLog_LogPackageSilent: with a Logger set nothing goes through the log
// package, and no non-test file of the server or client imports it.
func TestLog_LogPackageSilent(t *testing.T) {
	var buf bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prevOut)
	h := &captureHandler{}
	st := newFailStore()
	st.failUpdate.Store(true)
	bp := &fakeBackplane{}
	bp.failPub.Store(true)
	wsURL, s := startTestServer(t, server.Options{Store: st, Logger: slog.New(h), Backplane: bp})
	c := dialClient(t, wsURL, "doc", 1)
	drain(c)
	pushEdit(t, c, "a")
	h.wait(t, "backplane publish failed", nil)
	c.close()
	_ = s.Close(context.Background())
	cl, err := client.New(client.Options{URL: "ws://127.0.0.1:1", DocName: "doc", Logger: slog.New(h)})
	if err != nil {
		t.Fatal(err)
	}
	if err := cl.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantLevel(t, h.wait(t, "client error", map[string]string{"doc": "doc"}), slog.LevelDebug)
	_ = cl.Close()
	if buf.Len() > 0 {
		t.Fatalf("the log package was used: %s", buf.String())
	}
	for _, dir := range []string{".", "../client"} {
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range parsed.Imports {
				if imp.Path.Value == `"log"` {
					t.Fatalf("%s imports log", f)
				}
			}
		}
	}
}

func TestLog_LongDocumentNameCut(t *testing.T) {
	h := &captureHandler{}
	url, _ := startTestServer(t, server.Options{Logger: slog.New(h)})
	x := hpDial(t, url)
	long := strings.Repeat("é", 400) // 800 bytes
	hpSync(t, x, long)
	r := h.wait(t, "connection opened", map[string]string{"transport": "hocuspocus"})
	want := strings.Repeat("é", 128) + "... (800 bytes)"
	if r.attrs["doc"] != want {
		t.Fatalf("doc %q", r.attrs["doc"])
	}
}

// TestLog_TooSlow: a client that stops reading is closed with a limited
// Warn line once its queue is full.
func TestLog_TooSlow(t *testing.T) {
	h := &captureHandler{}
	l, _ := startPipeServer(t, server.Options{OriginPatterns: []string{"*"}, WriteTimeout: time.Minute, MaxSendQueue: 2, Logger: slog.New(h)})
	stuck := dialPipe(t, l, "room", 3)
	defer stuck.close()
	stuck.read(t)
	writer := dialPipe(t, l, "room", 1)
	defer writer.close()
	writer.read(t)
	wd := newDrainer(writer)
	for i := 0; i < 6; i++ {
		push(t, writer, fmt.Sprint(i))
		wd.barrier(t) // the writer's own echoes never pile up to the bound
	}
	// Its writer, blocked on the first update, closes it once that write
	// ends.
	if _, ce := readToClose(t, stuck); ce.Reason != "send queue full" {
		t.Fatalf("close %q", ce.Reason)
	}
	r := h.wait(t, "connection closed: too slow", map[string]string{"doc": "room", "transport": "ws", "cause": "send queue full"})
	wantLevel(t, r, slog.LevelWarn)
	if !strings.HasPrefix(r.attrs["conn"], "ws-") {
		t.Fatalf("conn %q", r.attrs["conn"])
	}
}

// TestLog_WriteFailed: a write that times out closes the connection with a
// Debug line carrying the write's error.
func TestLog_WriteFailed(t *testing.T) {
	h := &captureHandler{}
	l, _ := startPipeServer(t, server.Options{OriginPatterns: []string{"*"}, WriteTimeout: 200 * time.Millisecond, Logger: slog.New(h)})
	stuck := dialPipe(t, l, "room", 3)
	defer stuck.close()
	stuck.read(t)
	writer := dialPipe(t, l, "room", 1)
	defer writer.close()
	writer.read(t)
	drain(writer)
	push(t, writer, "x")
	r := h.wait(t, "connection closed: write failed", map[string]string{"doc": "room", "transport": "ws"})
	wantLevel(t, r, slog.LevelDebug)
	if r.attrs["err"] == "" {
		t.Fatal("no err")
	}
	// Whichever goroutine noticed first, the end is the failed write.
	h.wait(t, "connection closed", map[string]string{"conn": r.attrs["conn"], "cause": "write failed"})
}

// slowStore's loads wait for the request to end, then fail with an error
// that is not the context's.
type slowStore struct{ *memstore.Store }

func (s slowStore) GetUpdates(ctx context.Context, _ string) ([][]byte, error) {
	<-ctx.Done()
	return nil, errors.New("driver: interrupted")
}

// TestLog_LoadEndedWithTheRequest: a load that fails because its request
// ended is not a failure to log.
func TestLog_LoadEndedWithTheRequest(t *testing.T) {
	h := &captureHandler{}
	_, syncURL, _ := startHTTPServer(t, server.Options{Store: slowStore{memstore.New()}, Logger: slog.New(h), OnHTTPRequest: openHTTP})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, syncURL+"doc", nil)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
	time.Sleep(300 * time.Millisecond)
	if got := h.find("document load failed"); len(got) != 0 {
		t.Fatalf("logged: %v", got)
	}
}

// TestLog_IncompleteLogNotAVersionFailure: a version that cannot be saved
// yet because a stored update waits for its dependency is retried without a
// line.
func TestLog_IncompleteLogNotAVersionFailure(t *testing.T) {
	h := &captureHandler{}
	st := &incompleteStore{Store: memstore.New()}
	wsURL, _ := startTestServer(t, server.Options{Store: st, VersionInterval: 20 * time.Millisecond, Logger: slog.New(h)})
	c := dialClient(t, wsURL, "doc", 1)
	drain(c)
	defer c.close()
	pushEdit(t, c, "x")
	waitFor(t, 5*time.Second, func() bool { return st.calls.Load() >= 3 })
	if got := h.find("auto-version failed"); len(got) != 0 {
		t.Fatalf("logged: %v", got)
	}
}

type incompleteStore struct {
	*memstore.Store
	calls atomic.Int32
}

func (s *incompleteStore) SaveVersion(context.Context, string, string, []byte) (int64, error) {
	s.calls.Add(1)
	return 0, fmt.Errorf("store: %w", persist.ErrIncompleteLog)
}
