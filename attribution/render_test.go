package attribution_test

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/attribution"
)

func edited(t *testing.T) (*ygo.Doc, [][]byte) {
	t.Helper()
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 1, DisableGC: true})
	var updates [][]byte
	d.OnUpdate(func(u []byte, _ any) { updates = append(updates, append([]byte(nil), u...)) })
	text, arr, m := ygo.NewText(d, "t"), ygo.NewArray(d, "a"), ygo.NewMap(d, "m")
	txn := d.WriteTxn()
	_ = text.Insert(txn, 0, "hello world")
	arr.Push(txn, 1, 2, 3)
	m.Set(txn, "k", "v")
	txn.Commit()
	txn = d.WriteTxn()
	_ = text.Delete(txn, 0, 6)
	arr.Delete(txn, 1, 1)
	txn.Commit()
	return d, updates
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestDiffDocsToDelta_SameDocument: a document diffed with itself has no
// change ({"type":"delta"}, as yjs gives), and StaticDiff(d, d) renders as
// NoAttributions does: one read lock, not two.
func TestDiffDocsToDelta_SameDocument(t *testing.T) {
	d, _ := edited(t)
	got, err := attribution.DiffDocsToDelta(d, d, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s := jsonOf(t, got); s != `{"type":"delta"}` {
		t.Fatalf("diff with itself: %s", s)
	}
	text := ygo.NewText(d, "t")
	a, err := attribution.Render(d, text, attribution.StaticDiff(d, d), attribution.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := attribution.Render(d, text, attribution.NoAttributions(), attribution.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if jsonOf(t, a) != jsonOf(t, b) {
		t.Fatalf("StaticDiff(d, d) %s, NoAttributions %s", jsonOf(t, a), jsonOf(t, b))
	}
}

// TestRender_Concurrent: one manager of each kind rendered from many
// goroutines at once while another goroutine edits the document; under
// -race this checks that rendering shares no state between calls and
// reads the document only under its lock (nested types' JSON included).
func TestRender_Concurrent(t *testing.T) {
	prev, updates := edited(t)
	next := ygo.NewDocWithOptions(ygo.Options{DisableGC: true})
	for _, u := range updates {
		if err := ygo.ApplyUpdate(next, u); err != nil {
			t.Fatal(err)
		}
	}
	nested := ygo.NewArray(next, "nested")
	txn := next.WriteTxn()
	inner := nested.InsertText(txn, 0)
	_ = inner.Insert(txn, 0, "inside")
	txn.Commit()
	var seen attribution.ContentMap
	for _, u := range updates {
		s, err := attribution.Stamp(seen, u, []*attribution.Attribute{attribution.MustAttribute("insert", "a")}, []*attribution.Attribute{attribution.MustAttribute("delete", "a")})
		if err != nil {
			t.Fatal(err)
		}
		seen = attribution.MergeContentMaps(seen, s)
	}
	snap := ygo.CreateSnapshot(prev)
	managers := []attribution.Manager{
		attribution.Twoset(seen.Inserts, seen.Deletes),
		attribution.StaticDiff(prev, next),
		attribution.SnapshotDiff(snap, ygo.CreateSnapshot(next)),
		attribution.NoAttributions(),
	}
	text := ygo.NewText(next, "t")
	other := ygo.NewMap(next, "other")
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			txn := next.WriteTxn()
			other.Set(txn, "i", int64(i))
			txn.Commit()
		}
	}()
	var renders sync.WaitGroup
	for g := 0; g < 8; g++ {
		renders.Add(1)
		go func(g int) {
			defer renders.Done()
			for i := 0; i < 20; i++ {
				am := managers[(g+i)%len(managers)]
				for _, typ := range []attribution.Shared{text, nested} {
					d, err := attribution.Render(next, typ, am, attribution.Options{})
					if err != nil {
						t.Error(err)
						return
					}
					_ = jsonOf(t, d)
				}
				if _, err := attribution.DiffDocsToDelta(prev, next, nil); err != nil {
					t.Error(err)
					return
				}
			}
		}(g)
	}
	renders.Wait()
	close(stop)
	wg.Wait()
}

// TestRender_Subdocuments: a map holding a populated subdocument renders
// its content as yjs 14 does (a root text as its string, a root map as its
// entries), and a deleted one, recovered by StaticDiff from the previous
// document, takes its value from that document's subdocument.
func TestRender_Subdocuments(t *testing.T) {
	parent := ygo.NewDocWithOptions(ygo.Options{ClientID: 1, DisableGC: true})
	m := ygo.NewMap(parent, "m")
	txn := parent.WriteTxn()
	sub := m.SetDoc(txn, "s")
	txn.Commit()
	st, sm := ygo.NewText(sub, "t"), ygo.NewMap(sub, "settings")
	stx := sub.WriteTxn()
	_ = st.Insert(stx, 0, "hi")
	sm.Set(stx, "x", int64(1))
	stx.Commit()
	got, err := attribution.Render(parent, m, attribution.NoAttributions(), attribution.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if s := jsonOf(t, got); s != `{"type":"delta","attrs":{"s":{"type":"insert","value":{"settings":{"x":1},"t":"hi"}}}}` {
		t.Fatalf("populated subdocument: %s", s)
	}

	prev := ygo.NewDocWithOptions(ygo.Options{DisableGC: true})
	if err := ygo.ApplyUpdate(prev, ygo.EncodeStateAsUpdate(parent)); err != nil {
		t.Fatal(err)
	}
	psub, ok := prev.LookupSubdoc(sub.GUID())
	if !ok {
		t.Fatal("the previous document did not register the subdocument")
	}
	if err := ygo.ApplyUpdate(psub, ygo.EncodeStateAsUpdate(sub)); err != nil {
		t.Fatal(err)
	}
	next := ygo.NewDoc()
	if err := ygo.ApplyUpdate(next, ygo.EncodeStateAsUpdate(prev)); err != nil {
		t.Fatal(err)
	}
	nm := ygo.NewMap(next, "m")
	ntx := next.WriteTxn()
	nm.Delete(ntx, "s")
	ntx.Commit()
	got, err = attribution.Render(next, nm, attribution.StaticDiff(prev, next), attribution.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if s := jsonOf(t, got); s != `{"type":"delta","attrs":{"s":{"type":"delete","attribution":{"delete":[]},"prevValue":{"settings":{"x":1},"t":"hi"}}}}` {
		t.Fatalf("deleted subdocument: %s", s)
	}
}

// TestRender_SubdocumentLockOrder: rendering a parent does not hold its
// lock while it reads a subdocument. A child transaction that writes the
// parent (as a child's observer may) while a render of the parent waits
// for the child would otherwise deadlock.
func TestRender_SubdocumentLockOrder(t *testing.T) {
	parent := ygo.NewDocWithOptions(ygo.Options{DisableGC: true})
	m := ygo.NewMap(parent, "m")
	txn := parent.WriteTxn()
	sub := m.SetDoc(txn, "s")
	txn.Commit()
	st := ygo.NewText(sub, "t")
	other := ygo.NewMap(parent, "other")

	childTxn := sub.WriteTxn() // the child is busy
	rendered := make(chan error, 1)
	go func() {
		_, err := attribution.Render(parent, m, attribution.NoAttributions(), attribution.Options{})
		rendered <- err
	}()
	time.Sleep(100 * time.Millisecond) // the render reaches the child and waits
	wrote := make(chan struct{})
	go func() {
		ptx := parent.WriteTxn() // the child's callback writes the parent
		other.Set(ptx, "k", "v")
		ptx.Commit()
		close(wrote)
	}()
	select {
	case <-wrote:
	case <-time.After(5 * time.Second):
		t.Fatal("the parent stayed locked by a render waiting for its subdocument")
	}
	_ = st.Insert(childTxn, 0, "x")
	childTxn.Commit()
	select {
	case err := <-rendered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the render did not finish")
	}
}

// TestRender_DeepXML: a chain of nested XML elements renders shallowly in
// time linear in its length (each child's string is reused, not computed
// again by its parent).
func TestRender_DeepXML(t *testing.T) {
	d := ygo.NewDoc()
	f := ygo.NewXmlFragment(d, "x")
	txn := d.WriteTxn()
	el := f.InsertXmlElement(txn, 0, "e")
	for i := 0; i < 40; i++ {
		el = el.InsertXmlElement(txn, 0, "e")
	}
	txn.Commit()
	done := make(chan string, 1)
	go func() {
		out, err := attribution.Render(d, f, attribution.NoAttributions(), attribution.Options{})
		if err != nil {
			t.Error(err)
		}
		done <- jsonOf(t, out)
	}()
	select {
	case s := <-done:
		var v struct {
			Children []struct {
				Insert []string `json:"insert"`
			} `json:"children"`
		}
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatal(err)
		}
		if want := strings.Repeat("<e>", 41) + strings.Repeat("</e>", 41); len(v.Children) != 1 || len(v.Children[0].Insert) != 1 || v.Children[0].Insert[0] != want {
			t.Fatalf("rendered %s", s)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("41 nested elements did not render in 10 s")
	}
}

// TestRender_YjsWrittenValues: values yjs's API can write that ygo's does
// not, from yjs 14's own updates. An XML attribute holding a shared array
// is "[object Object]" in the element's string, one holding a text its
// string; a map value held as string content renders its last character
// (yjs renders its last UTF-16 unit, half a surrogate pair here: the
// documented difference).
func TestRender_YjsWrittenValues(t *testing.T) {
	for _, c := range []struct{ update, root, want string }{
		{"01050300070101780301702700030001610008000301027d017d02270003000174020400030402747800", "x", `{"type":"delta","children":[{"type":"insert","insert":["\u003cp a=\"[object Object]\" t=\"tx\"\u003e\u003c/p\u003e"]}]}`},
		{"010107002401016d016b0561f09f988000", "m", `{"type":"delta","attrs":{"k":{"type":"insert","value":"😀"}}}`},
	} {
		b, _ := hex.DecodeString(c.update)
		d := ygo.NewDoc()
		if err := ygo.ApplyUpdate(d, b); err != nil {
			t.Fatal(err)
		}
		var typ attribution.Shared = ygo.NewMap(d, c.root)
		if c.root == "x" {
			typ = ygo.NewXmlFragment(d, c.root)
		}
		out, err := attribution.Render(d, typ, attribution.NoAttributions(), attribution.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if s := jsonOf(t, out); s != c.want {
			t.Errorf("%s:\n got  %s\n want %s", c.root, s, c.want)
		}
	}
}
