package ygo_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/doc"
)

// What these tests expect is what yjs 13.6.33 does (probe in the v1.70.0
// plan's repro folder, k15_probe.mjs); the yjs-generated scenarios are in
// subdoc_event_fixture_test.go.

func subdocLog(d *ygo.Doc) *[]ygo.SubdocsEvent {
	var ev []ygo.SubdocsEvent
	d.OnSubdocs(func(e ygo.SubdocsEvent) { ev = append(ev, e) })
	return &ev
}

func joined(s []string) string { return strings.Join(s, ",") }

// A locally added subdocument is added and loaded (a new yjs Doc has
// shouldLoad true), and takes the parent's client ID.
func TestSubdocLifecycle_AddedEvent(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	ev := subdocLog(d)
	txn := d.WriteTxn()
	sub := m.SetDoc(txn, "child")
	txn.Commit()
	if len(*ev) != 1 || joined((*ev)[0].Added) != sub.GUID() || joined((*ev)[0].Loaded) != sub.GUID() {
		t.Fatalf("events %+v, want one with %s added and loaded", *ev, sub.GUID())
	}
	if (*ev)[0].AddedDocs[0] != sub {
		t.Error("AddedDocs does not hold the handle")
	}
	if sub.ClientID() != d.ClientID() {
		t.Errorf("subdocument client ID %d, want the parent's %d", sub.ClientID(), d.ClientID())
	}
	if got, ok := m.GetDoc(d, "child"); !ok || got != sub {
		t.Error("GetDoc does not give the handle")
	}
	if got := m.Get("child"); got != sub {
		t.Errorf("Get gives %v, want the handle", got)
	}
}

// autoLoad goes over the wire: the receiver's handle is marked to load and
// reported loaded; without it, the receiver's handle is only added.
func TestSubdocLifecycle_AutoLoad(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	txn := d.WriteTxn()
	auto := m.SetDocWithOptions(txn, "auto", true)
	plain := m.SetDoc(txn, "plain")
	txn.Commit()

	d2 := ygo.NewDoc()
	ev := subdocLog(d2)
	if err := ygo.ApplyUpdate(d2, ygo.EncodeStateAsUpdate(d)); err != nil {
		t.Fatal(err)
	}
	if len(*ev) != 1 {
		t.Fatalf("got %d events, want 1", len(*ev))
	}
	if got := joined((*ev)[0].Loaded); got != auto.GUID() {
		t.Errorf("receiver Loaded %q, want %q", got, auto.GUID())
	}
	if added := (*ev)[0].Added; len(added) != 2 {
		t.Errorf("receiver Added %v, want both", added)
	}
	m2 := ygo.NewMap(d2, "m")
	h, _ := m2.GetDoc(d2, "plain")
	if h == nil || h.ShouldLoad() || h.GUID() != plain.GUID() || h.ClientID() != d2.ClientID() {
		t.Errorf("receiver's plain handle %v: want not loaded, the receiver's client ID", h)
	}
	if a, _ := m2.GetDoc(d2, "auto"); a == nil || !a.ShouldLoad() || !a.AutoLoad() {
		t.Error("receiver's autoLoad handle not marked to load")
	}
}

// Load on a deferred subdocument reports it in a transaction of the parent;
// a second Load reports nothing. The OnSubdocs handler of that transaction
// still sees ShouldLoad false, as yjs sets it after its transaction.
func TestSubdocLifecycle_ManualLoad(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	sub := ygo.NewDocWithOptions(ygo.Options{DeferLoad: true})
	txn := d.WriteTxn()
	if err := m.SetSubdoc(txn, "child", sub); err != nil {
		t.Fatal(err)
	}
	txn.Commit()
	var seen []bool
	ev := subdocLog(d)
	d.OnSubdocs(func(ygo.SubdocsEvent) { seen = append(seen, sub.ShouldLoad()) })
	sub.Load()
	sub.Load()
	if len(*ev) != 1 || joined((*ev)[0].Loaded) != sub.GUID() || len((*ev)[0].Added) != 0 {
		t.Fatalf("events %+v, want one with %s loaded", *ev, sub.GUID())
	}
	if len(seen) != 1 || seen[0] {
		t.Errorf("ShouldLoad in the handler %v, want false", seen)
	}
	if !sub.ShouldLoad() {
		t.Error("ShouldLoad false after Load")
	}
}

