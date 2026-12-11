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
	"github.com/Deln0r/ygo/internal/memstore"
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
	// DocIdleTimeout parks the copy when the Document closes: it stays
	// resident and takes deliveries until Close.
	s := New(Options{Backplane: bp, DocIdleTimeout: time.Hour})
	d, err := s.OpenDocument(context.Background(), "doc")
	if err != nil {
		t.Fatal(err)
	}
	st := d.st
	d.Close()
	deliver := func(client uint64, value string) {
		// A client of its own each time, so no delivery is an item the
		// document already holds.
		other := doc.NewDocWithOptions(doc.Options{ClientID: client})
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
	deliver(9, "before")
	deliver(10, "also before")
	if !holds("before") || !holds("also before") {
		t.Fatal("a delivery before Close was not applied")
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Close let the parked copy go, which stops its deliveries too
	// (bpStopped); cleared here, so the seal alone is tested.
	st.bpStopped.Store(false)
	deliver(11, "after")
	if holds("after") {
		t.Error("a delivery after Close was applied")
	}
}

// blockingFlushStore holds every Flush of a document until released, once
// armed.
type blockingFlushStore struct {
	*memstore.Store
	armed    atomic.Bool
	entered  chan struct{}
	release  chan struct{}
	enterOne sync.Once
}

func (s *blockingFlushStore) Flush(ctx context.Context, name string) error {
	if s.armed.Load() {
		s.enterOne.Do(func() { close(s.entered) })
		<-s.release
	}
	return s.Store.Flush(ctx, name)
}

// TestShutdown_WaiterGivesUp: a connection waiting out a CloseDocument
// (its final flush held) gives up when Shutdown begins: its handler
// returns while the flush is still held.
func TestShutdown_WaiterGivesUp(t *testing.T) {
	store := &blockingFlushStore{Store: memstore.New(), entered: make(chan struct{}), release: make(chan struct{})}
	s := New(Options{Store: store})
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(h.URL, "http") + "/doc"
	a, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			if _, _, err := a.Read(ctx); err != nil {
				return
			}
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for s.Stats().Connections != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	store.armed.Store(true)
	go func() { _ = s.CloseDocument(context.Background(), "doc", true) }()
	<-store.entered // the document is closing, its final flush held
	b, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			if _, _, err := b.Read(ctx); err != nil {
				return
			}
		}
	}()
	time.Sleep(50 * time.Millisecond) // b's handler is waiting for the close
	done := make(chan error, 1)
	go func() { done <- s.Shutdown(context.Background()) }()
	deadline = time.Now().Add(3 * time.Second)
	for s.wsHandlers.count() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d WebSocket handlers still running while the flush is held", s.wsHandlers.count())
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(store.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestClientIDBits_ServerDocuments: the server's documents draw the
// configured width, with a Store and without, and again after a reload.
func TestClientIDBits_ServerDocuments(t *testing.T) {
	for _, withStore := range []bool{false, true} {
		opts := Options{ClientIDBits: 53}
		if withStore {
			opts.Store = memstore.New()
		}
		s := New(opts)
		for round := 0; round < 2; round++ { // the second load is a reload
			d, err := s.OpenDocument(context.Background(), "doc")
			if err != nil {
				t.Fatal(err)
			}
			if got := d.st.doc.ClientIDBits(); got != 53 {
				t.Errorf("store=%v round %d: ClientIDBits %d", withStore, round, got)
			}
			d.Close()
			if withStore {
				_ = s.CloseDocument(context.Background(), "doc", true)
			}
		}
		_ = s.Close(context.Background())
	}
	s := New(Options{})
	d, _ := s.OpenDocument(context.Background(), "doc")
	if got := d.st.doc.ClientIDBits(); got != 32 {
		t.Errorf("default ClientIDBits %d", got)
	}
	d.Close()
	_ = s.Close(context.Background())
}

// TestClientIDBits_AfterACollision: an update from another writer with the
// server document's client ID makes its next write draw a new ID, of the
// configured width.
func TestClientIDBits_AfterACollision(t *testing.T) {
	s := New(Options{ClientIDBits: 53})
	defer s.Close(context.Background())
	d, err := s.OpenDocument(context.Background(), "doc")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	taken := d.st.doc.ClientID()
	other := doc.NewDocWithOptions(doc.Options{ClientID: taken})
	txn := other.WriteTxn()
	types.NewArray(txn.GetOrCreateBranch("items")).Push(txn, "theirs")
	txn.Commit()
	if err := d.ApplyUpdate(context.Background(), encoding.EncodeStateAsUpdate(other)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Apply(context.Background(), func(txn *doc.TransactionMut) error {
		types.NewArray(txn.GetOrCreateBranch("items")).Push(txn, "ours")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	now := d.st.doc.ClientID()
	if now == taken || d.st.doc.ClientIDBits() != 53 || now >= 1<<53 {
		t.Errorf("after a collision: ID %d (was %d), width %d", now, taken, d.st.doc.ClientIDBits())
	}
}
