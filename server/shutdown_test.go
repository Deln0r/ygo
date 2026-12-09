package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo/internal/memstore"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/server"
	"github.com/Deln0r/ygo/server/backplane"
)

// shutdownServer serves srv's WebSocket handler at / and HTTP sync at
// /sync/; the test calls Shutdown itself.
func shutdownServer(t *testing.T, srv *server.Server) (wsURL, syncURL string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/", srv.Handler())
	mux.Handle("/sync/", srv.HTTPSyncHandler())
	hs := httptest.NewServer(mux)
	t.Cleanup(func() {
		hs.Close()
		_ = srv.Close(context.Background())
	})
	return "ws://" + strings.TrimPrefix(hs.URL, "http://"), hs.URL + "/sync/"
}

// closeCode reads ws in the background until it closes, answering the
// server's close frame at once (a test client that does not read holds
// the server's close handshake for its 5 s), and reports the close code.
func closeCode(ws *websocket.Conn) <-chan websocket.StatusCode {
	ch := make(chan websocket.StatusCode, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for {
			if _, _, err := ws.Read(ctx); err != nil {
				ch <- websocket.CloseStatus(err)
				return
			}
		}
	}()
	return ch
}

// TestShutdown_ClosesEveryConnection: Shutdown closes a y-websocket
// connection, a Hocuspocus socket with two keys and one with none, each
// with 1001, and every admitted connection's disconnect hook has run when
// it returns.
func TestShutdown_ClosesEveryConnection(t *testing.T) {
	var mu sync.Mutex
	left := map[string]int{}
	srv := server.New(server.Options{
		OnAuthenticate: func(string, string) error { return nil },
		OnDisconnectContext: func(di server.DisconnectInfo) {
			time.Sleep(50 * time.Millisecond) // a hook that takes a while
			mu.Lock()
			left[di.DocName]++
			mu.Unlock()
		},
	})
	wsURL, _ := shutdownServer(t, srv)
	y := dialClient(t, wsURL, "ydoc", 1)
	defer y.close()
	y.read(t)
	two := hpDial(t, wsURL)
	two.auth(t, "k1", "token", syncpkg.ScopeReadWrite)
	two.auth(t, "k2", "token", syncpkg.ScopeReadWrite)
	none := hpDial(t, wsURL)
	codes := map[string]<-chan websocket.StatusCode{"y-websocket": closeCode(y.conn), "Hocuspocus with two keys": closeCode(two.ws), "Hocuspocus with no key": closeCode(none.ws)}
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := fmt.Sprint(left)
	mu.Unlock()
	if got != "map[k1:1 k2:1 ydoc:1]" {
		t.Errorf("disconnect hooks %s, want each connection's once", got)
	}
	for name, ch := range codes {
		if code := <-ch; code != websocket.StatusGoingAway {
			t.Errorf("%s: close %v", name, code)
		}
	}
}

// TestShutdown_RefusesAfterward: after Shutdown a WebSocket upgrade, a
// Hocuspocus upgrade and an HTTP sync request get 503.
func TestShutdown_RefusesAfterward(t *testing.T) {
	srv := server.New(server.Options{OnHTTPRequest: openHTTP})
	wsURL, syncURL := shutdownServer(t, srv)
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{wsURL + "/doc", wsURL} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, resp, err := websocket.Dial(ctx, u, nil)
		cancel()
		if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s: dial after Shutdown: err %v, response %+v", u, err, resp)
		}
	}
	if r := httpDo(t, "GET", syncURL+"doc", nil, nil); r.status != http.StatusServiceUnavailable {
		t.Errorf("HTTP sync after Shutdown: %d", r.status)
	}
}