// Load from places that hold the parent's lock never deadlocks, and the
// report lands where yjs puts it.
func TestSubdocLifecycle_LoadUnderTheLock(t *testing.T) {
	newDeferred := func(d *ygo.Doc, m *ygo.Map, key string) *ygo.Doc {
		sub := ygo.NewDocWithOptions(ygo.Options{DeferLoad: true})
		txn := d.WriteTxn()
		if err := m.SetSubdoc(txn, key, sub); err != nil {
			t.Fatal(err)
		}
		txn.Commit()
		return sub
	}
	t.Run("transaction body joins it", func(t *testing.T) {
		d := ygo.NewDoc()
		m := ygo.NewMap(d, "m")
		sub := newDeferred(d, m, "a")
		ev := subdocLog(d)
		txn := d.WriteTxn()
		m.Set(txn, "x", 1)
		sub.Load()
		if !sub.ShouldLoad() {
			t.Error("ShouldLoad false inside the body after Load")
		}
		txn.Commit()
		if len(*ev) != 1 || joined((*ev)[0].Loaded) != sub.GUID() {
			t.Fatalf("events %+v, want the body's own with %s loaded", *ev, sub.GUID())
		}
	})
	t.Run("an OnSubdocs handler gets a separate event after", func(t *testing.T) {
		d := ygo.NewDoc()
		m := ygo.NewMap(d, "m")
		sub := newDeferred(d, m, "a")
		var order []string
		d.OnSubdocs(func(e ygo.SubdocsEvent) {
			order = append(order, "added="+joined(e.Added)+" loaded="+joined(e.Loaded))
			if len(e.Added) > 0 {
				sub.Load()
			}
		})
		txn := d.WriteTxn()
		other := m.SetDoc(txn, "b")
		txn.Commit()
		want := "added=" + other.GUID() + " loaded=" + other.GUID() + "|added= loaded=" + sub.GUID()
		if got := strings.Join(order, "|"); got != want {
			t.Fatalf("order %q, want %q", got, want)
		}
	})
	t.Run("an observer gets a separate event after", func(t *testing.T) {
		d := ygo.NewDoc()
		m := ygo.NewMap(d, "m")
		sub := newDeferred(d, m, "a")
		ev := subdocLog(d)
		m.Observe(func(*ygo.MapEvent) { sub.Load() })
		txn := d.WriteTxn()
		m.Set(txn, "x", 1)
		txn.Commit()
		if len(*ev) != 1 || joined((*ev)[0].Loaded) != sub.GUID() {
			t.Fatalf("events %+v, want one with %s loaded", *ev, sub.GUID())
		}
	})
	t.Run("a read transaction reports it at Close", func(t *testing.T) {
		d := ygo.NewDoc()
		m := ygo.NewMap(d, "m")
		sub := newDeferred(d, m, "a")
		ev := subdocLog(d)
		r := d.ReadTxn()
		sub.Load()
		if len(*ev) != 0 {
			t.Fatal("reported while the reader holds the lock")
		}
		r.Close()
		if len(*ev) != 1 || joined((*ev)[0].Loaded) != sub.GUID() || !sub.ShouldLoad() {
			t.Fatalf("events %+v after Close", *ev)
		}
	})
	t.Run("concurrent Loads report once", func(t *testing.T) {
		for i := 0; i < 50; i++ {
			d := ygo.NewDoc()
			m := ygo.NewMap(d, "m")
			sub := newDeferred(d, m, "a")
			var mu sync.Mutex
			n := 0
			d.OnSubdocs(func(e ygo.SubdocsEvent) {
				mu.Lock()
				n += len(e.Loaded)
				mu.Unlock()
			})
			var wg sync.WaitGroup
			for g := 0; g < 4; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					sub.Load()
				}()
			}
			wg.Wait()
			// A Load that found the lock taken is reported by the holder
			// at its release, which happened before Wait returned.
			mu.Lock()
			got := n
			mu.Unlock()
			if got != 1 {
				t.Fatalf("round %d: %d reports, want 1", i, got)
			}
		}
	})
}

