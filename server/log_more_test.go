package server_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo/internal/memstore"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/persist"
	"github.com/Deln0r/ygo/server"
)

// burst checks a limited line: trigger, run twice within a second, gives one
// line; a second later the next carries suppressed=1.
func burst(t *testing.T, h *captureHandler, clock *stepClock, msg string, want map[string]string, trigger func()) {
	t.Helper()
	trigger()
	h.wait(t, msg, want)
	trigger()
	time.Sleep(150 * time.Millisecond)
	if n := len(h.find(msg)); n != 1 {
		t.Fatalf("%q: %d lines within a second, want 1", msg, n)
	}
	clock.next()
	trigger()
	r := h.wait(t, msg, map[string]string{"suppressed": "1"})
	if !hasAttrs(r, want) {
		t.Fatalf("%v", r.attrs)
	}
}

func TestLog_LimitedLines(t *testing.T) {
	t.Run("update not stored", func(t *testing.T) {
		h, clock, st := &captureHandler{}, &stepClock{}, newFailStore()
		wsURL, s := startTestServer(t, server.Options{Store: st, Logger: slog.New(h)})
		server.SetLogClock(s, clock.now)
		h.srv.Store(s)
		st.failUpdate.Store(true)
		c := dialClient(t, wsURL, "doc", 1)
		drain(c)
		defer c.close()
		n := 0
		burst(t, h, clock, "update not stored", map[string]string{"doc": "doc"}, func() { n++; pushEdit(t, c, fmt.Sprint(n)) })
	})
	t.Run("backplane publish failed", func(t *testing.T) {
		h, clock, bp := &captureHandler{}, &stepClock{}, &fakeBackplane{}
		wsURL, s := startTestServer(t, server.Options{Backplane: bp, Logger: slog.New(h)})
		server.SetLogClock(s, clock.now)
		bp.failPub.Store(true)
		c := dialClient(t, wsURL, "doc", 1)
		drain(c)
		defer c.close()
		n := 0
		burst(t, h, clock, "backplane publish failed", map[string]string{"doc": "doc"}, func() { n++; pushEdit(t, c, fmt.Sprint(n)) })
	})
	t.Run("backplane presence not applied", func(t *testing.T) {
		h, clock, bp := &captureHandler{}, &stepClock{}, &fakeBackplane{}
		wsURL, s := startTestServer(t, server.Options{Backplane: bp, Logger: slog.New(h)})
		server.SetLogClock(s, clock.now)
		c := dialClient(t, wsURL, "doc", 1)
		drain(c)
		defer c.close()
		hpAwaitStats(t, s, 1, 1)
		burst(t, h, clock, "backplane presence not applied", nil, func() { bp.deliver("doc", []byte{1, 0xff}) })
	})
	t.Run("document load failed", func(t *testing.T) {
		h, clock := &captureHandler{}, &stepClock{}
		wsURL, s := startTestServer(t, server.Options{Logger: slog.New(h), OnLoadDocument: func(string) ([]byte, error) { return nil, errors.New("no") }})
		server.SetLogClock(s, clock.now)
		h.srv.Store(s)
		burst(t, h, clock, "document load failed", map[string]string{"transport": "ws"}, func() { dialExpectClose(t, wsURL, "d") })
	})
	t.Run("refused at a limit", func(t *testing.T) {
		h, clock := &captureHandler{}, &stepClock{}
		wsURL, s := startTestServer(t, server.Options{Logger: slog.New(h), MaxConns: 1})
		server.SetLogClock(s, clock.now)
		h.srv.Store(s)
		c := dialClient(t, wsURL, "a", 1)
		drain(c)
		defer c.close()
		burst(t, h, clock, "refused at a limit", map[string]string{"cause": "server-conns"}, func() { dialExpectClose(t, wsURL, "b") })
	})
	t.Run("flush failed", func(t *testing.T) {
		h, clock, st := &captureHandler{}, &stepClock{}, newFailStore()
		wsURL, s := startTestServer(t, server.Options{Store: st, Logger: slog.New(h), DocIdleTimeout: time.Minute})
		server.SetLogClock(s, clock.now)
		h.srv.Store(s)
		st.failFlush.Store(true)
		burst(t, h, clock, "flush failed", map[string]string{"when": "idle"}, func() {
			c := dialClient(t, wsURL, "doc", 1)
			c.read(t)
			c.close()
			hpAwaitStats(t, s, 1, 0)
		})
	})
	t.Run("auto-flush failed", func(t *testing.T) {
		h, clock, st := &captureHandler{}, &stepClock{}, newFailStore()
		wsURL, s := startTestServer(t, server.Options{Store: st, Logger: slog.New(h), FlushEvery: 1})
		server.SetLogClock(s, clock.now)
		st.failFlush.Store(true)
		c := dialClient(t, wsURL, "doc", 1)
		drain(c)
		defer c.close()
		// Attempts at the 1st, 2nd, 4th, 8th stored update (it backs off).
		n := 0
		edits := func(k int) func() {
			return func() {
				for i := 0; i < k; i++ {
					n++
					pushEdit(t, c, fmt.Sprint(n))
				}
			}
		}
		edits(1)()
		h.wait(t, "auto-flush failed", nil)
		edits(7)()
		time.Sleep(200 * time.Millisecond)
		if got := len(h.find("auto-flush failed")); got != 1 {
			t.Fatalf("%d lines within a second, want 1", got)
		}
	})
}

