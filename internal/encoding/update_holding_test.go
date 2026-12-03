package encoding

import (
	"testing"

	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/types"
)

// TestApplyUpdateHolding_AcquisitionPanicIsNotHeld: a panic while the
// transaction opens (queued work) is not held for after the forwarding: it
// goes on out of ApplyUpdateHolding, and the document took nothing, so a
// server never forwards an update its document did not take.
func TestApplyUpdateHolding_AcquisitionPanicIsNotHeld(t *testing.T) {
	src := doc.NewDocWithOptions(doc.Options{ClientID: 1})
	txt := types.NewText(src.Branch("t"))
	txn := src.WriteTxn()
	_ = txt.Insert(txn, 0, "hi")
	txn.Commit()
	update := EncodeStateAsUpdate(src)

	d := doc.NewDoc()
	doc.QueueUnderLock(d, func(*doc.TransactionMut) { panic("queued") })
	var held bool
	got := func() (v any) {
		defer func() { v = recover() }()
		rethrow, err := ApplyUpdateHolding(d, update, nil)
		held = err == nil && rethrow != nil
		return nil
	}()
	if got != "queued" || held {
		t.Fatalf("recovered %v, returned %v: the acquisition panic was held", got, held)
	}
	r := d.ReadTxn()
	sv := r.Store().GetStateVector()
	r.Close()
	if len(sv) != 0 {
		t.Fatalf("the document took the update: %v", sv)
	}
}