// A panicking OnSubdocs handler in the transaction Load runs comes out of
// Load, and the subdocument stays unmarked, so a later Load reports again.
func TestSubdocLifecycle_LoadPanicLeavesItUnmarked(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	sub := ygo.NewDocWithOptions(ygo.Options{DeferLoad: true})
	txn := d.WriteTxn()
	_ = m.SetSubdoc(txn, "a", sub)
	txn.Commit()
	fail := true
	reports := 0
	d.OnSubdocs(func(e ygo.SubdocsEvent) {
		reports += len(e.Loaded)
		if fail {
			panic("boom")
		}
	})
	func() {
		defer func() {
			if recover() != "boom" {
				t.Error("Load did not raise the handler's panic")
			}
		}()
		sub.Load()
	}()
	if sub.ShouldLoad() {
		t.Error("ShouldLoad true after a failed report")
	}
	fail = false
	sub.Load()
	if reports != 2 || !sub.ShouldLoad() {
		t.Errorf("%d reports, ShouldLoad %v; want 2, true", reports, sub.ShouldLoad())
	}
}

// Added and deleted in one transaction: neither added nor removed, but a
// subdocument marked to load is reported loaded, as yjs keeps subdocsLoaded.
func TestSubdocLifecycle_SameTxnAddRemove(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	ev := subdocLog(d)
	txn := d.WriteTxn()
	sub := m.SetDoc(txn, "child")
	m.Delete(txn, "child")
	deferred := ygo.NewDocWithOptions(ygo.Options{DeferLoad: true})
	_ = m.SetSubdoc(txn, "other", deferred)
	m.Delete(txn, "other")
	txn.Commit()
	if len(*ev) != 1 || len((*ev)[0].Added) != 0 || len((*ev)[0].Removed) != 0 || joined((*ev)[0].Loaded) != sub.GUID() {
		t.Fatalf("events %+v, want one with only %s loaded", *ev, sub.GUID())
	}
	if got := d.Subdocs(); len(got) != 0 {
		t.Errorf("Subdocs = %v, want empty", got)
	}
}

// Overwriting a key removes the old reference and adds the new one; the
// removed handle's destroy reports it removed again in its own event.
func TestSubdocLifecycle_SameKeyOverwrite(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	txn := d.WriteTxn()
	first := m.SetDoc(txn, "child")
	txn.Commit()
	ev := subdocLog(d)
	txn = d.WriteTxn()
	second := m.SetDoc(txn, "child")
	txn.Commit()
	if len(*ev) != 2 {
		t.Fatalf("got %d events, want 2", len(*ev))
	}
	e0, e1 := (*ev)[0], (*ev)[1]
	if joined(e0.Added) != second.GUID() || joined(e0.Removed) != first.GUID() || joined(e0.Loaded) != second.GUID() {
		t.Errorf("first event %+v", e0)
	}
	if len(e1.Added) != 0 || joined(e1.Removed) != first.GUID() || len(e1.Loaded) != 0 {
		t.Errorf("echo %+v, want only %s removed", e1, first.GUID())
	}
	if subs := d.Subdocs(); joined(subs) != second.GUID() {
		t.Errorf("Subdocs = %v, want [%s]", subs, second.GUID())
	}
	if !first.IsDestroyed() || second.IsDestroyed() {
		t.Error("only the removed handle is destroyed")
	}
}

