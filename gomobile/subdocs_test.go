package gomobile_test

import (
	"bytes"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/Deln0r/ygo/gomobile"
)

type subdocsRecorder struct {
	events []*gomobile.SubdocsEvent
	onEach func(*gomobile.SubdocsEvent)
}

func (r *subdocsRecorder) OnSubdocs(e *gomobile.SubdocsEvent) {
	r.events = append(r.events, e)
	if r.onEach != nil {
		r.onEach(e)
	}
}

type updateCounter struct{ n int }

func (c *updateCounter) OnUpdate([]byte, string) { c.n++ }

func TestSubdocOptions_JSON(t *testing.T) {
	sub, err := gomobile.NewDocWithOptionsJSON([]byte(`{"guid":"s1","autoLoad":true,"meta":{"b":[1,"x"],"a":null},"collectionid":"c","shouldLoad":false,"gc":false}`))
	if err != nil {
		t.Fatal(err)
	}
	if sub.GUID() != "s1" || !sub.AutoLoad() || sub.ShouldLoad() || sub.CollectionID() != "c" || !sub.HasCollectionID() {
		t.Errorf("options: guid %q autoLoad %v shouldLoad %v collection %q/%v", sub.GUID(), sub.AutoLoad(), sub.ShouldLoad(), sub.CollectionID(), sub.HasCollectionID())
	}
	if got := string(sub.MetaJSON()); got != `{"a":null,"b":[1,"x"]}` {
		t.Errorf("meta %s", got)
	}
	def, err := gomobile.NewDocWithOptionsJSON([]byte(`{}`))
	if err != nil || !def.ShouldLoad() || def.AutoLoad() || def.HasCollectionID() || string(def.MetaJSON()) != "null" || def.GUID() == "" {
		t.Errorf("defaults: err %v shouldLoad %v", err, def.ShouldLoad())
	}
	for _, bad := range []string{
		`{"guid":""}`, `{"collectionid":""}`, `{"guid":1}`, `{"autoLoad":"yes"}`,
		`{"shouldLoad":null}`, `{"gc":0}`, `{"autoload":true}`, `[]`, `null`, `{"guid":"a"} {}`, `{`,
	} {
		if _, err := gomobile.NewDocWithOptionsJSON([]byte(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// A subdocument inserted locally: events with handles, one listener state
// per handle whatever wrapper reads it, options on a receiver.
func TestSubdocs_InsertReadAndReceive(t *testing.T) {
	d := gomobile.NewDoc()
	rec := &subdocsRecorder{}
	d.ObserveSubdocs(rec)
	sub, _ := gomobile.NewDocWithOptionsJSON([]byte(`{"guid":"s","autoLoad":true,"meta":{"t":"x"},"gc":false}`))
	if err := d.Map("m").SetSubdoc("k", sub); err != nil {
		t.Fatal(err)
	}
	if len(rec.events) != 1 || string(rec.events[0].JSON()) != `{"added":["s"],"loaded":["s"],"removed":[]}` {
		t.Fatalf("events %d, %s", len(rec.events), rec.events[0].JSON())
	}
	e := rec.events[0]
	if e.AddedCount() != 1 || !e.Added(0).IsSameDocument(sub) || e.Added(1) != nil || e.Added(-1) != nil || e.Removed(0) != nil {
		t.Error("event handles")
	}
	got := d.Map("m").GetSubdoc("k")
	if got == nil || !got.IsSameDocument(sub) || d.Map("m").GetSubdoc("none") != nil {
		t.Fatal("GetSubdoc")
	}
	// A listener set through one wrapper fires for edits through another.
	c := &updateCounter{}
	got.ObserveUpdates(c)
	sub.Text("t").InsertAt(0, "hi")
	if c.n != 1 {
		t.Errorf("update listener calls %d, want 1", c.n)
	}
	if err := d.Map("m").SetSubdoc("again", sub); err == nil {
		t.Error("a reference inserted twice")
	}
	if err := d.Map("m").SetSubdoc("nil", nil); err == nil {
		t.Error("nil subdocument accepted")
	}
	if string(d.SubdocGUIDsJSON()) != `["s"]` {
		t.Errorf("GUIDs %s", d.SubdocGUIDsJSON())
	}

	r := gomobile.NewDoc()
	rr := &subdocsRecorder{}
	r.ObserveSubdocs(rr)
	mustApply(t, r, d.EncodeStateAsUpdate())
	h := r.Map("m").GetSubdoc("k")
	if h == nil || !h.ShouldLoad() || !h.AutoLoad() || string(h.MetaJSON()) != `{"t":"x"}` {
		t.Fatalf("receiver handle %v", h)
	}
	if len(rr.events) != 1 || string(rr.events[0].JSON()) != `{"added":["s"],"loaded":["s"],"removed":[]}` {
		t.Errorf("receiver events %d", len(rr.events))
	}
	// The receiver's bytes are the writer's: this package adds nothing.
	if string(r.EncodeStateAsUpdate()) != string(d.EncodeStateAsUpdate()) {
		t.Error("receiver writes different bytes")
	}
}

// Array references, Load from a listener, removal reported twice, and a
// listener on a removed handle: dropped by its destroy, set again works.
func TestSubdocs_ArrayLoadRemoveAndListenersAfterDestroy(t *testing.T) {
	d := gomobile.NewDoc()
	a := d.Array("a")
	deferred, _ := gomobile.NewDocWithOptionsJSON([]byte(`{"guid":"d","shouldLoad":false}`))
	rec := &subdocsRecorder{}
	rec.onEach = func(e *gomobile.SubdocsEvent) {
		for i := 0; i < e.AddedCount(); i++ {
			e.Added(i).Load() // safe in a listener
		}
	}
	d.ObserveSubdocs(rec)
	if err := a.InsertSubdoc(5, deferred); err != nil { // past the end: last
		t.Fatal(err)
	}
	if err := a.InsertSubdoc(-1, deferred); err == nil {
		t.Error("negative index accepted")
	}
	if len(rec.events) != 2 || string(rec.events[1].JSON()) != `{"added":[],"loaded":["d"],"removed":[]}` {
		t.Fatalf("events %d", len(rec.events))
	}
	h := a.GetSubdoc(0)
	if h == nil || !h.ShouldLoad() || a.GetSubdoc(1) != nil || a.GetSubdoc(-1) != nil {
		t.Fatal("GetSubdoc")
	}
	c := &updateCounter{}
	h.ObserveUpdates(c)
	rec.onEach = nil
	a.DeleteAt(0, 1)
	if len(rec.events) != 4 || rec.events[2].RemovedCount() != 1 || rec.events[3].RemovedCount() != 1 || !h.IsDestroyed() {
		t.Fatalf("removal: %d events, destroyed %v", len(rec.events), h.IsDestroyed())
	}
	h.Text("t").InsertAt(0, "x")
	if c.n != 0 {
		t.Errorf("listener of a destroyed handle called %d times", c.n)
	}
	h.ObserveUpdates(c)
	h.Text("t").InsertAt(0, "y")
	if c.n != 1 {
		t.Errorf("listener set again after destroy called %d times, want 1", c.n)
	}
}

// Two references with one GUID are two subdocuments.
func TestSubdocs_TwoReferencesOneGUID(t *testing.T) {
	d := gomobile.NewDoc()
	a, _ := gomobile.NewDocWithOptionsJSON([]byte(`{"guid":"same"}`))
	b, _ := gomobile.NewDocWithOptionsJSON([]byte(`{"guid":"same"}`))
	_ = d.Map("m").SetSubdoc("x", a)
	_ = d.Map("m").SetSubdoc("y", b)
	if d.Map("m").GetSubdoc("x").IsSameDocument(d.Map("m").GetSubdoc("y")) {
		t.Error("two references share a handle")
	}
	d.Map("m").DeleteKey("x")
	if string(d.SubdocGUIDsJSON()) != `["same"]` || !d.Map("m").GetSubdoc("y").IsSameDocument(b) {
		t.Error("the other reference lost")
	}
}

// The listener registry keeps nothing alive: a document whose wrappers
// and listener (which holds its wrapper) are unreachable is collected.
func TestSubdocs_RegistryKeepsNothingAlive(t *testing.T) {
	collected := make(chan struct{})
	func() {
		d := gomobile.NewDoc()
		var c cycleListener
		c.d = d
		d.ObserveUpdates(&c)
		d.Text("t").InsertAt(0, "x")
		// A cleanup, not a finalizer: a finalizer never runs for an object
		// in a cycle, and the wrapper is in one (listener -> wrapper -> core
		// -> handler -> listener state -> listener).
		runtime.AddCleanup(d, func(ch chan struct{}) { close(ch) }, collected)
	}()
	before := gomobile.RegistrySize()
	ok := false
	for i := 0; i < 100 && !ok; i++ {
		runtime.GC()
		select {
		case <-collected:
			ok = true
		case <-time.After(20 * time.Millisecond):
		}
	}
	if !ok {
		t.Fatal("a document reachable only from its own listener was not collected")
	}
	for i := 0; i < 100 && gomobile.RegistrySize() >= before; i++ {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	if gomobile.RegistrySize() >= before {
		t.Errorf("registry still holds %d documents (had %d)", gomobile.RegistrySize(), before)
	}
}

type cycleListener struct{ d *gomobile.Doc }

func (c *cycleListener) OnUpdate([]byte, string) { _ = c.d }

// A wrapper dropped while the parent keeps the handle: a new wrapper still
// reaches the listener set before.
func TestSubdocs_NewWrapperReachesEarlierListener(t *testing.T) {
	d := gomobile.NewDoc()
	c := &updateCounter{}
	func() {
		sub, _ := gomobile.NewDocWithOptionsJSON([]byte(`{"guid":"w"}`))
		_ = d.Map("m").SetSubdoc("k", sub)
		sub.ObserveUpdates(c)
	}()
	for i := 0; i < 5; i++ {
		runtime.GC()
	}
	d.Map("m").GetSubdoc("k").Text("t").InsertAt(0, "x")
	if c.n != 1 {
		t.Errorf("listener calls %d, want 1", c.n)
	}
}

// gc:false keeps deleted content in the subdocument's state; the default
// collects it.
func TestSubdocOptions_GC(t *testing.T) {
	for _, tc := range []struct {
		opts string
		kept bool
	}{{`{"gc":false}`, true}, {`{}`, false}} {
		sub, err := gomobile.NewDocWithOptionsJSON([]byte(tc.opts))
		if err != nil {
			t.Fatal(err)
		}
		x := sub.Text("t")
		x.InsertAt(0, "hello")
		_ = x.DeleteAt(0, 5)
		if kept := bytes.Contains(sub.EncodeStateAsUpdate(), []byte("hello")); kept != tc.kept {
			t.Errorf("%s: deleted content kept %v, want %v", tc.opts, kept, tc.kept)
		}
	}
}

// Options text with a stray closing delimiter is refused.
func TestSubdocOptions_TrailingDelimiters(t *testing.T) {
	for _, bad := range []string{`{}]`, `{}}`, `{} x`} {
		if _, err := gomobile.NewDocWithOptionsJSON([]byte(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// A listener set on a removed subdocument while its removal is reported
// the second time (the echo) is dropped by the echo's destroy, as in yjs;
// setting it again afterwards works, and never twice.
func TestSubdocs_ListenerSetDuringTheEcho(t *testing.T) {
	d := gomobile.NewDoc()
	sub, _ := gomobile.NewDocWithOptionsJSON([]byte(`{"guid":"e"}`))
	_ = d.Map("m").SetSubdoc("k", sub)
	c := &updateCounter{}
	seen := 0
	d.ObserveSubdocs(&subdocsRecorder{onEach: func(e *gomobile.SubdocsEvent) {
		if e.RemovedCount() > 0 {
			seen++
			if seen == 2 {
				e.Removed(0).ObserveUpdates(c)
			}
		}
	}})
	d.Map("m").DeleteKey("k")
	sub.Text("t").InsertAt(0, "x")
	if seen != 2 || c.n != 0 {
		t.Fatalf("removal reports %d, listener calls %d; want 2, 0", seen, c.n)
	}
	sub.ObserveUpdates(c)
	sub.ObserveUpdates(c)
	sub.Text("t").InsertAt(0, "y")
	if c.n != 1 {
		t.Errorf("listener calls %d after setting it again, want 1", c.n)
	}
}

type countingSubdocs struct {
	mu sync.Mutex
	n  int
}

func (c *countingSubdocs) OnSubdocs(e *gomobile.SubdocsEvent) {
	c.mu.Lock()
	c.n += e.AddedCount()
	c.mu.Unlock()
}

// On a destroyed subdocument each ObserveUpdates / ObserveSubdocs
// registers again; replacing the listener while another goroutine commits
// still hands every update and every event to exactly one listener.
func TestSubdocs_ReplaceListenersUnderLoadAfterDestroy(t *testing.T) {
	parent := gomobile.NewDoc()
	sub, _ := gomobile.NewDocWithOptionsJSON([]byte(`{"guid":"r"}`))
	_ = parent.Map("m").SetSubdoc("k", sub)
	parent.Map("m").DeleteKey("k")
	if !sub.IsDestroyed() {
		t.Fatal("not destroyed")
	}
	ua, ub := &countingListener{}, &countingListener{}
	sa, sb := &countingSubdocs{}, &countingSubdocs{}
	sub.ObserveUpdates(ua)
	sub.ObserveSubdocs(sa)
	const commits = 1000
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < commits; i++ {
			child, _ := gomobile.NewDocWithOptionsJSON([]byte(`{}`))
			if err := sub.Array("a").InsertSubdoc(0, child); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for i := 0; ; i++ {
		select {
		case <-done:
			ua.mu.Lock()
			ub.mu.Lock()
			sa.mu.Lock()
			sb.mu.Lock()
			updates, events := ua.n+ub.n, sa.n+sb.n
			sb.mu.Unlock()
			sa.mu.Unlock()
			ub.mu.Unlock()
			ua.mu.Unlock()
			if updates != commits || events != commits {
				t.Fatalf("updates %d, subdocument events %d for %d commits", updates, events, commits)
			}
			return
		default:
		}
		if i%2 == 0 {
			sub.ObserveUpdates(ub)
			sub.ObserveSubdocs(sb)
		} else {
			sub.ObserveUpdates(ua)
			sub.ObserveSubdocs(sa)
		}
	}
}

// A subdocument listener set before the handle's destroy is dropped by it;
// set again afterwards it fires, once per event.
func TestSubdocs_SubdocsListenerAfterDestroy(t *testing.T) {
	parent := gomobile.NewDoc()
	sub, _ := gomobile.NewDocWithOptionsJSON([]byte(`{"guid":"p"}`))
	_ = parent.Map("m").SetSubdoc("k", sub)
	c := &countingSubdocs{}
	sub.ObserveSubdocs(c)
	parent.Map("m").DeleteKey("k")
	child, _ := gomobile.NewDocWithOptionsJSON([]byte(`{}`))
	_ = sub.Map("n").SetSubdoc("a", child)
	if c.n != 0 {
		t.Fatalf("dropped listener called %d times", c.n)
	}
	sub.ObserveSubdocs(c)
	sub.ObserveSubdocs(c)
	child2, _ := gomobile.NewDocWithOptionsJSON([]byte(`{}`))
	_ = sub.Map("n").SetSubdoc("b", child2)
	if c.n != 1 {
		t.Errorf("listener set again called %d times, want 1", c.n)
	}
}