// TestLog_FlushIncompleteLogIsNotAFailure: a flush refused because an update
// waits for its dependency is not logged.
func TestLog_FlushIncompleteLogIsNotAFailure(t *testing.T) {
	h := &captureHandler{}
	st := &incompleteFlushStore{Store: memstore.New()}
	wsURL, s := startTestServer(t, server.Options{Store: st, Logger: slog.New(h), DocIdleTimeout: time.Minute})
	c := dialClient(t, wsURL, "doc", 1)
	c.read(t)
	c.close()
	// Parked, not only without connections: a Close that came between
	// the connection's release and the park would evict the document
	// instead, with one flush, not the park's and Close's.
	waitFor(t, 5*time.Second, func() bool { return s.Stats().IdleDocuments == 1 })
	_ = s.Close(context.Background())
	waitFor(t, 5*time.Second, func() bool { return st.calls.Load() >= 2 })
	if got := h.find("flush failed"); len(got) != 0 {
		t.Fatalf("logged: %v", got)
	}
}

type incompleteFlushStore struct {
	*memstore.Store
	calls atomic.Int32
}

func (s *incompleteFlushStore) Flush(context.Context, string) error {
	s.calls.Add(1)
	return fmt.Errorf("store: %w", persist.ErrIncompleteLog)
}

// TestLog_FlushOnUnload: the idle sweep's unload flush.
func TestLog_FlushOnUnload(t *testing.T) {
	h := &captureHandler{}
	st := newFailStore()
	wsURL, s := startTestServer(t, server.Options{Store: st, Logger: slog.New(h), DocIdleTimeout: 100 * time.Millisecond})
	h.srv.Store(s)
	c := dialClient(t, wsURL, "doc", 1)
	c.read(t)
	c.close()
	hpAwaitStats(t, s, 1, 0) // parked
	// Its flush runs after the count drops: once it has returned, only the
	// unload's flush is left to fail. Failing the park's flush instead took
	// the limiter's one line a second, and the unload's went unlogged.
	waitFor(t, 5*time.Second, func() bool { return st.flushes.Load() >= 1 })
	st.failFlush.Store(true)
	h.wait(t, "flush failed", map[string]string{"doc": "doc", "when": "unload"})
}

// TestLog_VersionPrune: one line per sweep for failed prunes.
func TestLog_VersionPrune(t *testing.T) {
	h := &captureHandler{}
	st := &pruneFailStore{Store: memstore.New()}
	wsURL, _ := startTestServer(t, server.Options{Store: st, VersionInterval: 20 * time.Millisecond, KeepVersions: 1, Logger: slog.New(h)})
	c := dialClient(t, wsURL, "doc", 1)
	drain(c)
	defer c.close()
	for i := 0; i < 3; i++ {
		pushEdit(t, c, fmt.Sprint(i))
		time.Sleep(60 * time.Millisecond)
	}
	r := h.wait(t, "version prune failed", map[string]string{"doc": "doc"})
	wantLevel(t, r, slog.LevelWarn)
}

