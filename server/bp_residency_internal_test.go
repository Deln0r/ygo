package server

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
	"github.com/Deln0r/ygo/internal/memstore"
	"github.com/Deln0r/ygo/internal/types"
)

// A Backplane may still call a handler it admitted before the server
// unsubscribed (backplane.Backplane). These tests deliver through a
// subscription's handler after the server let the copy go, which a real
// adapter does only in that narrow window, and check the copy takes
// nothing.

// genBackplane keeps every handler of every subscription, by generation:
// handler(name, 0) is the first copy's, handler(name, 1) a reload's. Its
// unsubscribe does nothing, so a handler stays callable.
type genBackplane struct {
	mu        sync.Mutex
	handlers  map[string][]func([]byte)
	published atomic.Int32
}

func (b *genBackplane) Publish(context.Context, string, []byte) error {
	b.published.Add(1)
	return nil
}

func (b *genBackplane) Subscribe(name string, h func([]byte)) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.handlers == nil {
		b.handlers = map[string][]func([]byte){}
	}
	b.handlers[name] = append(b.handlers[name], h)
	return func() {}, nil
}

func (b *genBackplane) Close() error { return nil }

func (b *genBackplane) handler(t *testing.T, name string, gen int) func([]byte) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.handlers[name]) <= gen {
		t.Fatalf("no subscription %d for %q (have %d)", gen, name, len(b.handlers[name]))
	}
	return b.handlers[name][gen]
}

// boldedTwice gives three updates of another instance's text: the text,
// a bold from one client and the same bold from another. Applied in that
// order, the last makes the receiver run a format cleanup, a follow-up the
// server stores and publishes as its own change.
func boldedTwice(t *testing.T) (start, boldA, boldB []byte) {
	t.Helper()
	a := doc.NewDocWithOptions(doc.Options{ClientID: 3141592653})
	b := doc.NewDocWithOptions(doc.Options{ClientID: 271828182})
	ma := types.NewMap(a.Branch("m")) // before the transaction
	txn := a.WriteTxn()
	ta := ma.SetText(txn, "t")
	_ = ta.Insert(txn, 0, "xy")
	txn.Commit()
	start = encoding.EncodeStateAsUpdate(a)
	if err := encoding.ApplyUpdate(b, start); err != nil {
		t.Fatal(err)
	}
	tb, _ := types.NewMap(b.Branch("m")).Get("t").(*types.Text)
	if tb == nil {
		t.Fatal("no nested text")
	}
	off := a.OnUpdate(func(u []byte, _ any) { boldA = append([]byte(nil), u...) })
	txn = a.WriteTxn()
	_ = ta.Format(txn, 0, 2, types.Attrs{"bold": true})
	txn.Commit()
	off()
	off = b.OnUpdate(func(u []byte, _ any) { boldB = append([]byte(nil), u...) })
	txn = b.WriteTxn()
	_ = tb.Format(txn, 0, 2, types.Attrs{"bold": true})
	txn.Commit()
	off()
	return start, boldA, boldB
}

func docMsg(u []byte) []byte { return append([]byte{backplaneKindDoc}, u...) }

// residencyRig is a server with a Store, a genBackplane and an OnChange
// count, and the copy of "doc" holding start and boldA from the Backplane.
type residencyRig struct {
	s        *Server
	bp       *genBackplane
	store    *memstore.Store
	changes  atomic.Int32
	st       *docState
	boldB    []byte
	snapshot []byte
}

func newResidencyRig(t *testing.T, opts Options) *residencyRig {
	t.Helper()
	r := &residencyRig{bp: &genBackplane{}, store: memstore.New()}
	opts.Backplane, opts.Store = r.bp, r.store
	opts.OnChange = func(string, []byte) { r.changes.Add(1) }
	r.s = New(opts)
	t.Cleanup(func() { _ = r.s.Close(context.Background()) })
	d, err := r.s.OpenDocument(context.Background(), "doc")
	if err != nil {
		t.Fatal(err)
	}
	r.st = d.st
	start, boldA, boldB := boldedTwice(t)
	r.boldB = boldB
	h := r.bp.handler(t, "doc", 0)
	h(docMsg(start))
	h(docMsg(boldA))
	d.Close()
	return r
}

