package attribution_test

import (
	"encoding/json"
	"sync"
	"testing"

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