// TestShutdown_WaitsForHandlersInFlight: a WebSocket handler held in
// DocNameFn and an HTTP sync request held in OnHTTPRequest when Shutdown
// begins are waited for; the WebSocket one is then closed, not admitted.
func TestShutdown_WaitsForHandlersInFlight(t *testing.T) {
	inName, inHTTP := make(chan struct{}), make(chan struct{})
	releaseWS, releaseHTTP := make(chan struct{}), make(chan struct{})
	var connected atomic.Bool
	srv := server.New(server.Options{
		DocNameFn: func(r *http.Request) string {
			if r.URL.Path == "/held" {
				close(inName)
				<-releaseWS
			}
			return strings.TrimPrefix(r.URL.Path, "/")
		},
		OnHTTPRequest: func(*http.Request, string, bool) error {
			close(inHTTP)
			<-releaseHTTP
			return nil
		},
		OnConnect: func(string, string, *http.Request) error {
			connected.Store(true)
			return nil
		},
	})
	wsURL, syncURL := shutdownServer(t, srv)
	dialed := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, _, err := websocket.Dial(ctx, wsURL+"/held", nil)
		if err == nil {
			_, _, err = c.Read(ctx)
		}
		dialed <- err
	}()
	got := make(chan int, 1)
	go func() {
		got <- httpDo(t, "GET", syncURL+"doc", nil, nil).status
	}()
	<-inName
	<-inHTTP
	done := make(chan error, 1)
	go func() { done <- srv.Shutdown(context.Background()) }()
	select {
	case err := <-done:
		t.Fatalf("Shutdown returned %v with two handlers still running", err)
	case <-time.After(200 * time.Millisecond):
	}
	// Each is waited for on its own.
	close(releaseWS)
	select {
	case err := <-done:
		t.Fatalf("Shutdown returned %v with the HTTP request still running", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(releaseHTTP)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown did not return")
	}
	if status := <-got; status != http.StatusOK {
		t.Errorf("the HTTP request in flight: %d", status)
	}
	if err := <-dialed; err == nil || (websocket.CloseStatus(err) != websocket.StatusGoingAway && !strings.Contains(err.Error(), "503")) {
		t.Errorf("the WebSocket in flight: %v", err)
	}
	if connected.Load() {
		t.Error("a connection was admitted after Shutdown began")
	}
}

// TestShutdown_LoadAcrossTheBarrier: a connection whose document is
// loading when Shutdown begins is refused once the load ends (no
// OnConnect), the document it loaded is let go, and Shutdown returns its
// ctx error on time meanwhile, then the full result to a later call.
func TestShutdown_LoadAcrossTheBarrier(t *testing.T) {
	loading, release := make(chan struct{}), make(chan struct{})
	var connected atomic.Bool
	srv := server.New(server.Options{
		OnLoadDocument: func(string) ([]byte, error) {
			close(loading)
			<-release
			return nil, nil
		},
		OnConnect: func(string, string, *http.Request) error {
			connected.Store(true)
			return nil
		},
	})
	wsURL, _ := shutdownServer(t, srv)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if c, _, err := websocket.Dial(ctx, wsURL+"/doc", nil); err == nil {
			_, _, _ = c.Read(ctx)
		}
	}()
	<-loading
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	start := time.Now()
	err := srv.Shutdown(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("Shutdown during a load: %v after %v", err, time.Since(start))
	}
	close(release)
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if connected.Load() {
		t.Error("the connection whose load crossed the barrier was admitted")
	}
	if st := srv.Stats(); st.Documents != 0 || st.Connections != 0 {
		t.Errorf("left after Shutdown: %+v", st)
	}
}

// failingFlushStore fails or panics on Flush.
type failingFlushStore struct {
	*memstore.Store
	panics bool
}

func (s *failingFlushStore) Flush(context.Context, string) error {
	if s.panics {
		panic("flush boom")
	}
	return errors.New("disk gone")
}

// TestShutdown_ReportsFlushFailures: a document whose connection Shutdown
// closed fails its final flush, or panics in it: Shutdown returns
// ErrFlushFailed, and the disconnect hook still ran.
func TestShutdown_ReportsFlushFailures(t *testing.T) {
	for _, panics := range []bool{false, true} {
		var left atomic.Int32
		srv := server.New(server.Options{
			Store:               &failingFlushStore{Store: memstore.New(), panics: panics},
			OnDisconnectContext: func(server.DisconnectInfo) { left.Add(1) },
		})
		wsURL, _ := shutdownServer(t, srv)
		c := dialClient(t, wsURL, "doc", 1)
		c.read(t)
		pushItem(t, c, "items", "x")
		closeCode(c.conn)
		err := srv.Shutdown(context.Background())
		c.close()
		if !errors.Is(err, server.ErrFlushFailed) {
			t.Errorf("panics=%v: Shutdown %v, want ErrFlushFailed", panics, err)
		}
		if left.Load() != 1 {
			t.Errorf("panics=%v: %d disconnect hooks", panics, left.Load())
		}
	}
}