// letGoThenDeliver checks the copy was let go, delivers boldB through its
// subscription and checks nothing happened: the copy is unchanged, and no
// follow-up was stored, published or reported.
func (r *residencyRig) letGoThenDeliver(t *testing.T) {
	t.Helper()
	if !r.st.bpStopped.Load() {
		t.Fatal("the copy was let go but still takes Backplane deliveries")
	}
	before := encoding.EncodeStateAsUpdate(r.st.doc)
	rows, _ := r.store.GetUpdates(context.Background(), "doc")
	published, changes := r.bp.published.Load(), r.changes.Load()
	r.bp.handler(t, "doc", 0)(docMsg(r.boldB))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.s.waitOutboxes(ctx); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(encoding.EncodeStateAsUpdate(r.st.doc), before) {
		t.Error("a delivery after the copy was let go changed it")
	}
	after, _ := r.store.GetUpdates(context.Background(), "doc")
	if len(after) != len(rows) || r.bp.published.Load() != published || r.changes.Load() != changes {
		t.Errorf("a delivery to a let-go copy had effects: rows %d -> %d, publishes %d -> %d, OnChange %d -> %d",
			len(rows), len(after), published, r.bp.published.Load(), changes, r.changes.Load())
	}
}

// The delivery the tests send after letting go does apply, with its
// follow-up stored, published and reported, while the copy is resident:
// the checks above would see it.
func TestBackplaneResidency_ResidentCopyTakesIt(t *testing.T) {
	r := newResidencyRig(t, Options{DocIdleTimeout: time.Hour})
	if r.st.bpStopped.Load() {
		t.Fatal("a parked copy was stopped")
	}
	published, changes := r.bp.published.Load(), r.changes.Load()
	r.bp.handler(t, "doc", 0)(docMsg(r.boldB))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.s.waitOutboxes(ctx); err != nil {
		t.Fatal(err)
	}
	if r.bp.published.Load() == published || r.changes.Load() == changes {
		t.Fatalf("the format cleanup was not published or reported (publishes %d -> %d, OnChange %d -> %d)",
			published, r.bp.published.Load(), changes, r.changes.Load())
	}
}

func TestBackplaneResidency_LetGoCopyTakesNothing(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		opts  Options
		letGo func(t *testing.T, r *residencyRig)
	}{
		{"settled when the last Document closed", Options{}, func(*testing.T, *residencyRig) {}},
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
		{"Close", Options{DocIdleTimeout: time.Hour}, func(t *testing.T, r *residencyRig) {
			if err := r.s.Close(ctx); err != nil {
				t.Fatal(err)
			}
			// Close's own seal drops deliveries too; it is tested
			// alone in TestClose_SealsBackplaneDeliveries. Here the
			// copy's stop is checked, so the seal is lifted.
			r.s.bpCallbacks.mu.Lock()
			r.s.bpCallbacks.sealed = false
			r.s.bpCallbacks.mu.Unlock()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newResidencyRig(t, c.opts)
			c.letGo(t, r)
			r.s.docsMu.Lock()
			cur := r.s.docs["doc"]
			r.s.docsMu.Unlock()
			if cur == r.st {
				t.Fatal("the copy is still registered")
			}
			r.letGoThenDeliver(t)
		})
	}
}

// A read that loaded an empty document drops it when it ends; a delivery
// after that does not reach the dropped copy.
func TestBackplaneResidency_DroppedReadOnlyLoad(t *testing.T) {
	bp := &genBackplane{}
	s := New(Options{Backplane: bp})
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	st, err := s.pinRead(context.Background(), "empty")
	if err != nil {
		t.Fatal(err)
	}
	s.unpinRead(st)
	if !st.bpStopped.Load() {
		t.Fatal("the dropped copy still takes Backplane deliveries")
	}
	other := doc.NewDocWithOptions(doc.Options{ClientID: 5})
	txn := other.WriteTxn()
	types.NewArray(txn.GetOrCreateBranch("a")).Push(txn, "x")
	txn.Commit()
	bp.handler(t, "empty", 0)(docMsg(encoding.EncodeStateAsUpdate(other)))
	if !docHoldsNothing(st.doc) {
		t.Fatal("a delivery reached the dropped copy")
	}
}

