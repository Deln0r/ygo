package ygo_test

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/Deln0r/ygo"
)

// pendingExpect is yjs's pending buffer as ygo reports it
// (testdata/gen/pending-of.mjs): mergeUpdatesV2 of an empty update, the
// pending structs and the pending delete set, V1 and V2, its non-Skip
// structs and delete ranges, and the clients pendingStructs.missing waits on.
type pendingExpect struct {
	V1           string   `json:"v1"`
	V2           string   `json:"v2"`
	Structs      int      `json:"structs"`
	DeleteRanges int      `json:"deleteRanges"`
	MissingFor   []uint64 `json:"missingFor"`
}

func checkPending(t *testing.T, d *ygo.Doc, want *pendingExpect) {
	t.Helper()
	if want == nil {
		t.Fatal("fixture without a pending record")
	}
	if got := hex.EncodeToString(ygo.PendingUpdate(d)); got != want.V1 {
		t.Errorf("PendingUpdate\n got %s\nwant %s", got, want.V1)
	}
	if got := hex.EncodeToString(ygo.PendingUpdateV2(d)); got != want.V2 {
		t.Errorf("PendingUpdateV2\n got %s\nwant %s", got, want.V2)
	}
	st := ygo.Pending(d)
	if st.Structs != want.Structs || st.DeleteRanges != want.DeleteRanges {
		t.Errorf("Pending: %d structs, %d delete ranges; want %d, %d", st.Structs, st.DeleteRanges, want.Structs, want.DeleteRanges)
	}
	wantMissing := want.MissingFor
	if len(wantMissing) == 0 {
		wantMissing = nil
	}
	if !slices.Equal(st.MissingFor, wantMissing) {
		t.Errorf("Pending.MissingFor %v, want %v", st.MissingFor, wantMissing)
	}
}

// TestPendingUpdate_Fixtures: after the updates of every pending state and
// pending merge scenario (V1, and V2 for the merge ones), PendingUpdate,
// PendingUpdateV2 and Pending give what yjs holds in pendingStructs and
// pendingDs, merged as yjs merges updates.
func TestPendingUpdate_Fixtures(t *testing.T) {
	read := func(path string) []pendingMergeScenario {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var f struct {
			Scenarios []pendingMergeScenario `json:"scenarios"`
		}
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatal(err)
		}
		return f.Scenarios
	}
	n := 0
	for _, path := range []string{"testdata/pending-state-fixtures.json", "testdata/pending-merge-fixtures.json"} {
		for _, s := range read(path) {
			formats := []string{"V1"}
			if len(s.UpdatesV2) > 0 {
				formats = append(formats, "V2")
			}
			for _, format := range formats {
				n++
				t.Run(s.Name+"/"+format, func(t *testing.T) {
					d := ygo.NewDocWithOptions(ygo.Options{ClientID: 99, DisableGC: !s.GC})
					for i := range s.Updates {
						var err error
						if format == "V2" {
							err = ygo.ApplyUpdateV2(d, mustHex(t, s.UpdatesV2[i]))
						} else {
							err = ygo.ApplyUpdate(d, mustHex(t, s.Updates[i]))
						}
						if err != nil {
							t.Fatal(err)
						}
					}
					checkPending(t, d, s.Pending)
				})
			}
		}
	}
	if n < 150 {
		t.Fatalf("checked %d replays, want at least 150", n)
	}
}

// TestPendingUpdate_Empty: nothing waits, nothing is reported.
func TestPendingUpdate_Empty(t *testing.T) {
	d := ygo.NewDoc()
	txn := d.WriteTxn()
	ygo.ArrayIn(txn, "a").Push(txn, 1)
	txn.Commit()
	if u := ygo.PendingUpdate(d); u != nil {
		t.Errorf("PendingUpdate = %x, want nil", u)
	}
	if u := ygo.PendingUpdateV2(d); u != nil {
		t.Errorf("PendingUpdateV2 = %x, want nil", u)
	}
	if st := ygo.Pending(d); st.Structs != 0 || st.DeleteRanges != 0 || st.MissingFor != nil {
		t.Errorf("Pending = %+v, want the zero value", st)
	}
}

