package undo

import (
	"slices"
	"testing"

	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
	"github.com/Deln0r/ygo/internal/types"
)

// TestUndoDeletesInsertionsInArrivalOrder: undoing a step that inserted
// structs of several clients collects them client by client in the order
// the clients joined the store, as yjs iterates its insertions (built
// from afterState, a Map in insertion order), not sorted by ID, and
// deletes what it collected from the last one back (popStackItem's
// itemsToDelete loop): reverse arrival order.
func TestUndoDeletesInsertionsInArrivalOrder(t *testing.T) {
	src9 := doc.NewDocWithOptions(doc.Options{ClientID: 9})
	t9 := types.NewText(src9.Branch("t"))
	w := src9.WriteTxn()
	if err := t9.Insert(w, 0, "ab"); err != nil {
		t.Fatal(err)
	}
	w.Commit()
	src3 := doc.NewDocWithOptions(doc.Options{ClientID: 3})
	t3 := types.NewText(src3.Branch("t"))
	if err := encoding.ApplyUpdate(src3, encoding.EncodeStateAsUpdate(src9)); err != nil {
		t.Fatal(err)
	}
	w = src3.WriteTxn()
	if err := t3.Insert(w, 2, "cd"); err != nil {
		t.Fatal(err)
	}
	w.Commit()
	// Both clients in one update; 3's struct follows 9's, so 9 integrates
	// first and joins the receiver's store first.
	merged := encoding.EncodeStateAsUpdate(src3)
	d := doc.NewDocWithOptions(doc.Options{ClientID: 1})
	txt := types.NewText(d.Branch("t"))
	um := NewUndoManager(d, []*block.Branch{txt.Branch()}, Options{
		CaptureTimeout: -1,
		TrackedOrigins: map[any]struct{}{"remote": {}},
	})
	if err := encoding.ApplyUpdateWithOrigin(d, merged, "remote"); err != nil {
		t.Fatal(err)
	}
	if got := d.ReadTxn(); true {
		order := got.Store().ClientOrder()
		got.Close()
		if !slices.Equal(order, []uint64{9, 3}) {
			t.Fatalf("store client order %v, want [9 3]", order)
		}
	}
	var deleted []uint64
	off := d.OnAfterTransaction(func(tm *doc.TransactionMut) {
		for _, id := range tm.DeletedIDs() {
			if len(deleted) == 0 || deleted[len(deleted)-1] != id.Client {
				deleted = append(deleted, id.Client)
			}
		}
	})
	defer off()
	if !um.Undo() {
		t.Fatal("nothing to undo")
	}
	if !slices.Equal(deleted, []uint64{3, 9}) {
		t.Fatalf("undo deleted clients in the order %v, want reverse arrival order [3 9]", deleted)
	}
}
