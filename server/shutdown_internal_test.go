package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
	"github.com/Deln0r/ygo/internal/types"
)

// TestShutdown_HandlerHeldAfterAccept: a WebSocket accepted and held
// (afterAccept) while Shutdown begins is registered, so Shutdown closes it;
// the handler, let go, is refused at admission (no OnConnect), and Shutdown
// waits for it.
func TestShutdown_HandlerHeldAfterAccept(t *testing.T) {
	accepted, release := make(chan struct{}), make(chan struct{})
	var connected atomic.Bool
	s := New(Options{OnConnect: func(string, string, *http.Request) error {
		connected.Store(true)
		return nil
	}})
	var once sync.Once
	s.afterAccept = func() {
		once.Do(func() {
			close(accepted)
			<-release
		})
	}
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	code := make(chan websocket.StatusCode, 1)
	go func() {
		ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.URL, "http")+"/room", nil)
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
	<-accepted
	done := make(chan error, 1)
	go func() { done <- s.Shutdown(context.Background()) }()
	if c := <-code; c != websocket.StatusGoingAway {
		t.Errorf("the held socket closed with %v", c)
	}
	select {
	case err := <-done:
		t.Fatalf("Shutdown returned %v while the handler was held", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown did not return")
	}
	if connected.Load() {
		t.Error("the held connection was admitted")
	}
}

// TestTransport_Attach: a connection is handed to its transport unless
// Shutdown is closing it, which the caller then closes itself.
func TestTransport_Attach(t *testing.T) {
	c := &conn{}
	tr := &transport{}
	if !tr.attach(c) || tr.c != c {
		t.Fatal("attach to an open transport")
	}
	tr = &transport{closing: true}
	if tr.attach(c) || tr.c != nil {
		t.Fatal("attach to a transport Shutdown is closing")
	}
}

// TestShutdown_RegistrationAfterTheBarrier: a transport registered after
// Shutdown began is refused (its handler closes it), never missed.
func TestShutdown_RegistrationAfterTheBarrier(t *testing.T) {
	s := New(Options{})
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.registerTransport(&transport{}) {
		t.Fatal("a transport registered after Shutdown")
	}
	if s.wsHandlers.tryAdd() || s.httpHandlers.tryAdd() {
		t.Fatal("a handler counted after Shutdown")
	}
}

// capturingBackplane keeps the handler of each subscription.
type capturingBackplane struct {
	mu       sync.Mutex
	handlers map[string]func([]byte)
}

func (b *capturingBackplane) Publish(context.Context, string, []byte) error { return nil }
func (b *capturingBackplane) Subscribe(name string, h func([]byte)) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.handlers == nil {
		b.handlers = map[string]func([]byte){}
	}
	b.handlers[name] = h
	return func() {}, nil
}
func (b *capturingBackplane) Close() error { return nil }

// TestClose_SealsBackplaneDeliveries: a Backplane delivery after Close
// began is dropped: nothing is applied or queued after the outboxes were
// waited for.
func TestClose_SealsBackplaneDeliveries(t *testing.T) {
	bp := &capturingBackplane{}
	s := New(Options{Backplane: bp})
	d, err := s.OpenDocument(context.Background(), "doc")
	if err != nil {
		t.Fatal(err)
	}
	st := d.st
	d.Close()
	deliver := func(value string) {
		other := doc.NewDocWithOptions(doc.Options{ClientID: 9})
		txn := other.WriteTxn()
		types.NewArray(txn.GetOrCreateBranch("items")).Push(txn, value)
		txn.Commit()
		bp.mu.Lock()
		h := bp.handlers["doc"]
		bp.mu.Unlock()
		h(append([]byte{backplaneKindDoc}, encoding.EncodeStateAsUpdate(other)...))
	}
	holds := func(value string) bool {
		local := doc.NewDoc()
		if err := encoding.ApplyUpdate(local, encoding.EncodeStateAsUpdate(st.doc)); err != nil {
			t.Fatal(err)
		}
		for _, v := range types.NewArray(local.Branch("items")).ToSlice() {
			if v == value {
				return true
			}
		}
		return false
	}
	deliver("before")
	if !holds("before") {
		t.Fatal("a delivery before Close was not applied")
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	deliver("after")
	if holds("after") {
		t.Error("a delivery after Close was applied")
	}
}