// A removed reference is reported twice; its handle is destroyed and
// cannot be inserted again; a second handle with the GUID can.
func TestSubdocLifecycle_RemovedEvent(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	txn := d.WriteTxn()
	sub := m.SetDoc(txn, "child")
	txn.Commit()
	ev := subdocLog(d)
	txn = d.WriteTxn()
	m.Delete(txn, "child")
	txn.Commit()
	if len(*ev) != 2 || joined((*ev)[0].Removed) != sub.GUID() || joined((*ev)[1].Removed) != sub.GUID() || (*ev)[1].RemovedDocs[0] != sub {
		t.Fatalf("events %+v, want %s removed twice", *ev, sub.GUID())
	}
	txn = d.WriteTxn()
	err := m.SetSubdoc(txn, "again", sub)
	again := ygo.NewDocWithOptions(ygo.Options{GUID: sub.GUID()})
	err2 := m.SetSubdoc(txn, "again", again)
	txn.Commit()
	if !errors.Is(err, ygo.ErrSubdocInUse) || err2 != nil {
		t.Errorf("reinsert errors %v, %v; want ErrSubdocInUse, nil", err, err2)
	}
}

// Two references with one GUID are two subdocuments; removing one leaves
// the GUID listed.
func TestSubdocLifecycle_TwoReferencesOneGUID(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	a := ygo.NewDocWithOptions(ygo.Options{GUID: "same"})
	b := ygo.NewDocWithOptions(ygo.Options{GUID: "same"})
	txn := d.WriteTxn()
	_ = m.SetSubdoc(txn, "x", a)
	_ = m.SetSubdoc(txn, "y", b)
	txn.Commit()
	if n := len(d.GetSubdocs()); n != 2 {
		t.Fatalf("%d subdocuments, want 2", n)
	}
	txn = d.WriteTxn()
	m.Delete(txn, "x")
	txn.Commit()
	if got := joined(d.Subdocs()); got != "same" {
		t.Errorf("Subdocs = %q, want same", got)
	}
	if got := d.GetSubdocs(); len(got) != 1 || got[0] != b {
		t.Errorf("GetSubdocs = %v, want [b]", got)
	}
	// Inserting a handle that is already a reference is refused.
	txn = d.WriteTxn()
	err := m.SetSubdoc(txn, "z", b)
	txn.Commit()
	if !errors.Is(err, ygo.ErrSubdocInUse) {
		t.Errorf("err %v, want ErrSubdocInUse", err)
	}
}

// A Load's transaction changes nothing: no update, at once or drained when
// a reader releases the lock.
func TestSubdocLifecycle_LoadTransactionHasNoUpdate(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	a := ygo.NewDocWithOptions(ygo.Options{DeferLoad: true})
	b := ygo.NewDocWithOptions(ygo.Options{DeferLoad: true})
	txn := d.WriteTxn()
	_ = m.SetSubdoc(txn, "a", a)
	_ = m.SetSubdoc(txn, "b", b)
	txn.Commit()
	updates, after := 0, 0
	d.OnUpdate(func([]byte, any) { updates++ })
	d.OnAfterTransaction(func(*ygo.TransactionMut) { after++ })
	a.Load()
	r := d.ReadTxn()
	b.Load()
	r.Close()
	if updates != 0 || after != 2 || !a.ShouldLoad() || !b.ShouldLoad() {
		t.Errorf("updates %d, after-transaction calls %d; want 0, 2", updates, after)
	}
}

// A Load made while WithRoot holds the lock still runs when fn panics.
func TestSubdocLifecycle_LoadSurvivesAPanicInWithRoot(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	sub := ygo.NewDocWithOptions(ygo.Options{DeferLoad: true})
	txn := d.WriteTxn()
	_ = m.SetSubdoc(txn, "a", sub)
	txn.Commit()
	ev := subdocLog(d)
	func() {
		defer func() {
			if recover() != "fn" {
				t.Error("WithRoot did not pass fn's panic on")
			}
		}()
		d.WithRoot("m", func(*ygo.Branch) {
			sub.Load()
			panic("fn")
		})
	}()
	if len(*ev) != 1 || joined((*ev)[0].Loaded) != sub.GUID() || !sub.ShouldLoad() {
		t.Fatalf("events %+v, ShouldLoad %v; want the Load reported", *ev, sub.ShouldLoad())
	}
}

