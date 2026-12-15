package ygo_test

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/store"
)

// A collection ID a peer wrote as a number is kept as written, and a
// subdocument added under that handle without one of its own inherits the
// value, as yjs's cleanupTransactions copies doc.collectionid.
func TestCollectionID_NonStringIsKeptAndInherited(t *testing.T) {
	raw, err := os.ReadFile("testdata/subdoc-event-fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Scenarios []struct {
			Name    string
			Updates []struct{ V1 string }
		}
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	r := ygo.NewDoc()
	for _, sc := range f.Scenarios {
		if sc.Name != "decoded-shouldload-and-collectionid" {
			continue
		}
		for _, u := range sc.Updates {
			b, _ := hex.DecodeString(u.V1)
			if err := ygo.ApplyUpdate(r, b); err != nil {
				t.Fatal(err)
			}
		}
	}
	var h7 *ygo.Doc
	for _, s := range r.GetSubdocs() {
		if s.GUID() == "h7" {
			h7 = s
		}
	}
	if h7 == nil {
		t.Fatal("no subdocument h7")
	}
	if v, ok := h7.CollectionIDValue(); !ok || v != int64(42) {
		t.Fatalf("h7 CollectionIDValue = %v (%T), %v; want 42", v, v, ok)
	}
	if s, ok := h7.CollectionID(); s != "" || !ok {
		t.Fatalf("h7 CollectionID = %q, %v; want \"\", true", s, ok)
	}
	child := ygo.NewDocWithOptions(ygo.Options{GUID: "child"})
	m := ygo.NewMap(h7, "m")
	txn := h7.WriteTxn()
	if err := m.SetSubdoc(txn, "c", child); err != nil {
		t.Fatal(err)
	}
	txn.Commit()
	if v, ok := child.CollectionIDValue(); !ok || v != int64(42) {
		t.Fatalf("child inherited %v (%T), %v; want 42", v, v, ok)
	}
}

type collectionUpdates struct{ V1, V2 []string }

func loadCollectionScenario(t *testing.T) collectionUpdates {
	t.Helper()
	raw, err := os.ReadFile("testdata/subdoc-event-fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Scenarios []struct {
			Name    string
			Updates []struct{ V1, V2 string }
		}
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	var out collectionUpdates
	for _, sc := range f.Scenarios {
		if sc.Name == "decoded-shouldload-and-collectionid" {
			for _, u := range sc.Updates {
				out.V1 = append(out.V1, u.V1)
				out.V2 = append(out.V2, u.V2)
			}
		}
	}
	if len(out.V1) == 0 {
		t.Fatal("scenario not found")
	}
	return out
}

// Both accessors for a collectionid of every type a peer can write, read
// from V1 and V2: CollectionID gives a string, or "" for another type, and
// whether there is one; CollectionIDValue the value as written.
func TestCollectionID_EveryType(t *testing.T) {
	ups := loadCollectionScenario(t)
	for _, v2 := range []bool{false, true} {
		r := ygo.NewDoc()
		list := ups.V1
		if v2 {
			list = ups.V2
		}
		for _, u := range list {
			b, _ := hex.DecodeString(u)
			var err error
			if v2 {
				err = ygo.ApplyUpdateV2(r, b)
			} else {
				err = ygo.ApplyUpdate(r, b)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		got := map[string]*ygo.Doc{}
		for _, s := range r.GetSubdocs() {
			got[s.GUID()] = s
		}
		for _, c := range []struct {
			guid string
			str  string
			has  bool
			val  any
		}{
			{"h1", "col", true, "col"},
			{"h2", "", false, nil},
			{"h3", "", true, ""},
			{"h4", "", true, false},
			{"h5", "", true, int64(0)},
			{"h7", "", true, int64(42)},
			{"h8", "", true, map[string]any{"x": []any{int64(1), "y"}}},
			{"h9", "", true, []any{int64(1), "z"}},
			{"h10", "", true, 1.5},
			{"h11", "", true, []byte{1, 2}},
			{"h12", "", false, nil},
		} {
			s := got[c.guid]
			if s == nil {
				t.Fatalf("v2=%v: no subdocument %s", v2, c.guid)
			}
			if str, has := s.CollectionID(); str != c.str || has != c.has {
				t.Errorf("v2=%v %s: CollectionID = %q, %v; want %q, %v", v2, c.guid, str, has, c.str, c.has)
			}
			if val, has := s.CollectionIDValue(); !reflect.DeepEqual(val, c.val) || has != c.has {
				t.Errorf("v2=%v %s: CollectionIDValue = %#v, %v; want %#v, %v", v2, c.guid, val, has, c.val, c.has)
			}
		}
	}
}

// Removing a reference destroys its handle and gives the item a fresh one
// made from the written options: the collectionid and shouldLoad the
// update carried are not on it (yjs: new Doc({ guid, ...content.opts,
// shouldLoad: false })). GC is off, so the deleted item keeps its content.
func TestCollectionID_RemovedReferenceReplacement(t *testing.T) {
	ups := loadCollectionScenario(t)
	r := ygo.NewDocWithOptions(ygo.Options{DisableGC: true})
	for _, u := range ups.V1 {
		b, _ := hex.DecodeString(u)
		if err := ygo.ApplyUpdate(r, b); err != nil {
			t.Fatal(err)
		}
	}
	old := map[string]*ygo.Doc{}
	for _, s := range r.GetSubdocs() {
		old[s.GUID()] = s
	}
	m := ygo.NewMap(r, "m")
	txn := r.WriteTxn()
	m.Delete(txn, "a") // h1: shouldLoad true, collectionid "col"
	m.Delete(txn, "g") // h7: collectionid 42
	txn.Commit()
	fresh := map[string]*ygo.Doc{}
	rt := r.ReadTxn()
	rt.Store().RangeClients(func(_ uint64, l *store.ClientBlockList) {
		for i := 0; i < l.Len(); i++ {
			cell, _ := l.Get(i)
			if it := cell.Item; it != nil && it.Content.Kind == block.KindDoc && it.IsDeleted() {
				fresh[it.Content.DocGuid], _ = it.Content.DocHandle.(*ygo.Doc)
			}
		}
	})
	rt.Close()
	for _, g := range []string{"h1", "h7"} {
		f := fresh[g]
		if f == nil || f == old[g] {
			t.Fatalf("%s: the deleted item has no fresh handle (%v)", g, f)
		}
		if !old[g].IsDestroyed() {
			t.Errorf("%s: the old handle is not destroyed", g)
		}
		if v, ok := f.CollectionIDValue(); ok {
			t.Errorf("%s: the fresh handle carries the decoded collection ID %v", g, v)
		}
		if f.ShouldLoad() {
			t.Errorf("%s: the fresh handle is marked to load", g)
		}
	}
}
