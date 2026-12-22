package server

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
	"github.com/Deln0r/ygo/internal/memstore"
	"github.com/Deln0r/ygo/internal/types"
)

// effects is what leaves a copy: rows in the Store, Backplane publishes
// and OnChange calls.
type effects struct{ rows, published, changes int }

func (r *residencyRig) effects(t *testing.T) effects {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.s.waitOutboxes(ctx); err != nil {
		t.Fatal(err)
	}
	rows, _ := r.store.GetUpdates(context.Background(), "doc")
	return effects{len(rows), int(r.bp.published.Load()), int(r.changes.Load())}
}

// A delivery that read the copy's stop flag before the server let the copy
// go applies to it afterwards: the server does not wait for deliveries in
// flight, since an eviction can run inside one (an observer closing the
// document) and a wait could then never end. The delivery completes as it
// would in a resident copy: the copy takes the update, and the format
// cleanup its commit makes is stored, published and reported once. That
// cleanup must not be dropped: the instance a client wrote to may make
// none (TestRelay_ClusterCleanupOfTheReceiver), and it can be made before
// the copy is let go and queued after. Accepted in docs/tech-debt.md ("A
// backplane delivery can reach a document the server let go").
func TestBackplaneResidency_DeliveryPastTheCheck(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		opts  Options
		letGo func(t *testing.T, r *residencyRig)
	}{
		{"idle sweep", Options{DocIdleTimeout: time.Hour}, func(t *testing.T, r *residencyRig) {
			r.s.docsMu.Lock()
			r.st.idleSince = time.Now().Add(-2 * time.Hour)
			r.s.docsMu.Unlock()
			r.s.sweepIdle(ctx)
		}},
		{"MaxIdleDocs", Options{DocIdleTimeout: time.Hour, MaxIdleDocs: 1}, func(t *testing.T, r *residencyRig) {
			d, err := r.s.OpenDocument(ctx, "other")
			if err != nil {
				t.Fatal(err)
			}
			d.Close()
		}},
		{"CloseDocument", Options{DocIdleTimeout: time.Hour}, func(t *testing.T, r *residencyRig) {
			if err := r.s.CloseDocument(ctx, "doc", false); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newResidencyRig(t, c.opts)
			if r.st.bpStopped.Load() {
				t.Fatal("the parked copy is stopped before the test lets it go")
			}
			before := encoding.EncodeStateAsUpdate(r.st.doc)
			was := r.effects(t)
			var once sync.Once
			testAfterDeliveryCheck = func(st *docState) {
				if st == r.st {
					once.Do(func() { c.letGo(t, r) })
				}
			}
			t.Cleanup(func() { testAfterDeliveryCheck = nil })
			r.bp.handler(t, "doc", 0)(docMsg(r.boldB))
			testAfterDeliveryCheck = nil
			if !r.st.bpStopped.Load() {
				t.Fatal("the copy was not let go inside the window")
			}
			if bytes.Equal(encoding.EncodeStateAsUpdate(r.st.doc), before) {
				t.Fatal("the delivery did not apply")
			}
			got := r.effects(t)
			if got.rows != was.rows+1 || got.published != was.published+1 || got.changes != was.changes+1 {
				t.Errorf("the cleanup of a delivery past the check did not go out once: %+v -> %+v", was, got)
			}
		})
	}
}

// heldStore holds StoreUpdate, once armed, until release is closed.
type heldStore struct {
	*memstore.Store
	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
}

func (h *heldStore) StoreUpdate(ctx context.Context, name string, u []byte) error {
	h.mu.Lock()
	armed := h.armed
	h.armed = false
	h.mu.Unlock()
	if armed {
		close(h.entered)
		<-h.release
	}
	return h.Store.StoreUpdate(ctx, name, u)
}

// A cleanup queued while the copy was resident goes out after the copy is
// let go: stored, published and reported. The outbox is held on an earlier
// change, so the cleanup leaves the queue after the copy is let go:
// dropping a stopped copy's changes in the outbox would lose it.
func TestBackplaneResidency_QueuedBeforeLetGoGoesOut(t *testing.T) {
	ctx := context.Background()
	held := &heldStore{Store: memstore.New(), entered: make(chan struct{}), release: make(chan struct{})}
	bp := &genBackplane{}
	var changes int32
	var mu sync.Mutex
	s := New(Options{Backplane: bp, Store: held, DocIdleTimeout: time.Hour,
		OnChange: func(string, []byte) { mu.Lock(); changes++; mu.Unlock() }})
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	d, err := s.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	st := d.st
	start, boldA, boldB := boldedTwice(t)
	h := bp.handler(t, "doc", 0)
	h(docMsg(start))
	h(docMsg(boldA))
	d.Close()
	rows, _ := held.GetUpdates(ctx, "doc")
	published := bp.published.Load()
	held.mu.Lock()
	held.armed = true
	held.mu.Unlock()
	first := doc.NewDocWithOptions(doc.Options{ClientID: 9})
	txn := first.WriteTxn()
	types.NewArray(txn.GetOrCreateBranch("a")).Push(txn, "first")
	txn.Commit()
	s.queueOwnChange(st, encoding.EncodeStateAsUpdate(first)) // its store held
	select {
	case <-held.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first change never reached the Store")
	}
	h(docMsg(boldB)) // resident: its cleanup is queued behind the first
	s.docsMu.Lock()
	st.idleSince = time.Now().Add(-2 * time.Hour)
	s.docsMu.Unlock()
	s.sweepIdle(ctx)
	if !st.bpStopped.Load() {
		t.Fatal("the copy was not let go")
	}
	close(held.release)
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.waitOutboxes(wctx); err != nil {
		t.Fatal(err)
	}
	after, _ := held.GetUpdates(ctx, "doc")
	mu.Lock()
	n := changes
	mu.Unlock()
	if len(after) != len(rows)+2 || bp.published.Load() != published+2 || n != 2 {
		t.Fatalf("the changes queued while resident did not go out once each: rows %d -> %d, publishes %d -> %d, OnChange %d",
			len(rows), len(after), published, bp.published.Load(), n)
	}
}
