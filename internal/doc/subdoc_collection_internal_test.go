package doc

import (
	"testing"

	"github.com/Deln0r/ygo/internal/block"
)

// A destroyed reference's replacement handle is made from the written
// options only, as yjs's new Doc({ guid, ...content.opts, shouldLoad:
// false }): the collectionid and shouldLoad read from the update are not
// carried over.
func TestReplacementHandle_DropsDecodedOptions(t *testing.T) {
	d := NewDoc()
	c := block.Content{
		Kind:             block.KindDoc,
		DocGuid:          "g",
		DocOpts:          map[string]any{"autoLoad": true, "meta": "m"},
		DocShouldLoad:    true,
		DocHasCollection: true,
		DocCollection:    float64(42),
	}
	fresh := d.replacementHandle(c)
	if v, ok := fresh.CollectionIDValue(); ok {
		t.Errorf("replacement has collection ID %v, want none", v)
	}
	if fresh.ShouldLoad() {
		t.Error("replacement is marked to load")
	}
	if !fresh.AutoLoad() || fresh.Meta() != "m" || fresh.GUID() != "g" {
		t.Errorf("written options lost: autoLoad %v, meta %v, guid %q", fresh.AutoLoad(), fresh.Meta(), fresh.GUID())
	}
	// The item's content keeps what it decoded.
	if !c.DocHasCollection || c.DocCollection != float64(42) {
		t.Error("the content's decoded options changed")
	}
}

// A collection ID of another type than string: CollectionID reads it as
// ("", true), CollectionIDValue as written.
func TestCollectionID_NonString(t *testing.T) {
	d := NewDoc()
	sub := d.newRefHandle(block.Content{Kind: block.KindDoc, DocGuid: "g", DocOpts: map[string]any{}, DocHasCollection: true, DocCollection: map[string]any{"x": float64(1)}}, false)
	if s, ok := sub.CollectionID(); s != "" || !ok {
		t.Errorf("CollectionID = %q, %v; want \"\", true", s, ok)
	}
	if v, ok := sub.CollectionIDValue(); !ok || v.(map[string]any)["x"] != float64(1) {
		t.Errorf("CollectionIDValue = %v, %v", v, ok)
	}
	plain := NewDocWithOptions(Options{CollectionID: "c"})
	if v, ok := plain.CollectionIDValue(); !ok || v != "c" {
		t.Errorf("CollectionIDValue of an option = %v, %v", v, ok)
	}
	if v, ok := NewDoc().CollectionIDValue(); ok || v != nil {
		t.Errorf("no collection: %v, %v", v, ok)
	}
}

// A handle destroyed between its claim and its reference's integration:
// the reference gets a fresh handle (yjs's destroy gives one), and the
// destroyed handle gives up its claim and is reported nowhere.
func TestAddedSubdoc_DestroyedAfterItsClaim(t *testing.T) {
	d := NewDoc()
	sub := NewDocWithOptions(Options{GUID: "s"})
	if err := d.ClaimSubdoc(sub); err != nil {
		t.Fatal(err)
	}
	sub.Destroy()
	item := &block.Item{Content: SubdocContent(sub)}
	txn := d.WriteTxn()
	txn.AddedSubdoc(item)
	added := txn.SubdocsAdded()
	txn.Commit()
	fresh, _ := item.Content.DocHandle.(*Doc)
	if fresh == nil || fresh == sub || fresh.IsDestroyed() {
		t.Fatalf("the reference's handle is %v (the destroyed one: %v)", fresh, fresh == sub)
	}
	if len(added) != 1 || added[0] != "s" {
		t.Fatalf("added %v", added)
	}
	sub.subdocsMu.Lock()
	owner := sub.owner
	sub.subdocsMu.Unlock()
	if owner != nil {
		t.Fatal("the destroyed handle kept its claim")
	}
	if got := d.GetSubdocs(); len(got) != 1 || got[0] != fresh {
		t.Fatalf("registry %v", got)
	}
}

// A cascade that walks a registry copy older than the reference (the
// handle was replaced since) destroys the handle the reference holds now,
// not the replaced one again.
func TestDestroy_ChildNestedStaleRegistryCopy(t *testing.T) {
	s := NewDocWithOptions(Options{GUID: "S"})
	g := NewDocWithOptions(Options{GUID: "G"})
	if err := s.ClaimSubdoc(g); err != nil {
		t.Fatal(err)
	}
	item := &block.Item{Content: SubdocContent(g)}
	txn := s.WriteTxn()
	txn.AddedSubdoc(item)
	txn.Commit()
	g.Destroy() // replaces g on the reference
	g1, _ := item.Content.DocHandle.(*Doc)
	if g1 == nil || g1 == g || g.ListenerDrops() != 2 {
		t.Fatalf("setup: fresh %v, drops %d", g1, g.ListenerDrops())
	}
	// A cascade whose registry copy still had g.
	s.destroyChildNested(g, func(fn func()) { fn() })
	if n := g.ListenerDrops(); n != 2 {
		t.Errorf("the replaced handle was destroyed again: %d drops", n)
	}
	if !g1.IsDestroyed() {
		t.Error("the reference's current handle was not destroyed")
	}
}

// The same through the queue: S's lock is held when the cascade with the
// stale copy runs, so the destroy waits; when it runs it finds the
// reference through the replaced handle and destroys the current one.
func TestDestroy_ChildNestedStaleRegistryCopyQueued(t *testing.T) {
	s := NewDocWithOptions(Options{GUID: "S"})
	g := NewDocWithOptions(Options{GUID: "G"})
	if err := s.ClaimSubdoc(g); err != nil {
		t.Fatal(err)
	}
	item := &block.Item{Content: SubdocContent(g)}
	txn := s.WriteTxn()
	txn.AddedSubdoc(item)
	txn.Commit()
	g.Destroy()
	g1, _ := item.Content.DocHandle.(*Doc)
	rt := s.ReadTxn()
	s.destroyChildNested(g, func(fn func()) { fn() })
	if g1.IsDestroyed() {
		t.Fatal("ran while S's lock was held")
	}
	rt.Close()
	if n := g.ListenerDrops(); n != 2 {
		t.Errorf("the replaced handle was destroyed again: %d drops", n)
	}
	if !g1.IsDestroyed() {
		t.Error("the reference's current handle was not destroyed")
	}
}
