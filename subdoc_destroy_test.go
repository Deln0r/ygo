package ygo_test

import (
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/Deln0r/ygo"
)

// destroyTree makes a writer w holding S under "k", and S holding G under
// "g"; it returns them with a log of their 'subdocs' and 'destroy' events.
func destroyTree(t *testing.T) (w, s, g *ygo.Doc, log func() []string) {
	t.Helper()
	var mu sync.Mutex
	var lines []string
	add := func(l string) {
		mu.Lock()
		lines = append(lines, l)
		mu.Unlock()
	}
	w = ygo.NewDocWithOptions(ygo.Options{GUID: "w", ClientID: 7})
	s = ygo.NewDocWithOptions(ygo.Options{GUID: "S"})
	g = ygo.NewDocWithOptions(ygo.Options{GUID: "G"})
	wm, sm := ygo.NewMap(w, "m"), ygo.NewMap(s, "m") // handles before the transactions
	txn := w.WriteTxn()
	if err := wm.SetSubdoc(txn, "k", s); err != nil {
		t.Fatal(err)
	}
	txn.Commit()
	txn = s.WriteTxn()
	if err := sm.SetSubdoc(txn, "g", g); err != nil {
		t.Fatal(err)
	}
	txn.Commit()
	for _, d := range []*ygo.Doc{w, s, g} {
		name := d.GUID()
		d.OnSubdocs(func(e ygo.SubdocsEvent) {
			add(fmt.Sprintf("%s subdocs added=%v removed=%v", name, e.Added, e.Removed))
		})
		d.OnDestroy(func(x *ygo.Doc) { add("destroy " + x.GUID()) })
	}
	return w, s, g, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

// yjs's count of listener drops: a destroy of a live subdocument drops
// them twice (the nested destroy its parent's cleanup runs, then the outer
// one), a later destroy once more; a removal twice (the removal and its
// echo).
func TestDestroy_ListenerDrops(t *testing.T) {
	w, s, _, _ := destroyTree(t)
	s.Destroy()
	if n := s.ListenerDrops(); n != 2 {
		t.Errorf("after Destroy: %d drops, want 2", n)
	}
	s.Destroy()
	if n := s.ListenerDrops(); n != 3 {
		t.Errorf("after a second Destroy: %d drops, want 3", n)
	}
	fresh, ok := ygo.NewMap(w, "m").GetDoc(w, "k")
	if !ok || fresh == s || fresh.IsDestroyed() || fresh.ShouldLoad() {
		t.Fatalf("the reference's handle after Destroy: %v (same %v, destroyed %v, loaded %v)", ok, fresh == s, fresh.IsDestroyed(), fresh.ShouldLoad())
	}
	// A removal: two drops, as released.
	wm := ygo.NewMap(w, "m")
	txn := w.WriteTxn()
	wm.Delete(txn, "k")
	txn.Commit()
	if n := fresh.ListenerDrops(); n != 2 {
		t.Errorf("after a removal: %d drops, want 2", n)
	}
}

// Two Destroy calls on one handle at once: the parent reports it removed
// once, the reference ends with one fresh handle, and the drops add up to
// a destroy and a later one (3).
func TestDestroy_Concurrent(t *testing.T) {
	for i := 0; i < 50; i++ {
		w, s, _, log := destroyTree(t)
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() { defer wg.Done(); s.Destroy() }()
		}
		wg.Wait()
		removed := 0
		for _, l := range log() {
			if l == "w subdocs added=[S] removed=[S]" {
				removed++
			}
		}
		if removed != 1 {
			t.Fatalf("run %d: the parent reported the handle removed %d times\n%v", i, removed, log())
		}
		// As two destroys in sequence: S's listeners see the first one's
		// two cascades, and are gone for the second's.
		cascades := 0
		for _, l := range log() {
			if l == "S subdocs added=[G] removed=[G]" {
				cascades++
			}
		}
		if cascades != 2 {
			t.Fatalf("run %d: S's listeners saw %d cascade reports, want 2\n%v", i, cascades, log())
		}
		if n := s.ListenerDrops(); n != 3 {
			t.Fatalf("run %d: %d drops, want 3", i, n)
		}
		if got := w.GetSubdocs(); len(got) != 1 || got[0] == s {
			t.Fatalf("run %d: parent's registry %v", i, got)
		}
	}
}