// TestPendingUpdate_ReplaysTheQueue: a document given the state without
// the queue, then PendingUpdate, holds the same queue; the missing update
// drains both to the same state. The exported update holds only the queue:
// what the document integrated (other clients' content and deletes) stays
// out.
func TestPendingUpdate_ReplaysTheQueue(t *testing.T) {
	src := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
	other := ygo.NewDocWithOptions(ygo.Options{ClientID: 2})
	edit := func(d *ygo.Doc, fn func(*ygo.TransactionMut)) []byte {
		sv := ygo.EncodeStateVector(d)
		txn := d.WriteTxn()
		fn(txn)
		txn.Commit()
		u, err := ygo.EncodeDiff(d, sv)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	u1 := edit(src, func(txn *ygo.TransactionMut) { ygo.ArrayIn(txn, "a").Push(txn, "a", "b") })
	u2 := edit(src, func(txn *ygo.TransactionMut) { ygo.ArrayIn(txn, "a").Push(txn, "c") })
	u3 := edit(src, func(txn *ygo.TransactionMut) { ygo.ArrayIn(txn, "a").Push(txn, "d") })
	o1 := edit(other, func(txn *ygo.TransactionMut) { ygo.MapIn(txn, "m").Set(txn, "x", 1) })
	o2 := edit(other, func(txn *ygo.TransactionMut) { ygo.MapIn(txn, "m").Delete(txn, "x") })

	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 3})
	for _, u := range [][]byte{u1, o1, o2, u3} {
		if err := ygo.ApplyUpdate(d, u); err != nil {
			t.Fatal(err)
		}
	}
	if !ygo.HasPending(d) {
		t.Fatal("u3 does not wait")
	}
	pending := ygo.PendingUpdate(d)
	if st := ygo.Pending(d); st.Structs != 1 || st.DeleteRanges != 0 || !slices.Equal(st.MissingFor, []uint64{1}) {
		t.Errorf("Pending = %+v, want one struct waiting on client 1", st)
	}

	// The baseline: d's state without the queue.
	base := ygo.NewDocWithOptions(ygo.Options{ClientID: 4})
	for _, u := range [][]byte{u1, o1, o2} {
		if err := ygo.ApplyUpdate(base, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := ygo.ApplyUpdate(base, pending); err != nil {
		t.Fatal(err)
	}
	if got := ygo.PendingUpdate(base); hex.EncodeToString(got) != hex.EncodeToString(pending) {
		t.Errorf("replayed queue\n got %x\nwant %x", got, pending)
	}
	for _, x := range []*ygo.Doc{d, base} {
		if err := ygo.ApplyUpdate(x, u2); err != nil {
			t.Fatal(err)
		}
		if ygo.HasPending(x) {
			t.Error("the queue did not drain")
		}
	}
	values := func(x *ygo.Doc) string {
		txn := x.WriteTxn()
		defer txn.Commit()
		a := ygo.ArrayIn(txn, "a")
		out := ""
		for i := uint64(0); i < a.Len(); i++ {
			out += fmt.Sprint(a.Get(i), ",")
		}
		return out
	}
	if got, want := values(d), values(base); got != want || got != "a,b,c,d," {
		t.Errorf("after the missing update: %q and %q, want a,b,c,d,", got, want)
	}
}

// TestPending_ConcurrentWithApply: the accessors read under the document's
// read lock, two readers at once, while another goroutine applies updates
// (run with -race).
func TestPending_ConcurrentWithApply(t *testing.T) {
	src := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
	var updates [][]byte
	src.OnUpdate(func(u []byte, _ any) { updates = append(updates, append([]byte(nil), u...)) })
	for i := 0; i < 200; i++ {
		txn := src.WriteTxn()
		ygo.ArrayIn(txn, "a").Push(txn, int64(i))
		txn.Commit()
	}
	d := ygo.NewDoc()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Every other update first, so the queue grows and drains.
		for i := len(updates) - 1; i >= 0; i -= 2 {
			_ = ygo.ApplyUpdate(d, updates[i])
		}
		for i := len(updates) - 2; i >= 0; i -= 2 {
			_ = ygo.ApplyUpdate(d, updates[i])
		}
	}()
	// Two readers at once, besides the writer.
	for r := 0; r < 2; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				_ = ygo.Pending(d)
				_ = ygo.PendingUpdate(d)
				_ = ygo.PendingUpdateV2(d)
			}
		}()
	}
	wg.Wait()
	if ygo.HasPending(d) || ygo.PendingUpdate(d) != nil {
		t.Error("the queue did not drain")
	}
}

// TestPendingUpdate_CyclicHistoryBoundary pins where PendingUpdate stops
// matching yjs: an update no yjs writer produces, whose items wait on each
// other across clients. yjs's integrateStack drops one item and keeps two
// (pendingOf: {"v1":"020102018401000143010100840200014100","structs":2}),
// ygo keeps all three (docs/tech-debt.md, "Cuts at a known block's
// references", and "What a document cannot integrate yet").
func TestPendingUpdate_CyclicHistoryBoundary(t *testing.T) {
	in := "0202020084010001428401000143010100840200014100"
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 99})
	if err := ygo.ApplyUpdate(d, mustHex(t, in)); err != nil {
		t.Fatal(err)
	}
	st := ygo.Pending(d)
	if st.Structs != 3 || !slices.Equal(st.MissingFor, []uint64{2}) {
		t.Errorf("Pending = %+v, want 3 structs waiting on client 2 (yjs keeps 2)", st)
	}
	if got := hex.EncodeToString(ygo.PendingUpdate(d)); got != in {
		t.Errorf("PendingUpdate = %s, want the input %s", got, in)
	}
}