type pruneFailStore struct{ *memstore.Store }

func (s *pruneFailStore) DeleteVersion(context.Context, string, int64) error {
	return errors.New("cannot delete")
}

// TestLog_StoreTimeoutDuringALiveRequest: a Store that times out while the
// request is live is a load failure on every transport.
func TestLog_StoreTimeoutDuringALiveRequest(t *testing.T) {
	h := &captureHandler{}
	wsURL, syncURL, s := startHTTPServer(t, server.Options{Store: timeoutStore{memstore.New()}, Logger: slog.New(h), OnHTTPRequest: openHTTP})
	clock := &stepClock{}
	server.SetLogClock(s, clock.now)
	dialExpectClose(t, wsURL, "w")
	h.wait(t, "document load failed", map[string]string{"transport": "ws", "doc": "w"})
	clock.next()
	x := hpDial(t, wsURL)
	x.send(t, "h", syncpkg.EncodeAuthToken(""))
	_, _, _ = x.ws.Read(x.ctx)
	h.wait(t, "document load failed", map[string]string{"transport": "hocuspocus", "doc": "h"})
	clock.next()
	if r := httpDo(t, http.MethodGet, syncURL+"g", nil, nil); r.status != http.StatusServiceUnavailable || !strings.Contains(string(r.body), "timed out") {
		t.Fatalf("http %d %q", r.status, r.body)
	}
	h.wait(t, "document load failed", map[string]string{"transport": "http", "doc": "g"})
}

type timeoutStore struct{ *memstore.Store }

func (timeoutStore) GetUpdates(context.Context, string) ([][]byte, error) {
	return nil, fmt.Errorf("pg: %w", context.DeadlineExceeded)
}

// TestLog_HugeNameBounded: a 1 MiB document name with a failing load gives
// a line of a few kilobytes.
func TestLog_HugeNameBounded(t *testing.T) {
	h := &captureHandler{}
	url, _ := startTestServer(t, server.Options{Logger: slog.New(h), ReadLimit: 4 << 20, OnLoadDocument: func(string) ([]byte, error) { return nil, errors.New("no") }})
	x := hpDial(t, url)
	x.send(t, strings.Repeat("n", 1<<20), syncpkg.EncodeAuthToken(""))
	_, _, _ = x.ws.Read(x.ctx)
	r := h.wait(t, "document load failed", nil)
	size := 0
	for k, v := range r.attrs {
		size += len(k) + len(v)
	}
	if size > 2048 {
		t.Fatalf("line of %d bytes", size)
	}
	if strings.Contains(r.attrs["err"], strings.Repeat("n", 300)) {
		t.Fatalf("err carries %d bytes of the name", strings.Count(r.attrs["err"], "n"))
	}
}

// nameStore's writes fail with the document's name in the error.
type nameStore struct{ *memstore.Store }

func (nameStore) StoreUpdate(_ context.Context, name string, _ []byte) error {
	return fmt.Errorf("store %q: full", name)
}

// TestLog_HugeNameInAStoreError: the name an error quotes is cut as doc is.
func TestLog_HugeNameInAStoreError(t *testing.T) {
	h := &captureHandler{}
	url, _ := startTestServer(t, server.Options{Logger: slog.New(h), ReadLimit: 4 << 20, Store: nameStore{memstore.New()}})
	x := hpDial(t, url)
	x.ws.SetReadLimit(-1) // replies carry the name
	key := strings.Repeat("n", 100000)
	hpSync(t, x, key)
	x.send(t, key, syncpkg.EncodeSyncUpdate(hpUpdate(t, "v")))
	r := h.wait(t, "update not stored", nil)
	if strings.Contains(r.attrs["err"], strings.Repeat("n", 300)) || !strings.Contains(r.attrs["err"], "full") {
		t.Fatalf("err %d bytes: %.120q", len(r.attrs["err"]), r.attrs["err"])
	}
}

