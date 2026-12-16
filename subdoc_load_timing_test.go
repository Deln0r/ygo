package ygo_test

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Deln0r/ygo"
)

// deferredSubs adds a deferred subdocument under each key, in one
// transaction, and returns their handles.
func deferredSubs(t *testing.T, d *ygo.Doc, m *ygo.Map, keys ...string) []*ygo.Doc {
	t.Helper()
	txn := d.WriteTxn()
	var subs []*ygo.Doc
	for _, k := range keys {
		sub := ygo.NewDocWithOptions(ygo.Options{GUID: strings.ToUpper(k), DeferLoad: true})
		if err := m.SetSubdoc(txn, k, sub); err != nil {
			t.Fatal(err)
		}
		subs = append(subs, sub)
	}
	txn.Commit()
	return subs
}

// Loads from a callback of a commit are reported in the order yjs's
// load() opens its transactions: each at its call, after what was queued
// before it (an event's delta read, a Load) and before what is queued
// after (a Load from a callback of an earlier Load's own transaction goes
// last). A load transaction has no update, V1 or V2.
func TestSubdocLoad_OrderAmongFollowUps(t *testing.T) {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "m")
	subs := deferredSubs(t, d, m, "a", "c", "e")
	a, c, e := subs[0], subs[1], subs[2]
	text := ygo.NewText(d, "t")
	var log []string
	updates := 0
	d.OnUpdate(func([]byte, any) { updates++ })
	d.OnUpdateV2(func([]byte, any) { updates++ })
	n := 0
	var states []map[uint64]uint64 // each transaction's before and after state
	d.OnAfterTransaction(func(tx *ygo.TransactionMut) {
		n++
		states = append(states, tx.BeforeState(), tx.AfterState())
		log = append(log, fmt.Sprintf("txn %d loaded=%s", n, joined(tx.SubdocsLoaded())))
		if slices.Contains(tx.SubdocsLoaded(), "A") {
			e.Load()
		}
	})
	text.Observe(func(ev *ygo.TextEvent) {
		a.Load()
		ev.ReadDelta() // a transaction of its own, after A's
		c.Load()
	})
	txn := d.WriteTxn()
	if err := text.Insert(txn, 0, "x"); err != nil {
		t.Fatal(err)
	}
	txn.Commit()
	want := []string{"txn 1 loaded=", "txn 2 loaded=A", "txn 3 loaded=", "txn 4 loaded=C", "txn 5 loaded=E"}
	if !slices.Equal(log, want) {
		t.Errorf("transactions %q, want %q", log, want)
	}
	if updates != 2 {
		t.Errorf("%d updates (V1 and V2), want the insert's two only", updates)
	}
	// The transactions after the insert's open and end at the state the
	// insert left, as yjs's opened at their calls do.
	if len(states) != 2*len(want) || maps.Equal(states[0], states[1]) {
		t.Fatalf("states %v", states)
	}
	for i := 2; i < len(states); i++ {
		if !maps.Equal(states[i], states[1]) {
			t.Errorf("transaction %d's %s state %v, want the insert's after-state %v", i/2+1, []string{"before", "after"}[i%2], states[i], states[1])
		}
	}
}

// A Load inside the commit of a subdocument's own report (an outside
// Load's) reports it again when a callback of that commit makes it, as
// yjs's load() does before its shouldLoad is set, and is deduplicated
// when another goroutine makes it at that moment.
func TestSubdocLoad_DuringItsOwnReport(t *testing.T) {
	setup := func(t *testing.T) (*ygo.Doc, *ygo.Doc, *int) {
		d := ygo.NewDoc()
		a := deferredSubs(t, d, ygo.NewMap(d, "m"), "a")[0]
		n := new(int)
		d.OnSubdocs(func(e ygo.SubdocsEvent) {
			if slices.Contains(e.Loaded, "A") {
				*n++
			}
		})
		return d, a, n
	}
	t.Run("the handler's own Load reports again", func(t *testing.T) {
		d, a, n := setup(t)
		var during []bool
		d.OnSubdocs(func(e ygo.SubdocsEvent) {
			if *n == 1 && len(during) == 0 {
				during = append(during, a.ShouldLoad())
				a.Load()
				during = append(during, a.ShouldLoad())
			}
		})
		a.Load()
		if *n != 2 || !slices.Equal(during, []bool{false, true}) {
			t.Errorf("%d reports, ShouldLoad around the inner Load %v; want 2, [false true]", *n, during)
		}
	})
	t.Run("another goroutine's Load is deduplicated", func(t *testing.T) {
		d, a, n := setup(t)
		once := false
		d.OnSubdocs(func(e ygo.SubdocsEvent) {
			if *n == 1 && !once {
				once = true
				done := make(chan struct{})
				go func() {
					a.Load()
					close(done)
				}()
				<-done
			}
		})
		a.Load()
		if *n != 1 || !a.ShouldLoad() {
			t.Errorf("%d reports, marked %v; want 1, marked", *n, a.ShouldLoad())
		}
	})
	t.Run("the goroutine that drains the report is its committer", func(t *testing.T) {
		d, a, n := setup(t)
		once := false
		d.OnSubdocs(func(e ygo.SubdocsEvent) {
			if *n == 1 && !once {
				once = true
				a.Load()
			}
		})
		r := d.ReadTxn()
		queued := make(chan struct{})
		go func() {
			a.Load() // the reader holds the lock: queued
			close(queued)
		}()
		<-queued
		r.Close() // reports it, on this goroutine
		if *n != 2 {
			t.Errorf("%d reports, want 2", *n)
		}
	})
	t.Run("the inner Load stands when the handler then panics", func(t *testing.T) {
		d, a, n := setup(t)
		once := false
		d.OnSubdocs(func(e ygo.SubdocsEvent) {
			if *n == 1 && !once {
				once = true
				a.Load()
				panic("after the Load")
			}
		})
		// ygo runs the follow-ups a panicking handler's commit queued (yjs's
		// throwing 'subdocs' handler leaves its second report behind).
		if v := catchPanicValue(a.Load); v != "after the Load" {
			t.Fatalf("Load raised %v", v)
		}
		if *n != 2 || !a.ShouldLoad() {
			t.Errorf("%d reports, marked %v; want 2, marked", *n, a.ShouldLoad())
		}
	})
}

// Goroutines Load one subdocument at once while its report's handler
// Loads it too: the handler's Load makes the one second report, the
// goroutines' none.
func TestSubdocLoad_ConcurrentWithAReloadingHandler(t *testing.T) {
	for i := 0; i < 200; i++ {
		d := ygo.NewDoc()
		a := deferredSubs(t, d, ygo.NewMap(d, "m"), "a")[0]
		var mu sync.Mutex
		n := 0
		d.OnSubdocs(func(e ygo.SubdocsEvent) {
			if !slices.Contains(e.Loaded, "A") {
				return
			}
			mu.Lock()
			n++
			first := n == 1
			mu.Unlock()
			if first {
				a.Load()
			}
		})
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				a.Load()
			}()
		}
		wg.Wait()
		mu.Lock()
		got := n
		mu.Unlock()
		if got != 2 {
			t.Fatalf("round %d: %d reports, want 2", i, got)
		}
	}
}