// A destroyed handle loses its document listeners, as yjs destroy() drops
// them: a provider forwarding its updates stops.
func TestSubdocLifecycle_DestroyDropsListeners(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	txn := d.WriteTxn()
	sub := m.SetDoc(txn, "a")
	txn.Commit()
	updates, after, subs := 0, 0, 0
	sub.OnUpdate(func([]byte, any) { updates++ })
	sub.OnAfterTransaction(func(*ygo.TransactionMut) { after++ })
	sub.OnSubdocs(func(ygo.SubdocsEvent) { subs++ })
	text := ygo.NewText(sub, "t")
	observed := 0
	text.Observe(func(*ygo.TextEvent) { observed++ })
	txn = d.WriteTxn()
	m.Delete(txn, "a")
	txn.Commit()
	st := sub.WriteTxn()
	_ = text.Insert(st, 0, "x")
	st.Commit()
	if updates != 0 || after != 0 || subs != 0 {
		t.Errorf("listeners after destroy: update %d, after-transaction %d, subdocs %d; want none", updates, after, subs)
	}
	if observed != 1 {
		t.Errorf("type observer calls %d, want 1 (yjs keeps type observers)", observed)
	}
}

// Removing a subdocument does not keep its handle reachable from the
// parent: the registry clears the slot.
func TestSubdocLifecycle_RemovedHandleIsCollected(t *testing.T) {
	for _, n := range []int{1, 3} {
		d := ygo.NewDoc()
		m := ygo.NewMap(d, "m")
		collected := make(chan struct{})
		func() {
			txn := d.WriteTxn()
			for i := 0; i < n; i++ {
				sub := m.SetDoc(txn, "k"+string(rune('a'+i)))
				if i == n-1 {
					runtime.SetFinalizer(sub, func(*ygo.Doc) { close(collected) })
				}
			}
			txn.Commit()
			txn = d.WriteTxn()
			m.Delete(txn, "k"+string(rune('a'+n-1)))
			txn.Commit()
		}()
		done := false
		for i := 0; i < 50 && !done; i++ {
			runtime.GC()
			select {
			case <-collected:
				done = true
			case <-time.After(20 * time.Millisecond):
			}
		}
		if !done {
			t.Errorf("%d subdocuments: the removed (last) handle is still reachable", n)
		}
		runtime.KeepAlive(d)
	}
}

// An undefined meta is yjs's default (null): not written, so a receiver
// writes the same bytes.
func TestSubdocOptions_UndefinedMetaNotWritten(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	sub := ygo.NewDocWithOptions(ygo.Options{GUID: "u", Meta: ygo.Undefined{}})
	txn := d.WriteTxn()
	_ = m.SetSubdoc(txn, "k", sub)
	txn.Commit()
	if sub.Meta() != nil {
		t.Errorf("Meta %v, want nil", sub.Meta())
	}
	u := ygo.EncodeStateAsUpdate(d)
	r := ygo.NewDoc()
	if err := ygo.ApplyUpdate(r, u); err != nil {
		t.Fatal(err)
	}
	if got := ygo.EncodeStateAsUpdate(r); !bytes.Equal(got, u) {
		t.Errorf("receiver writes %x, writer %x", got, u)
	}
}

// Undoing the deletion of a type that held a subdocument brings the
// reference back with a new handle, as yjs copies the type's content.
func TestSubdocLifecycle_UndoRestoresAReferenceInsideAType(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	um := ygo.NewUndoManagerWithOptions(d, ygo.UndoManagerOptions{CaptureTimeout: -1}, m)
	txn := d.WriteTxn()
	inner := m.SetMap(txn, "inner")
	sub := inner.SetDoc(txn, "child")
	txn.Commit()
	txn = d.WriteTxn()
	m.Delete(txn, "inner")
	txn.Commit()
	ev := subdocLog(d)
	if !um.Undo() {
		t.Fatal("nothing to undo")
	}
	restored, ok := m.Get("inner").(*ygo.Map)
	if !ok {
		t.Fatalf("inner not restored: %v", m.Get("inner"))
	}
	got, ok := restored.GetDoc(d, "child")
	if !ok || got == sub || got.GUID() != sub.GUID() {
		t.Fatalf("restored reference %v; want a new handle with GUID %s", got, sub.GUID())
	}
	if len(*ev) != 1 || joined((*ev)[0].Added) != sub.GUID() || len((*ev)[0].Loaded) != 0 {
		t.Errorf("events %+v, want it added, not loaded (no autoLoad)", *ev)
	}
}