// TestLog_RefusalCausesLimitedApart: two causes within one second each get
// their line.
func TestLog_RefusalCausesLimitedApart(t *testing.T) {
	h := &captureHandler{}
	wsURL, s := startTestServer(t, server.Options{Logger: slog.New(h), MaxDocs: 1, MaxConnsPerDoc: 1})
	server.SetLogClock(s, (&stepClock{}).now)
	c := dialClient(t, wsURL, "a", 1)
	drain(c)
	defer c.close()
	// The dial returns after the handshake and the document is admitted
	// after it: wait, or the next connection to "a" could be admitted first.
	waitFor(t, 5*time.Second, func() bool { st := s.Stats(); return st.Documents == 1 && st.Connections == 1 })
	dialExpectClose(t, wsURL, "a")
	dialExpectClose(t, wsURL, "b")
	h.wait(t, "refused at a limit", map[string]string{"cause": "doc-conns"})
	h.wait(t, "refused at a limit", map[string]string{"cause": "server-docs"})
}

// TestLog_CloseDocumentOnAHocuspocusSocket: the socket's close is logged
// and its documents end closed by the server.
func TestLog_CloseDocumentOnAHocuspocusSocket(t *testing.T) {
	h := &captureHandler{}
	url, s := startTestServer(t, server.Options{Logger: slog.New(h)})
	x := hpDial(t, url)
	hpSync(t, x, "d")
	if err := s.CloseDocument(context.Background(), "d", true); err != nil {
		t.Fatal(err)
	}
	h.wait(t, "connection closed", map[string]string{"transport": "hocuspocus", "cause": "document closed by the server"})
	h.wait(t, "connection closed", map[string]string{"doc": "d", "cause": "closed by the server"})
}

// TestLog_EveryAuthRefusalWithoutTheToken: every refusal site, none logging
// the token.
func TestLog_EveryAuthRefusalWithoutTheToken(t *testing.T) {
	h := &captureHandler{}
	echo := func(tok string) error { return fmt.Errorf("token %s is not valid", tok) }
	// y-websocket with OnAuthenticate: the auth frame is refused.
	wsURL, s := startTestServer(t, server.Options{Logger: slog.New(h), OnAuthenticate: func(_, tok string) error { return echo(tok) }})
	h.srv.Store(s)
	c := dialClient(t, wsURL, "w", 1)
	c.read(t)
	c.write(t, syncpkg.EncodeAuthToken(secretToken))
	readUntilClosed(t, c)
	wantLevel(t, h.wait(t, "refused: not authorized", map[string]string{"doc": "w", "transport": "ws"}), slog.LevelDebug)

	// Hocuspocus without OnAuthenticate: OnConnect refuses the document.
	hpURL, _ := startTestServer(t, server.Options{Logger: slog.New(h), OnConnect: func(_, _ string, r *http.Request) error { return echo(secretToken) }})
	x := hpDial(t, hpURL)
	x.send(t, "h", syncpkg.EncodeAuthToken(secretToken))
	x.want(t, "h", syncpkg.MessageAuth)
	r := h.wait(t, "refused: not authorized", map[string]string{"doc": "h", "transport": "hocuspocus"})
	if !strings.HasPrefix(r.attrs["socket"], "hp-") || !strings.HasPrefix(r.attrs["conn"], "ws-") {
		t.Fatalf("%v", r.attrs)
	}

	// HTTP: a write refused by ReadOnly.
	_, syncURL, _ := startHTTPServer(t, server.Options{Logger: slog.New(h), OnHTTPRequest: openHTTP, ReadOnly: func(string, *http.Request) bool { return true }})
	httpDo(t, http.MethodPost, syncURL+"p?token="+secretToken, []byte{0, 0}, nil)
	h.wait(t, "refused: not authorized", map[string]string{"doc": "p", "transport": "http"})
	if strings.Contains(h.text(), secretToken) {
		t.Fatalf("the token is in the log:\n%s", h.text())
	}
}