// TestShutdown_Concurrent: Shutdown and Close from many goroutines at once
// all return; later Shutdown calls return the first one's result.
func TestShutdown_Concurrent(t *testing.T) {
	for round := 0; round < 10; round++ {
		srv := server.New(server.Options{Store: memstore.New(), AwarenessTimeout: time.Hour})
		wsURL, _ := shutdownServer(t, srv)
		c := dialClient(t, wsURL, "doc", 1)
		c.read(t)
		closeCode(c.conn)
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(2)
			go func() { defer wg.Done(); _ = srv.Shutdown(context.Background()) }()
			go func() { defer wg.Done(); _ = srv.Close(context.Background()) }()
		}
		wg.Wait()
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		c.close()
	}
}

// TestShutdown_AfterClose: Close leaves a connection working, as before;
// a Shutdown after it closes the connection and runs its hook.
func TestShutdown_AfterClose(t *testing.T) {
	var left atomic.Int32
	srv := server.New(server.Options{OnDisconnectContext: func(server.DisconnectInfo) { left.Add(1) }})
	wsURL, _ := shutdownServer(t, srv)
	a := dialClient(t, wsURL, "doc", 1)
	a.read(t)
	b := dialClient(t, wsURL, "doc", 2)
	b.read(t)
	if err := srv.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	pushItem(t, a, "items", "after-close")
	awaitContains(t, b, "after-close")
	closeCode(a.conn)
	closeCode(b.conn)
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if left.Load() != 2 {
		t.Errorf("%d disconnect hooks after Shutdown, want 2", left.Load())
	}
	a.close()
	b.close()
}

// panicBackplane panics in Close, once.
type panicBackplane struct {
	backplane.Backplane
	panicked atomic.Bool
}

func (b *panicBackplane) Close() error {
	if b.panicked.CompareAndSwap(false, true) {
		panic("backplane boom")
	}
	return b.Backplane.Close()
}

// TestShutdown_BackplanePanicAndLaterCalls: a Backplane whose Close panics
// is an error of Shutdown, and a later Close returns; a Shutdown with a
// ctx that already ended returns that ctx's error, even once the work is
// done.
func TestShutdown_BackplanePanicAndLaterCalls(t *testing.T) {
	hub := backplane.NewMemory()
	t.Cleanup(func() { _ = hub.Close() })
	srv := server.New(server.Options{Backplane: &panicBackplane{Backplane: hub.Conn()}})
	shutdownServer(t, srv)
	if err := srv.Shutdown(context.Background()); err == nil || !strings.Contains(err.Error(), "backplane boom") {
		t.Fatalf("Shutdown: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Close(ctx); err != nil {
		t.Fatalf("a Close after it: %v", err)
	}
	ended, end := context.WithCancel(context.Background())
	end()
	for i := 0; i < 20; i++ { // a select between two ready cases picks either
		if err := srv.Shutdown(ended); !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown with an ended ctx: %v", err)
		}
	}
}

// TestClose_BackplanePanicIsAnError: a plain Close whose Backplane panics
// returns an error instead of the panic, and a later Close returns.
func TestClose_BackplanePanicIsAnError(t *testing.T) {
	hub := backplane.NewMemory()
	t.Cleanup(func() { _ = hub.Close() })
	srv := server.New(server.Options{Backplane: &panicBackplane{Backplane: hub.Conn()}})
	if err := srv.Close(context.Background()); err == nil || !strings.Contains(err.Error(), "backplane boom") {
		t.Fatalf("Close: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Close(ctx); err != nil {
		t.Fatalf("a later Close: %v", err)
	}
}
