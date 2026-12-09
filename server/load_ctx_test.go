package server_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/memstore"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/server"
)

// ctxStore holds GetUpdates until its ctx ends.
type ctxStore struct {
	*memstore.Store
	entered chan struct{}
}

func (s *ctxStore) GetUpdates(ctx context.Context, name string) ([][]byte, error) {
	close(s.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestShutdown_CutsALoadShort: a load waiting on its context (the hook's,
// or the Store's) ends when Shutdown begins: Shutdown returns without a
// ctx of its own, the connection is not admitted, no document stays, and
// no load failure is logged.
func TestShutdown_CutsALoadShort(t *testing.T) {
	for _, viaStore := range []bool{false, true} {
		var buf syncBuffer
		var connected atomic.Bool
		loading := make(chan struct{})
		opts := server.Options{
			Logger: slog.New(slog.NewTextHandler(&buf, nil)),
			OnConnect: func(string, string, *http.Request) error {
				connected.Store(true)
				return nil
			},
		}
		if viaStore {
			opts.Store = &ctxStore{Store: memstore.New(), entered: loading}
		} else {
			opts.OnLoadDocumentContext = func(ctx context.Context, _ string) ([]byte, error) {
				close(loading)
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}
		srv := server.New(opts)
		wsURL, _ := shutdownServer(t, srv)
		code := make(chan websocket.StatusCode, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ws, _, err := websocket.Dial(ctx, wsURL+"/doc", nil)
			if err != nil {
				code <- -2
				return
			}
			for {
				if _, _, err := ws.Read(ctx); err != nil {
					code <- websocket.CloseStatus(err)
					return
				}
			}
		}()
		<-loading
		done := make(chan error, 1)
		go func() { done <- srv.Shutdown(context.Background()) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("store=%v: %v", viaStore, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("store=%v: Shutdown did not cut the load short", viaStore)
		}
		if c := <-code; c != websocket.StatusGoingAway {
			t.Errorf("store=%v: the connection closed with %v", viaStore, c)
		}
		if connected.Load() || srv.Stats().Documents != 0 {
			t.Errorf("store=%v: admitted %v, %d documents", viaStore, connected.Load(), srv.Stats().Documents)
		}
		if strings.Contains(buf.String(), "load") {
			t.Errorf("store=%v: a load failure was logged:\n%s", viaStore, buf.String())
		}
	}
}

// TestLoadContext_ServerOperations: a server operation's load ends with
// its ctx (its error), and with Shutdown (ErrServerClosed).
func TestLoadContext_ServerOperations(t *testing.T) {
	loading := make(chan struct{}, 2)
	srv := server.New(server.Options{OnLoadDocumentContext: func(ctx context.Context, _ string) ([]byte, error) {
		loading <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() {
		_, err := srv.OpenDocument(ctx, "a")
		got <- err
	}()
	<-loading
	cancel()
	if err := <-got; !errors.Is(err, context.Canceled) {
		t.Errorf("OpenDocument with its ctx cancelled: %v", err)
	}
	go func() {
		_, err := srv.OpenDocument(context.Background(), "b")
		got <- err
	}()
	<-loading
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-got; !errors.Is(err, server.ErrServerClosed) {
		t.Errorf("OpenDocument cut short by Shutdown: %v", err)
	}
}

// TestLoadContext_HTTPSyncDuringShutdown: an HTTP sync read whose load
// Shutdown cuts short answers 503, without a load failure logged.
func TestLoadContext_HTTPSyncDuringShutdown(t *testing.T) {
	var buf syncBuffer
	loading := make(chan struct{})
	srv := server.New(server.Options{
		Logger:        slog.New(slog.NewTextHandler(&buf, nil)),
		OnHTTPRequest: openHTTP,
		OnLoadDocumentContext: func(ctx context.Context, _ string) ([]byte, error) {
			close(loading)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	_, syncURL := shutdownServer(t, srv)
	status := make(chan int, 1)
	go func() { status <- httpDo(t, "GET", syncURL+"doc", nil, nil).status }()
	<-loading
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s := <-status; s != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", s)
	}
	if strings.Contains(buf.String(), "load") {
		t.Errorf("a load failure was logged:\n%s", buf.String())
	}
}

// TestLoadContext_WinsOverThePlainHook: with both hooks set, the context
// one is called.
func TestLoadContext_WinsOverThePlainHook(t *testing.T) {
	var plain, withCtx atomic.Bool
	srv := server.New(server.Options{
		OnLoadDocument: func(string) ([]byte, error) { plain.Store(true); return nil, nil },
		OnLoadDocumentContext: func(context.Context, string) ([]byte, error) {
			withCtx.Store(true)
			return nil, nil
		},
	})
	defer srv.Close(context.Background())
	d, err := srv.OpenDocument(context.Background(), "doc")
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	if plain.Load() || !withCtx.Load() {
		t.Errorf("plain called %v, context called %v", plain.Load(), withCtx.Load())
	}
}

// TestNew_ClientIDBitsChecked: New refuses a width outside 0 and 32..53.
func TestNew_ClientIDBitsChecked(t *testing.T) {
	for _, bits := range []int{-1, 1, 31, 54, 64} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("ClientIDBits %d accepted", bits)
				}
			}()
			server.New(server.Options{ClientIDBits: bits})
		}()
	}
	for _, bits := range []int{0, 32, 53} {
		_ = server.New(server.Options{ClientIDBits: bits}).Close(context.Background())
	}
}

// unsubSpy is a Backplane that counts the subscriptions let go, and how
// many were let go when it was closed.
type unsubSpy struct {
	subs, unsubs, unsubsAtClose atomic.Int32
}

func (b *unsubSpy) Publish(context.Context, string, []byte) error { return nil }
func (b *unsubSpy) Subscribe(string, func([]byte)) (func(), error) {
	b.subs.Add(1)
	return func() { b.unsubs.Add(1) }, nil
}
func (b *unsubSpy) Close() error {
	b.unsubsAtClose.Store(b.unsubs.Load())
	return nil
}

// TestLoadContext_MoreOutcomes: a seed that fails to apply after Shutdown
// began is ErrServerClosed too, and Apply's cut load is ErrServerClosed; a
// load that ignores the cancel and succeeds gives its server operation the
// document; a cut load lets its Backplane subscription go before Close; an
// HTTP client that goes away ends its load.
func TestLoadContext_MoreOutcomes(t *testing.T) {
	t.Run("bad seed after the cancel", func(t *testing.T) {
		loading := make(chan struct{})
		srv := server.New(server.Options{OnLoadDocumentContext: func(ctx context.Context, _ string) ([]byte, error) {
			close(loading)
			<-ctx.Done()
			return []byte{0xff}, nil
		}})
		got := make(chan error, 1)
		go func() {
			_, err := srv.Apply(context.Background(), "doc", func(*doc.TransactionMut) error { return nil })
			got <- err
		}()
		<-loading
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := <-got; !errors.Is(err, server.ErrServerClosed) {
			t.Errorf("Apply: %v", err)
		}
	})
	t.Run("a load that ignores the cancel", func(t *testing.T) {
		loading := make(chan struct{})
		srv := server.New(server.Options{OnLoadDocumentContext: func(ctx context.Context, _ string) ([]byte, error) {
			close(loading)
			<-ctx.Done()
			return nil, nil
		}})
		got := make(chan *server.Document, 1)
		go func() {
			d, err := srv.OpenDocument(context.Background(), "doc")
			if err != nil {
				t.Error(err)
			}
			got <- d
		}()
		<-loading
		done := make(chan error, 1)
		go func() { done <- srv.Shutdown(context.Background()) }()
		d := <-got
		if d == nil {
			t.Fatal("no document")
		}
		d.Close()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the subscription let go", func(t *testing.T) {
		bp := &unsubSpy{}
		loading := make(chan struct{})
		srv := server.New(server.Options{Backplane: bp, OnLoadDocumentContext: func(ctx context.Context, _ string) ([]byte, error) {
			close(loading)
			<-ctx.Done()
			return nil, ctx.Err()
		}})
		got := make(chan error, 1)
		go func() {
			_, err := srv.OpenDocument(context.Background(), "doc")
			got <- err
		}()
		<-loading
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		<-got
		if bp.subs.Load() != 1 || bp.unsubsAtClose.Load() != 1 {
			t.Errorf("%d subscriptions, %d let go before the Backplane closed", bp.subs.Load(), bp.unsubsAtClose.Load())
		}
	})
	t.Run("an HTTP client that goes away", func(t *testing.T) {
		loading := make(chan struct{})
		ended := make(chan error, 1)
		srv := server.New(server.Options{OnHTTPRequest: openHTTP, OnLoadDocumentContext: func(ctx context.Context, _ string) ([]byte, error) {
			close(loading)
			<-ctx.Done()
			ended <- ctx.Err()
			return nil, ctx.Err()
		}})
		_, syncURL := shutdownServer(t, srv)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			req, _ := http.NewRequestWithContext(ctx, "GET", syncURL+"doc", nil)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}()
		<-loading
		cancel()
		select {
		case err := <-ended:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("the load ended with %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the load did not end when its client went away")
		}
	})
	t.Run("a Hocuspocus key", func(t *testing.T) {
		loading := make(chan struct{})
		var connected atomic.Bool
		var buf syncBuffer
		srv := server.New(server.Options{
			Logger:         slog.New(slog.NewTextHandler(&buf, nil)),
			OnAuthenticate: func(string, string) error { return nil },
			OnConnect:      func(string, string, *http.Request) error { connected.Store(true); return nil },
			OnLoadDocumentContext: func(ctx context.Context, _ string) ([]byte, error) {
				close(loading)
				<-ctx.Done()
				return nil, ctx.Err()
			},
		})
		wsURL, _ := shutdownServer(t, srv)
		c := hpDial(t, wsURL)
		code := closeCode(c.ws)
		c.send(t, "k1", syncpkg.EncodeAuthToken("token"))
		<-loading
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := <-code; got != websocket.StatusGoingAway {
			t.Errorf("the socket closed with %v", got)
		}
		if connected.Load() {
			t.Error("the key was admitted")
		}
		if strings.Contains(buf.String(), "load") {
			t.Errorf("a load failure was logged:\n%s", buf.String())
		}
	})
	t.Run("ApplyUpdate and an HTTP POST", func(t *testing.T) {
		loading := make(chan struct{}, 2)
		srv := server.New(server.Options{OnHTTPRequest: openHTTP, OnLoadDocumentContext: func(ctx context.Context, _ string) ([]byte, error) {
			loading <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		}})
		_, syncURL := shutdownServer(t, srv)
		applied := make(chan error, 1)
		go func() { applied <- srv.ApplyUpdate(context.Background(), "a", hpUpdate(t, "x")) }()
		posted := make(chan int, 1)
		go func() { posted <- httpDo(t, "POST", syncURL+"b", hpUpdate(t, "y"), nil).status }()
		// Loads run one at a time (under the document lock): the second
		// starts with its context already ended, or is refused at entry.
		<-loading
		time.Sleep(20 * time.Millisecond)
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := <-applied; !errors.Is(err, server.ErrServerClosed) {
			t.Errorf("ApplyUpdate: %v", err)
		}
		if st := <-posted; st != http.StatusServiceUnavailable {
			t.Errorf("POST: %d", st)
		}
	})
}
