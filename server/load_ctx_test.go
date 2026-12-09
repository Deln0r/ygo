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

	"github.com/Deln0r/ygo/internal/memstore"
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
