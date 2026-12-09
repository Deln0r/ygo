package gomobile_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/gomobile"
)

// waitingUpdates are two updates whose content waits: the second item of
// client c (its first is missing), and a deletion of an item of client
// del the receiver never got.
func waitingUpdates(t *testing.T, c, del uint64) [][]byte {
	t.Helper()
	a := ygo.NewDocWithOptions(ygo.Options{ClientID: c})
	arr := ygo.NewArray(a, "items")
	txn := a.WriteTxn()
	arr.Push(txn, "first")
	txn.Commit()
	sv := ygo.EncodeStateVector(a)
	txn = a.WriteTxn()
	arr.Push(txn, "second")
	txn.Commit()
	second, err := ygo.EncodeDiff(a, sv)
	if err != nil {
		t.Fatal(err)
	}
	b := ygo.NewDocWithOptions(ygo.Options{ClientID: del})
	brr := ygo.NewArray(b, "items")
	txn = b.WriteTxn()
	brr.Push(txn, "gone")
	txn.Commit()
	sv = ygo.EncodeStateVector(b)
	txn = b.WriteTxn()
	brr.Delete(txn, 0, 1)
	txn.Commit()
	deletion, err := ygo.EncodeDiff(b, sv)
	if err != nil {
		t.Fatal(err)
	}
	return [][]byte{second, deletion}
}

// TestPending_MatchesTheCore: PendingJSON, PendingUpdate and
// PendingUpdateV2 report what ygo.Pending and its updates report, client
// IDs as decimal strings, one past 2^53 too; an empty document reports
// zero counts, [] and nil.
func TestPending_MatchesTheCore(t *testing.T) {
	empty := gomobile.NewDoc()
	if got := string(empty.PendingJSON()); got != `{"structs":0,"deleteRanges":0,"missingFor":[]}` {
		t.Errorf("empty document: %s", got)
	}
	if empty.PendingUpdate() != nil || empty.PendingUpdateV2() != nil {
		t.Error("empty document: pending updates not nil")
	}
	for _, c := range []uint64{7, 1<<60 + 5} {
		d := gomobile.NewDoc()
		twin := ygo.NewDoc()
		for _, u := range waitingUpdates(t, c, 9) {
			if err := d.ApplyUpdate(u); err != nil {
				t.Fatal(err)
			}
			if err := ygo.ApplyUpdate(twin, u); err != nil {
				t.Fatal(err)
			}
		}
		var got struct {
			Structs      int      `json:"structs"`
			DeleteRanges int      `json:"deleteRanges"`
			MissingFor   []string `json:"missingFor"`
		}
		raw := d.PendingJSON()
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		want := ygo.Pending(twin)
		if got.Structs != want.Structs || got.DeleteRanges != want.DeleteRanges || got.Structs == 0 || got.DeleteRanges == 0 {
			t.Errorf("client %d: %s, core %+v", c, raw, want)
		}
		if len(got.MissingFor) != 1 || got.MissingFor[0] != jsonUint(c) {
			t.Errorf("client %d: missingFor %v, want [%q] (delete ranges add none)", c, got.MissingFor, jsonUint(c))
		}
		if !bytes.Equal(d.PendingUpdate(), ygo.PendingUpdate(twin)) || !bytes.Equal(d.PendingUpdateV2(), ygo.PendingUpdateV2(twin)) {
			t.Errorf("client %d: pending updates differ from the core's", c)
		}
	}
}

func jsonUint(c uint64) string {
	b, _ := json.Marshal(c)
	return string(b)
}