// A Destroy racing a removal of the same reference: no deadlock, the
// handle ends detached and destroyed, the parent holds no reference to it,
// and its grandchild is destroyed.
func TestDestroy_RacesARemoval(t *testing.T) {
	for i := 0; i < 50; i++ {
		w, s, g, _ := destroyTree(t)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); s.Destroy() }()
		wm := ygo.NewMap(w, "m")
		go func() {
			defer wg.Done()
			txn := w.WriteTxn()
			wm.Delete(txn, "k")
			txn.Commit()
		}()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("run %d: deadlock", i)
		}
		if !s.IsDestroyed() || !g.IsDestroyed() {
			t.Fatalf("run %d: destroyed S %v, G %v", i, s.IsDestroyed(), g.IsDestroyed())
		}
		if len(w.GetSubdocs()) != 0 {
			t.Fatalf("run %d: the parent still holds %v", i, w.Subdocs())
		}
		// Destroy first: S's own 2, and the removal then destroys the fresh
		// handle; the removal first: its 2 on S, then the Destroy's 1.
		if n := s.ListenerDrops(); n != 2 && n != 3 {
			t.Fatalf("run %d: %d drops, want 2 or 3", i, n)
		}
	}
}

// A removal whose cascade finds the removed subdocument's lock held (a
// reader of S on another goroutine): the parent's commit does not wait;
// G's destroy and S's 'destroy' wait for the reader, and S's listeners see
// G's report before S's 'destroy'.
func TestDestroy_CascadeWaitsForTheChildsLock(t *testing.T) {
	w, s, g, log := destroyTree(t)
	wm := ygo.NewMap(w, "m")
	read := make(chan string, 1)
	// The queued finish runs without S's lock: a handler can open a read
	// transaction of S.
	s.OnDestroy(func(d *ygo.Doc) {
		rt := d.ReadTxn()
		rt.Close()
		read <- "read"
	})
	rt := s.ReadTxn() // S's lock is held
	committed := make(chan struct{})
	go func() {
		txn := w.WriteTxn()
		wm.Delete(txn, "k")
		txn.Commit()
		close(committed)
	}()
	select {
	case <-committed:
	case <-time.After(10 * time.Second):
		t.Fatal("the parent's commit waited for the child's lock")
	}
	if g.IsDestroyed() {
		t.Fatal("G was destroyed while S's lock was held")
	}
	for _, l := range log() {
		if l == "destroy S" {
			t.Fatal("S's 'destroy' ran before the reports it queued")
		}
	}
	closed := make(chan struct{})
	go func() { rt.Close(); close(closed) }() // releases S's lock: the queue runs
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the queued destroy hung (a handler could not read S)")
	}
	select {
	case <-read:
	default:
		t.Fatal("S's OnDestroy did not run")
	}
	if !g.IsDestroyed() {
		t.Fatal("G was not destroyed once S's lock was released")
	}
	got := log()
	iG, iS := -1, -1
	for i, l := range got {
		switch l {
		case "S subdocs added=[G] removed=[G]":
			iG = i
		case "destroy S":
			iS = i
		}
	}
	if iG < 0 || iS < 0 || iG > iS {
		t.Fatalf("S's report of G (at %d) must come before 'destroy S' (at %d):\n%v", iG, iS, got)
	}
}

// A direct Destroy whose cascade waits for a child's lock: it blocks until
// the lock is released, then finishes.
func TestDestroy_DirectWaitsForTheChildsLock(t *testing.T) {
	_, s, g, _ := destroyTree(t)
	rt := s.ReadTxn()
	done := make(chan struct{})
	go func() { s.Destroy(); close(done) }()
	select {
	case <-done:
		t.Fatal("Destroy finished while the subdocument's lock was held")
	case <-time.After(200 * time.Millisecond):
	}
	rt.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Destroy never finished")
	}
	if !g.IsDestroyed() || !s.IsDestroyed() {
		t.Fatal("not destroyed")
	}
}