// After a copy is let go and the name loaded again, the first
// subscription's handler does not touch the new copy, and the new one's
// applies to it.
func TestBackplaneResidency_Reload(t *testing.T) {
	r := newResidencyRig(t, Options{})
	d, err := r.s.OpenDocument(context.Background(), "doc")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.st == r.st {
		t.Fatal("the name was not loaded again")
	}
	r.letGoThenDeliver(t)
	// A self-contained update through the first subscription reaches
	// neither the let-go copy nor the one loaded in its place.
	stray := doc.NewDocWithOptions(doc.Options{ClientID: 8})
	txn0 := stray.WriteTxn()
	types.NewArray(txn0.GetOrCreateBranch("a")).Push(txn0, "stray")
	txn0.Commit()
	r.bp.handler(t, "doc", 0)(docMsg(encoding.EncodeStateAsUpdate(stray)))
	for name, st := range map[string]*docState{"let-go": r.st, "reloaded": d.st} {
		if got := types.NewArray(st.doc.Branch("a")).ToSlice(); len(got) != 0 {
			t.Fatalf("the first subscription's update reached the %s copy: %v", name, got)
		}
	}
	other := doc.NewDocWithOptions(doc.Options{ClientID: 6})
	txn := other.WriteTxn()
	types.NewArray(txn.GetOrCreateBranch("a")).Push(txn, "new")
	txn.Commit()
	r.bp.handler(t, "doc", 1)(docMsg(encoding.EncodeStateAsUpdate(other)))
	got := types.NewArray(d.st.doc.Branch("a")).ToSlice()
	if len(got) != 1 || got[0] != "new" {
		t.Fatalf("the reloaded copy holds %v, want the new subscription's [new]", got)
	}
}

// A copy leaves the registry under docsMu before its unsubscribe runs
// off-lock; it takes nothing from that moment, before the unsubscribe.
func TestBackplaneResidency_StoppedWhenRetired(t *testing.T) {
	r := newResidencyRig(t, Options{DocIdleTimeout: time.Hour, MaxIdleDocs: 5})
	d, err := r.s.OpenDocument(context.Background(), "other")
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	r.s.docsMu.Lock()
	victim := r.s.evictOldestIdleLocked(1) // the oldest parked: "doc"
	r.s.docsMu.Unlock()
	if victim != r.st {
		t.Fatalf("evicted %v, want the first parked copy", victim)
	}
	// finishEviction (the unsubscribe) has not run.
	r.letGoThenDeliver(t)
	r.s.finishEviction(context.Background(), victim)
}

// heldFlushStore holds Flush until release is closed.
type heldFlushStore struct {
	*memstore.Store
	flushing chan struct{}
	release  chan struct{}
	once     sync.Once
}

func (b *heldFlushStore) Flush(ctx context.Context, name string) error {
	b.once.Do(func() { close(b.flushing) })
	<-b.release
	return b.Store.Flush(ctx, name)
}

// CloseDocument keeps taking deliveries while a Document still holds the
// copy, and stops them before its final flush, while the copy is still
// registered as closing.
func TestBackplaneResidency_CloseDocument(t *testing.T) {
	ctx := context.Background()
	bp := &genBackplane{}
	store := &heldFlushStore{Store: memstore.New(), flushing: make(chan struct{}), release: make(chan struct{})}
	s := New(Options{Backplane: bp, Store: store, DocIdleTimeout: time.Hour})
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	d, err := s.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	// Runs before the server's Close above, also after a failed check:
	// the Document and the held Flush would keep it waiting.
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(store.release) }) }
	t.Cleanup(func() { release(); d.Close() })
	st := d.st
	h := bp.handler(t, "doc", 0)
	push := func(client uint64, v string) {
		other := doc.NewDocWithOptions(doc.Options{ClientID: client})
		txn := other.WriteTxn()
		types.NewArray(txn.GetOrCreateBranch("a")).Push(txn, v)
		txn.Commit()
		h(docMsg(encoding.EncodeStateAsUpdate(other)))
	}
	holds := func(v string) bool {
		for _, x := range types.NewArray(st.doc.Branch("a")).ToSlice() {
			if x == v {
				return true
			}
		}
		return false
	}
	closed := make(chan error, 1)
	go func() { closed <- s.CloseDocument(ctx, "doc", false) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.docsMu.Lock()
		closing := st.closing != nil
		s.docsMu.Unlock()
		if closing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("CloseDocument did not start closing")
		}
		time.Sleep(time.Millisecond)
	}
	push(7, "while pinned")
	if !holds("while pinned") {
		t.Fatal("a delivery while a Document holds the closing copy was dropped")
	}
	d.Close()
	select {
	case <-store.flushing:
	case <-time.After(5 * time.Second):
		t.Fatal("CloseDocument did not reach its final flush")
	}
	s.docsMu.Lock()
	registered := s.docs["doc"] == st
	s.docsMu.Unlock()
	if !registered {
		t.Fatal("the copy left the registry before its final flush")
	}
	push(8, "during the flush")
	if holds("during the flush") {
		t.Error("a delivery during the final flush reached the closing copy")
	}
	release()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}
