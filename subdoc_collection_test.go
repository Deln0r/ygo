package ygo_test

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/Deln0r/ygo"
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