// A callback panic during a Destroy (a grandchild's OnDestroy, here)
// does not stop the destroy: everything is destroyed and reported, and
// the panic is raised once, at the end.
func TestDestroy_CallbackPanicRaisedAtTheEnd(t *testing.T) {
	w, s, g, log := destroyTree(t)
	g.OnDestroy(func(*ygo.Doc) { panic("from G") })
	var raised any
	func() {
		defer func() { raised = recover() }()
		s.Destroy()
	}()
	if raised != "from G" {
		t.Fatalf("raised %v, want \"from G\"", raised)
	}
	if !s.IsDestroyed() || !g.IsDestroyed() {
		t.Fatal("the destroy stopped at the panic")
	}
	if fresh, _ := ygo.NewMap(w, "m").GetDoc(w, "k"); fresh == s {
		t.Fatal("the reference kept the destroyed handle")
	}
	sawS := false
	for _, l := range log() {
		if l == "destroy S" {
			sawS = true
		}
	}
	if !sawS {
		t.Fatalf("S's 'destroy' did not run after G's handler panicked:\n%v", log())
	}
}

// OnDestroy's unsubscribe works, and a destroy drops the handlers it ran.
func TestDestroy_OnDestroyUnsubscribe(t *testing.T) {
	d := ygo.NewDoc()
	calls := 0
	off := d.OnDestroy(func(*ygo.Doc) { calls++ })
	other := 0
	d.OnDestroy(func(*ygo.Doc) { other++ })
	off()
	d.Destroy()
	d.Destroy()
	if calls != 0 || other != 1 {
		t.Fatalf("calls %d (unsubscribed), other %d; want 0 and 1", calls, other)
	}
	if !d.IsDestroyed() {
		t.Fatal("a root Destroy did not mark the document")
	}
}

// A removal's cascade destroys a grandchild as yjs does: its own destroy
// and the one its report's commit runs drop its listeners twice.
func TestDestroy_RemovalCascadeDrops(t *testing.T) {
	w, s, g, _ := destroyTree(t)
	wm := ygo.NewMap(w, "m")
	txn := w.WriteTxn()
	wm.Delete(txn, "k")
	txn.Commit()
	if n := g.ListenerDrops(); n != 2 {
		t.Fatalf("G: %d drops, want 2", n)
	}
	// The echo destroyed the removal's replacement of G too; S now holds a
	// fresh one.
	subs := s.GetSubdocs()
	if len(subs) != 1 || subs[0] == g || subs[0].IsDestroyed() {
		t.Fatalf("S holds %v", subs)
	}
}

// A removal whose cascade finds S's lock held: once it is released, the
// echo's cascade destroys the handle the removal's cascade put on G's
// reference, not G again, as two cascades in sequence do.
func TestDestroy_ContendedEchoDestroysTheReplacement(t *testing.T) {
	w, s, g, _ := destroyTree(t)
	wm := ygo.NewMap(w, "m")
	sm := ygo.NewMap(s, "m")
	rt := s.ReadTxn()
	txn := w.WriteTxn()
	wm.Delete(txn, "k")
	txn.Commit()
	rt.Close()
	if n := g.ListenerDrops(); n != 2 {
		t.Fatalf("G: %d drops, want 2 (destroyed once)", n)
	}
	cur, ok := sm.GetDoc(s, "g")
	if !ok || cur == g || cur.IsDestroyed() {
		t.Fatalf("G's reference holds %v (G itself: %v)", cur, cur == g)
	}
	// Exactly one handle between G and the current one, destroyed by the
	// echo: S's registry holds only the current one.
	if subs := s.GetSubdocs(); len(subs) != 1 || subs[0] != cur {
		t.Fatalf("S's registry %v", subs)
	}
}

// A removal and a Destroy of the same handle on two goroutines run its
// OnDestroy handler once.
func TestDestroy_HandlerRunsOnceForConcurrentFinishes(t *testing.T) {
	w := ygo.NewDoc()
	wm := ygo.NewMap(w, "m")
	s := ygo.NewDocWithOptions(ygo.Options{GUID: "S"})
	txn := w.WriteTxn()
	if err := wm.SetSubdoc(txn, "k", s); err != nil {
		t.Fatal(err)
	}
	txn.Commit()
	var mu sync.Mutex
	calls := 0
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s.OnDestroy(func(*ygo.Doc) {
		mu.Lock()
		calls++
		mu.Unlock()
		once.Do(func() { close(entered); <-release })
	})
	go func() {
		txn := w.WriteTxn()
		wm.Delete(txn, "k")
		txn.Commit()
	}()
	<-entered // the removal's finish runs the handler
	done := make(chan struct{})
	go func() { s.Destroy(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Destroy waited for the removal's handler")
	}
	close(release)
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("the handler ran %d times, want 1", calls)
	}
}