// A reference inserted past the end goes last, and the array's next insert
// lands where it should.
func TestSubdocLifecycle_InsertPastTheEnd(t *testing.T) {
	d := ygo.NewDoc()
	a := ygo.NewArray(d, "a")
	sub := ygo.NewDocWithOptions(ygo.Options{GUID: "s"})
	txn := d.WriteTxn()
	a.Push(txn, "a", "b")
	if err := a.InsertSubdoc(txn, 3, sub); err != nil {
		t.Fatal(err)
	}
	a.Insert(txn, 2, "x")
	txn.Commit()
	got := a.ToSlice()
	if len(got) != 4 || got[0] != "a" || got[1] != "b" || got[2] != "x" || got[3] != sub {
		t.Errorf("array %v, want [a b x sub]", got)
	}
}

// A second Load while the first waits for the lock does not mark the
// subdocument: when the report fails, a later Load reports it again.
func TestSubdocLifecycle_DuplicateQueuedLoadThenPanic(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	sub := ygo.NewDocWithOptions(ygo.Options{DeferLoad: true})
	txn := d.WriteTxn()
	_ = m.SetSubdoc(txn, "a", sub)
	txn.Commit()
	fail := true
	reports := 0
	d.OnSubdocs(func(e ygo.SubdocsEvent) {
		reports += len(e.Loaded)
		if fail {
			fail = false
			panic("boom")
		}
	})
	r := d.ReadTxn()
	sub.Load()
	sub.Load()
	if sub.ShouldLoad() {
		t.Error("marked while the report waits")
	}
	if v := catchPanicValue(r.Close); v != "boom" {
		t.Fatalf("Close raised %v, want the handler's panic", v)
	}
	if sub.ShouldLoad() {
		t.Error("marked after a failed report")
	}
	sub.Load()
	if reports != 2 || !sub.ShouldLoad() {
		t.Errorf("%d reports, ShouldLoad %v; want 2, true", reports, sub.ShouldLoad())
	}
}

func catchPanicValue(f func()) (v any) {
	defer func() { v = recover() }()
	f()
	return nil
}

// A listener registered on a removed handle between its two Removed
// reports is dropped by the second destroy, as in yjs.
func TestSubdocLifecycle_EchoDropsListenersAddedInBetween(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	txn := d.WriteTxn()
	sub := m.SetDoc(txn, "a")
	txn.Commit()
	calls := 0
	seen := 0
	d.OnSubdocs(func(e ygo.SubdocsEvent) {
		if len(e.RemovedDocs) == 0 {
			return
		}
		seen++
		if seen == 2 { // the echo, which fires before the second destroy
			e.RemovedDocs[0].OnUpdate(func([]byte, any) { calls++ })
		}
	})
	txn = d.WriteTxn()
	m.Delete(txn, "a")
	txn.Commit()
	text := ygo.NewText(sub, "t")
	st := sub.WriteTxn()
	_ = text.Insert(st, 0, "x")
	st.Commit()
	if seen != 2 || calls != 0 {
		t.Errorf("Removed reports %d, listener calls %d; want 2, 0", seen, calls)
	}
}

