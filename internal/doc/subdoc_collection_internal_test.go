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