// One goroutine runs a document's queue at a time: while a queued finish
// runs S's OnDestroy handler (without S's lock), another goroutine that
// takes and releases S's lock does not run the entries after it.
func TestDestroy_OneRunnerPerQueue(t *testing.T) {
	w, s, _, _ := destroyTree(t)
	wm := ygo.NewMap(w, "m")
	sm := ygo.NewMap(s, "m")
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s.OnDestroy(func(*ygo.Doc) { once.Do(func() { close(entered); <-release }) })
	rt := s.ReadTxn()
	txn := w.WriteTxn()
	wm.Delete(txn, "k") // the cascades and S's finishes wait for S's lock
	txn.Commit()
	closed := make(chan struct{})
	go func() { rt.Close(); close(closed) }() // runs the queue, then blocks in the handler
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("S's handler never ran")
	}
	// The removal's cascade replaced G; the echo's destroy of that
	// replacement is queued after the blocked finish.
	g1, _ := sm.GetDoc(s, "g")
	rt2 := s.ReadTxn()
	rt2.Close() // must not run the queue beside the blocked runner
	if g1.IsDestroyed() {
		t.Fatal("an entry after the running one ran on another goroutine")
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the queue's runner never finished")
	}
	if !g1.IsDestroyed() {
		t.Fatal("the queue's runner did not run the rest")
	}
}

// A runtime.Goexit in a handler of a destroy that waited in a queue (a
// grandchild's OnDestroy, three levels down) leaves no lock held.
func TestDestroy_GoexitInAQueuedCascadeReleasesTheLocks(t *testing.T) {
	w := ygo.NewDoc()
	s := ygo.NewDocWithOptions(ygo.Options{GUID: "S"})
	c := ygo.NewDocWithOptions(ygo.Options{GUID: "C"})
	g := ygo.NewDocWithOptions(ygo.Options{GUID: "G"})
	wm, sm, cm := ygo.NewMap(w, "m"), ygo.NewMap(s, "m"), ygo.NewMap(c, "m")
	for _, x := range []struct {
		d   *ygo.Doc
		m   *ygo.Map
		sub *ygo.Doc
	}{{w, wm, s}, {s, sm, c}, {c, cm, g}} {
		txn := x.d.WriteTxn()
		if err := x.m.SetSubdoc(txn, "k", x.sub); err != nil {
			t.Fatal(err)
		}
		txn.Commit()
	}
	g.OnDestroy(func(*ygo.Doc) { runtime.Goexit() })
	rt := s.ReadTxn()
	txn := w.WriteTxn()
	wm.Delete(txn, "k") // S's cascade waits for the reader
	txn.Commit()
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		rt.Close() // runs the queue: G's handler ends this goroutine
	}()
	<-exited
	for _, d := range []*ygo.Doc{s, c} {
		got := make(chan struct{})
		go func() {
			txn := d.WriteTxn()
			txn.Commit()
			close(got)
		}()
		select {
		case <-got:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s is still locked after the Goexit", d.GUID())
		}
	}
}

// Readers of S coming and going while a removal cascades into it: the
// outcome is the one of the cascades in sequence. G is destroyed once (two
// drops), the reference ends with a live fresh handle, S's registry holds
// only that one, and nothing is left waiting.
func TestDestroy_ReadersDuringARemoval(t *testing.T) {
	for i := 0; i < 300; i++ {
		w, s, g, log := destroyTree(t)
		wm, sm := ygo.NewMap(w, "m"), ygo.NewMap(s, "m")
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					rt := s.ReadTxn()
					rt.Close()
				}
			}()
		}
		txn := w.WriteTxn()
		wm.Delete(txn, "k")
		txn.Commit()
		close(stop)
		wg.Wait()
		// A last release runs whatever still waits.
		rt := s.ReadTxn()
		rt.Close()
		deadline := time.Now().Add(10 * time.Second)
		for {
			cur, ok := sm.GetDoc(s, "g")
			subs := s.GetSubdocs()
			if g.ListenerDrops() == 2 && ok && cur != g && !cur.IsDestroyed() && len(subs) == 1 && subs[0] == cur && s.ListenerDrops() == 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("run %d: G drops %d, current %v (destroyed %v), S's registry %v, S drops %d\n%v", i, g.ListenerDrops(), cur == g, cur.IsDestroyed(), subs, s.ListenerDrops(), log())
			}
			time.Sleep(time.Millisecond)
		}
	}
}
