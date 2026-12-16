package doc

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deln0r/ygo/internal/block"
)

// attached makes a deferred handle attached to d, as a reference that
// integrated leaves it: enough for Load and its reports.
func attached(d *Doc, guid string) *Doc {
	sub := d.newRefHandle(block.Content{Kind: block.KindDoc, DocGuid: guid, DocOpts: map[string]any{}}, true)
	sub.subdocsMu.Lock()
	sub.owner, sub.item = d, &block.Item{}
	sub.subdocsMu.Unlock()
	return sub
}

// loadedLog records each OnSubdocs event's Loaded.
func loadedLog(d *Doc) *[]string {
	var mu sync.Mutex
	log := &[]string{}
	d.OnSubdocs(func(e SubdocsEvent) {
		if len(e.Loaded) > 0 {
			mu.Lock()
			*log = append(*log, "loaded "+strings.Join(e.Loaded, ","))
			mu.Unlock()
		}
	})
	return log
}

func lateLen(d *Doc) int {
	d.followMu.Lock()
	defer d.followMu.Unlock()
	return len(d.lateLoads)
}

func catchValue(f func()) (v any) {
	defer func() { v = recover() }()
	f()
	return nil
}

// A Load from another goroutine that found the lock held with no
// transaction open waits in the late queue; a Load from a callback of a
// commit that then runs reports it there, at the call, as yjs's load()
// from that callback does, and the late entry is gone (one report).
func TestLoad_QueuedReportMovesIntoADelivery(t *testing.T) {
	d := NewDoc()
	a := attached(d, "A")
	log := loadedLog(d)
	d.mu.Lock()
	queued := make(chan struct{})
	go func() {
		a.Load()
		close(queued)
	}()
	<-queued
	if lateLen(d) != 1 || a.ShouldLoad() {
		t.Fatalf("queued %d, marked %v; want queued, not marked", lateLen(d), a.ShouldLoad())
	}
	txn := d.openLocked(nil)
	off := d.OnAfterTransaction(func(tx *TransactionMut) {
		if tx == txn {
			a.Load()
			*log = append(*log, fmt.Sprintf("callback Load, ShouldLoad %v", a.ShouldLoad()))
		}
	})
	txn.Commit()
	off()
	*log = append(*log, "committed")
	want := []string{"callback Load, ShouldLoad true", "loaded A", "committed"}
	if !slices.Equal(*log, want) {
		t.Errorf("log %q, want %q", *log, want)
	}
	if lateLen(d) != 0 {
		t.Errorf("%d entries left in the late queue", lateLen(d))
	}
}

// A report whose handler panicked leaves no reporter behind: a Load from
// a callback of a later commit on the same goroutine, while another
// goroutine's Load waits in the late queue, takes that entry (one more
// report), and is not taken for a callback of its own report (which
// would report it twice).
func TestLoad_ReporterClearedAfterAFailedReport(t *testing.T) {
	d := NewDoc()
	a := attached(d, "A")
	n := 0
	fail := true
	d.OnSubdocs(func(e SubdocsEvent) {
		n += len(e.Loaded)
		if fail {
			fail = false
			panic("handler")
		}
	})
	if v := catchValue(a.Load); v != "handler" {
		t.Fatalf("Load raised %v, want the handler's panic", v)
	}
	if n != 1 || a.ShouldLoad() {
		t.Fatalf("%d reports, marked %v; want 1, not marked", n, a.ShouldLoad())
	}
	d.mu.Lock()
	queued := make(chan struct{})
	go func() {
		a.Load()
		close(queued)
	}()
	<-queued
	txn := d.openLocked(nil)
	off := d.OnAfterTransaction(func(tx *TransactionMut) {
		if tx == txn {
			a.Load()
		}
	})
	txn.Commit()
	off()
	if n != 2 || !a.ShouldLoad() || lateLen(d) != 0 {
		t.Errorf("%d reports, marked %v, %d queued; want 2, marked, none", n, a.ShouldLoad(), lateLen(d))
	}
}

// The drain reads the queue's length before it takes the lock; a commit
// in between can take the entry (a Load from its callback). The drain
// then finds the queue empty, lets the lock go and returns: no panic,
// and the document is free.
func TestDrainLateLoads_EntryTakenBeforeTheLock(t *testing.T) {
	d := NewDoc()
	a := attached(d, "A")
	log := loadedLog(d)
	reached, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	testDrainHook = func() { once.Do(func() { close(reached); <-resume }) }
	defer func() { testDrainHook = nil }()
	drained := make(chan any, 1)
	go func() {
		drained <- catchValue(a.Load) // queues (the lock is free) and drains
	}()
	<-reached
	txn := d.WriteTxn()
	off := d.OnAfterTransaction(func(tx *TransactionMut) {
		if tx == txn {
			a.Load()
		}
	})
	txn.Commit()
	off()
	close(resume)
	select {
	case v := <-drained:
		if v != nil {
			t.Fatalf("the drain panicked: %v", v)
		}
	case <-time.After(10 * time.Second):
		// A pop from the empty queue panics with followMu held, and the
		// drain's cleanup then waits for it forever.
		t.Fatal("the drain never returned")
	}
	free := make(chan struct{})
	go func() {
		d.WriteTxn().Commit()
		close(free)
	}()
	select {
	case <-free:
	case <-time.After(10 * time.Second):
		t.Fatal("the document stayed locked")
	}
	if !slices.Equal(*log, []string{"loaded A"}) || lateLen(d) != 0 {
		t.Errorf("log %q, %d queued; want one report, none queued", *log, lateLen(d))
	}
}

// A panic from ygo itself (queued work) in the transaction of a Load
// reported during a commit, with another Load queued behind it: both wait
// for the lock and are reported once each, in order, and the queues are
// empty after. The same when the goroutine exits there (runtime.Goexit).
func TestLoad_FollowUpReportsSurviveAnInternalPanic(t *testing.T) {
	for _, exit := range []bool{false, true} {
		t.Run(fmt.Sprintf("goexit=%v", exit), func(t *testing.T) {
			d := NewDoc()
			a, c := attached(d, "A"), attached(d, "C")
			log := loadedLog(d)
			var first *TransactionMut
			armed := false
			d.OnAfterTransaction(func(tx *TransactionMut) {
				if tx == first {
					a.Load()
					c.Load()
					armed = true
					return
				}
				if armed && slices.Contains(tx.SubdocsLoaded(), "A") {
					armed = false
					QueueUnderLock(d, func(*TransactionMut) {
						if exit {
							runtime.Goexit()
						}
						panic("internal")
					})
				}
			})
			done := make(chan any, 1)
			go func() {
				defer func() { done <- recover() }()
				first = d.WriteTxn()
				first.Commit()
			}()
			v := <-done
			if exit && v != nil || !exit && v != "internal" {
				t.Fatalf("the commit ended with %v", v)
			}
			if want := []string{"loaded A", "loaded C"}; !slices.Equal(*log, want) {
				t.Errorf("log %q, want %q", *log, want)
			}
			d.followMu.Lock()
			late, follow := len(d.lateLoads), len(d.followUps)
			d.followMu.Unlock()
			if late != 0 || follow != 0 {
				t.Errorf("%d late, %d follow-ups left", late, follow)
			}
			if !a.ShouldLoad() || !c.ShouldLoad() {
				t.Error("not marked")
			}
			d.WriteTxn().Commit() // free
		})
	}
}
