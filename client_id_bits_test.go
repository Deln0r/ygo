package ygo_test

import (
	"fmt"
	"testing"

	"github.com/Deln0r/ygo"
)

// TestClientIDBits_Width: random client IDs stay below 2^width, and the
// wider widths reach past 2^32 (2000 draws all below 2^32 at 40 bits has a
// chance of 2^-16000).
func TestClientIDBits_Width(t *testing.T) {
	for _, bits := range []int{0, 32, 40, 53} {
		t.Run(fmt.Sprint(bits), func(t *testing.T) {
			width := bits
			if width == 0 {
				width = 32
			}
			above32 := false
			for i := 0; i < 2000; i++ {
				d := ygo.NewDocWithOptions(ygo.Options{ClientIDBits: bits})
				id := d.ClientID()
				if id == 0 || id >= 1<<width {
					t.Fatalf("client ID %d outside [1, 2^%d)", id, width)
				}
				above32 = above32 || id >= 1<<32
				if got := d.ClientIDBits(); got != width {
					t.Fatalf("ClientIDBits() = %d, want %d", got, width)
				}
			}
			if above32 != (width > 32) {
				t.Errorf("an ID at or above 2^32: %v, want %v", above32, width > 32)
			}
		})
	}
}

// TestClientIDBits_Rejected: a width outside 0 and 32..53 panics, with an
// explicit ClientID too (the width is used after a collision).
func TestClientIDBits_Rejected(t *testing.T) {
	for _, bits := range []int{-1, 1, 31, 54, 64} {
		for _, id := range []uint64{0, 5} {
			t.Run(fmt.Sprintf("%d/id=%d", bits, id), func(t *testing.T) {
				defer func() {
					if recover() == nil {
						t.Errorf("NewDocWithOptions(ClientIDBits: %d) did not panic", bits)
					}
				}()
				ygo.NewDocWithOptions(ygo.Options{ClientID: id, ClientIDBits: bits})
			})
		}
	}
}

// TestClientIDBits_ExplicitIDWins: an explicit ClientID is kept; the width
// is stored for later draws.
func TestClientIDBits_ExplicitIDWins(t *testing.T) {
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 5, ClientIDBits: 53})
	if d.ClientID() != 5 || d.ClientIDBits() != 53 {
		t.Fatalf("ClientID %d, bits %d; want 5, 53", d.ClientID(), d.ClientIDBits())
	}
}

// TestClientIDBits_KeptAfterCollision: when an update advances the
// document's own client ID, the new ID is drawn with the document's width.
// 30 collisions all below 2^32 at 53 bits has a chance of 2^-630.
func TestClientIDBits_KeptAfterCollision(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit=%v", explicit), func(t *testing.T) {
			opts := ygo.Options{ClientIDBits: 53}
			if explicit {
				opts.ClientID = 7
			}
			d := ygo.NewDocWithOptions(opts)
			above32 := false
			for i := 0; i < 30; i++ {
				old := d.ClientID()
				// Another writer with the same ID, ahead of d's clock.
				peer := ygo.NewDocWithOptions(ygo.Options{ClientID: old})
				txn := peer.WriteTxn()
				ygo.MapIn(txn, "m").Set(txn, fmt.Sprint("k", i), int64(i))
				ygo.MapIn(txn, "m").Set(txn, fmt.Sprint("j", i), int64(i))
				txn.Commit()
				if err := ygo.ApplyUpdate(d, ygo.EncodeStateAsUpdate(peer)); err != nil {
					t.Fatal(err)
				}
				id := d.ClientID()
				if id == old {
					t.Fatalf("collision %d: client ID %d kept", i, id)
				}
				if id >= 1<<53 {
					t.Fatalf("collision %d: client ID %d at or above 2^53", i, id)
				}
				above32 = above32 || id >= 1<<32
			}
			if !above32 {
				t.Error("30 IDs drawn after collisions, none at or above 2^32: the width was not kept")
			}
		})
	}
}

// TestClientIDBits_Subdocuments: subdocuments a document creates or
// receives draw with its width.
func TestClientIDBits_Subdocuments(t *testing.T) {
	d := ygo.NewDocWithOptions(ygo.Options{ClientIDBits: 53})
	txn := d.WriteTxn()
	sub := ygo.MapIn(txn, "m").SetDoc(txn, "s")
	sub2 := ygo.MapIn(txn, "m").SetDocWithOptions(txn, "t", true)
	txn.Commit()
	for name, s := range map[string]*ygo.Doc{"SetDoc": sub, "SetDocWithOptions": sub2, "Subdoc": d.Subdoc("received-guid")} {
		if got := s.ClientIDBits(); got != 53 {
			t.Errorf("%s: ClientIDBits() = %d, want 53", name, got)
		}
	}
	plain := ygo.NewDoc()
	if got := plain.Subdoc("g").ClientIDBits(); got != 32 {
		t.Errorf("default document's subdocument: ClientIDBits() = %d, want 32", got)
	}
}