// Work queued under the lock that panics while a queued Load's transaction
// commits: that Load stays unmarked and can report again, and the Loads
// queued after it still run.
func TestSubdocLifecycle_QueuedLoadsSurviveAnInternalPanic(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	a := ygo.NewDocWithOptions(ygo.Options{GUID: "A", DeferLoad: true})
	b := ygo.NewDocWithOptions(ygo.Options{GUID: "B", DeferLoad: true})
	txn := d.WriteTxn()
	_ = m.SetSubdoc(txn, "a", a)
	_ = m.SetSubdoc(txn, "b", b)
	txn.Commit()
	var loaded []string
	d.OnSubdocs(func(e ygo.SubdocsEvent) { loaded = append(loaded, e.Loaded...) })
	var stop func()
	stop = d.OnAfterTransaction(func(*ygo.TransactionMut) {
		stop()
		doc.QueueUnderLock(d, func(*doc.TransactionMut) { panic("internal") })
	})
	r := d.ReadTxn()
	a.Load()
	b.Load()
	if v := catchPanicValue(r.Close); v != "internal" {
		t.Fatalf("Close raised %v, want the queued work's panic", v)
	}
	if a.ShouldLoad() || !b.ShouldLoad() || joined(loaded) != "B" {
		t.Fatalf("after the panic: A marked %v, B marked %v, loaded %v; want false, true, [B]", a.ShouldLoad(), b.ShouldLoad(), loaded)
	}
	a.Load()
	if !a.ShouldLoad() || joined(loaded) != "B,A" {
		t.Errorf("retry: A marked %v, loaded %v", a.ShouldLoad(), loaded)
	}
}

// The same for a Load made during a commit (from an OnSubdocs handler):
// a panic from queued work in its transaction leaves it to the queue that
// runs once the lock is released.
func TestSubdocLifecycle_EndLoadSurvivesAnInternalPanic(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	a := ygo.NewDocWithOptions(ygo.Options{GUID: "A", DeferLoad: true})
	txn := d.WriteTxn()
	_ = m.SetSubdoc(txn, "a", a)
	txn.Commit()
	var loaded []string
	armed := false
	d.OnSubdocs(func(e ygo.SubdocsEvent) {
		loaded = append(loaded, e.Loaded...)
		if len(e.Added) > 0 {
			a.Load()
			armed = true
		}
	})
	d.OnAfterTransaction(func(tx *ygo.TransactionMut) {
		if armed && len(tx.SubdocsLoaded()) > 0 {
			armed = false
			doc.QueueUnderLock(d, func(*doc.TransactionMut) { panic("internal") })
		}
	})
	v := catchPanicValue(func() {
		txn := d.WriteTxn()
		m.SetDoc(txn, "b")
		txn.Commit()
	})
	if v != "internal" {
		t.Fatalf("commit raised %v, want the queued work's panic", v)
	}
	n := 0
	for _, g := range loaded {
		if g == "A" {
			n++
		}
	}
	if n < 1 {
		t.Errorf("A never reported loaded: %v", loaded)
	}
}

// A reference with an empty GUID comes back from a Go undo with it.
func TestSubdocLifecycle_EmptyGUIDThroughUndo(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "subdoc-event-fixtures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f subdocEventFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	for _, sc := range f.Scenarios {
		if sc.Name != "empty-guid" {
			continue
		}
		d := ygo.NewDoc()
		m := ygo.NewMap(d, "m")
		u, _ := hex.DecodeString(sc.Updates[0].V1)
		if err := ygo.ApplyUpdate(d, u); err != nil {
			t.Fatal(err)
		}
		um := ygo.NewUndoManagerWithOptions(d, ygo.UndoManagerOptions{CaptureTimeout: -1}, m)
		txn := d.WriteTxn()
		m.Delete(txn, "e")
		txn.Commit()
		if !um.Undo() {
			t.Fatal("nothing to undo")
		}
		got, ok := m.GetDoc(d, "e")
		if !ok || got.GUID() != "" || joined(d.Subdocs()) != "" || len(d.Subdocs()) != 1 {
			t.Fatalf("restored %v (GUID %q), Subdocs %q", got, got.GUID(), d.Subdocs())
		}
		return
	}
	t.Fatal("scenario empty-guid not found")
}

// ListenerDrops counts the destroys that dropped a handle's listeners: two
// for a removed reference (the removal and its echo).
func TestSubdocLifecycle_ListenerDrops(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	txn := d.WriteTxn()
	sub := m.SetDoc(txn, "k")
	txn.Commit()
	if n := sub.ListenerDrops(); n != 0 {
		t.Fatalf("drops %d before removal", n)
	}
	txn = d.WriteTxn()
	m.Delete(txn, "k")
	txn.Commit()
	if n := sub.ListenerDrops(); n != 2 {
		t.Errorf("drops %d after removal, want 2", n)
	}
}