// TestLog_HocuspocusSocketCloses: each way the server closes a Hocuspocus
// socket is a Debug line with its cause.
func TestLog_HocuspocusSocketCloses(t *testing.T) {
	cases := []struct {
		cause string
		opts  server.Options
		send  func(t *testing.T, x *hpSocket)
	}{
		{"expected a binary Hocuspocus frame", server.Options{}, func(t *testing.T, x *hpSocket) {
			_ = x.ws.Write(x.ctx, websocket.MessageText, []byte("hi"))
		}},
		{"invalid document routing key", server.Options{}, func(t *testing.T, x *hpSocket) {
			_ = x.ws.Write(x.ctx, websocket.MessageBinary, []byte{5, 'a'})
		}},
		{"no document name in the URL", server.Options{}, func(t *testing.T, x *hpSocket) {
			x.send(t, "", syncpkg.EncodeSyncStep1([]byte{0}))
		}},
		{"authentication timeout", server.Options{AuthTimeout: 50 * time.Millisecond, OnAuthenticate: func(string, string) error { return nil }}, func(*testing.T, *hpSocket) {}},
		{"too many pending documents", server.Options{OnAuthenticate: func(string, string) error { return nil }}, func(t *testing.T, x *hpSocket) {
			for i := 0; i < 101; i++ {
				x.send(t, fmt.Sprint(i), syncpkg.EncodeSyncStep1([]byte{0}))
			}
		}},
		{"unauthenticated message queue limit reached", server.Options{OnAuthenticate: func(string, string) error { return nil }}, func(t *testing.T, x *hpSocket) {
			for i := 0; i < 1001; i++ {
				x.send(t, fmt.Sprint(i%2), syncpkg.EncodeSyncStep1([]byte{0}))
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.cause, func(t *testing.T) {
			h := &captureHandler{}
			tc.opts.Logger = slog.New(h)
			url, s := startTestServer(t, tc.opts)
			h.srv.Store(s)
			x := hpDial(t, url)
			tc.send(t, x)
			r := h.wait(t, "connection closed", map[string]string{"cause": tc.cause, "transport": "hocuspocus"})
			wantLevel(t, r, slog.LevelDebug)
			if !strings.HasPrefix(r.attrs["conn"], "hp-") {
				t.Fatalf("%v", r.attrs)
			}
		})
	}
}

// TestLog_YWebsocketDecodeAndProviderLines: a frame that does not decode,
// and a Hocuspocus provider recognized after its first frame failed.
func TestLog_YWebsocketDecodeAndProviderLines(t *testing.T) {
	h := &captureHandler{}
	wsURL, s := startTestServer(t, server.Options{Logger: slog.New(h)})
	h.srv.Store(s)
	c := dialClient(t, wsURL, "doc", 1)
	c.read(t)
	c.write(t, []byte{0})
	readUntilClosed(t, c)
	r := h.wait(t, "connection closed: frame not handled", map[string]string{"doc": "doc"})
	if !strings.Contains(r.attrs["err"], "decode") {
		t.Fatalf("%v", r.attrs)
	}
	// A one-byte document name: [1 'x'] reads as an awareness frame that
	// fails to apply, with bytes left.
	p := dialClient(t, wsURL, "doc", 2)
	p.read(t)
	p.write(t, append(syncpkg.EncodeRoute("x"), syncpkg.EncodeAuthToken(strings.Repeat("t", 200))...))
	readUntilClosed(t, p)
	h.wait(t, "connection closed: Hocuspocus client on the y-websocket endpoint", map[string]string{"doc": "doc"})
	// The Hocuspocus endpoint refuses an upgrade with a body.
	req, _ := http.NewRequest(http.MethodGet, "http"+strings.TrimPrefix(wsURL, "ws")+"/", strings.NewReader("body"))
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
	h.wait(t, "refused at the handshake", map[string]string{"transport": "hocuspocus", "cause": "request body"})
}
