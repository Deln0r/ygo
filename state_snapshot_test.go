package ygo_test

import (
	"encoding/hex"
	"fmt"
	"maps"
	"sync"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/store"
)

// pinnedUpdates are the updates the tests below emit, as ygo 79c15a1
// wrote them (before the state vector snapshots): the bytes, not only
// what they decode to.
var pinnedUpdates = map[string]string{
	"follow-up same client v1[0]":  "010107000401017405666972737400",
	"follow-up same client v2[0]":  "0000024700000100030400440e0a7466697273746c6174650105040101000001020000",
	"follow-up same client v1[1]":  "01010705440700046c61746500",
	"follow-up same client v2[1]":  "0000024700000100014406046c6174650400000001010500",
	"follow-up other client v1[0]": "01010200040101740672656d6f746500",
	"follow-up other client v2[0]": "00000307420000010003440004100c6c6f63616c7472656d6f746505010601010000020100010000",
	"follow-up other client v1[1]": "01010700440200056c6f63616c00",
	"follow-up other client v2[1]": "0000020702000100014407056c6f63616c0500000001010000",
	"pending release v1[0]":        "02010200c4010001010158020100040101740161840100016200",
	"pending release v2[0]":        "000003024102020100010205c400040084070458746162410201010000020100020000",
	"pending release v1[1]":        "00020201000101010002",
	"pending release v2[1]":        "000000000000010000000000020201000001010001",
}

func pinUpdate(t *testing.T, name string, got []byte) {
	t.Helper()
	if want, ok := pinnedUpdates[name]; !ok || hex.EncodeToString(got) != want {
		t.Errorf("%s = %q, pinned %q", name, hex.EncodeToString(got), want)
	}
}

func snapText(t *testing.T, update []byte, v2 bool) string {
	t.Helper()
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 99})
	txt := ygo.NewText(d, "t")
	var err error
	if v2 {
		err = ygo.ApplyUpdateV2(d, update)
	} else {
		err = ygo.ApplyUpdate(d, update)
	}
	if err != nil {
		t.Fatal(err)
	}
	return txt.String()
}

// TestStateMapsAfterLaterTransactions: BeforeState and AfterState read
// after later transactions still list the clocks at the transaction's
// start and Commit, AfterState is nil before Commit, and a write into
// either map reaches neither the store nor the next transaction.
func TestStateMapsAfterLaterTransactions(t *testing.T) {
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
	txt := ygo.NewText(d, "t")
	remote := ygo.NewDocWithOptions(ygo.Options{ClientID: 2})
	rt := ygo.NewText(remote, "t")
	w := remote.WriteTxn()
	if err := rt.Insert(w, 0, "zz"); err != nil {
		t.Fatal(err)
	}
	w.Commit()

	txn := d.WriteTxn()
	if txn.AfterState() != nil {
		t.Fatalf("AfterState before Commit = %v, want nil", txn.AfterState())
	}
	if err := txt.Insert(txn, 0, "abc"); err != nil {
		t.Fatal(err)
	}
	if txn.AfterState() != nil {
		t.Fatal("AfterState before Commit was built")
	}
	txn.Commit()
	if err := ygo.ApplyUpdate(d, ygo.EncodeStateAsUpdate(remote)); err != nil {
		t.Fatal(err)
	}
	next := d.WriteTxn()
	if err := txt.Insert(next, 0, "x"); err != nil {
		t.Fatal(err)
	}
	next.Commit()

	if got := txn.BeforeState(); !maps.Equal(got, store.StateVector{}) {
		t.Fatalf("BeforeState = %v, want empty", got)
	}
	if got, want := txn.AfterState(), (store.StateVector{1: 3}); !maps.Equal(got, want) {
		t.Fatalf("AfterState = %v, want %v", got, want)
	}
	if got, want := next.BeforeState(), (store.StateVector{1: 3, 2: 2}); !maps.Equal(got, want) {
		t.Fatalf("next BeforeState = %v, want %v", got, want)
	}
	// The same map on every call, and the caller's writes stay in it.
	next.AfterState()[1] = 1000
	if got := next.AfterState()[1]; got != 1000 {
		t.Fatalf("AfterState is not one map per transaction: %d", got)
	}
	last := d.WriteTxn()
	if got, want := last.BeforeState(), (store.StateVector{1: 4, 2: 2}); !maps.Equal(got, want) {
		t.Fatalf("a write into an earlier AfterState reached the next BeforeState: %v, want %v", got, want)
	}
	if err := txt.Insert(last, 0, "y"); err != nil {
		t.Fatal(err)
	}
	last.Commit()
	if got := ygo.EncodeStateVector(d); len(got) == 0 {
		t.Fatal("empty state vector")
	}
	if got := txt.String(); got != "yxabczz" && got != "yxzzabc" {
		t.Fatalf("text = %q", got)
	}
}

// TestStateMapsConcurrentReaders: goroutines reading the maps of one
// committed transaction agree on one map each (run under -race).
func TestStateMapsConcurrentReaders(t *testing.T) {
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
	txt := ygo.NewText(d, "t")
	txn := d.WriteTxn()
	if err := txt.Insert(txn, 0, "abc"); err != nil {
		t.Fatal(err)
	}
	txn.Commit()
	var wg sync.WaitGroup
	got := make([]store.StateVector, 16)
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				got[i] = txn.AfterState()
			} else {
				got[i] = txn.BeforeState()
			}
		}(i)
	}
	wg.Wait()
	for i := range got {
		want := store.StateVector{1: 3}
		if i%2 == 1 {
			want = store.StateVector{}
		}
		if !maps.Equal(got[i], want) {
			t.Fatalf("reader %d: %v, want %v", i, got[i], want)
		}
	}
	got[0][5] = 5
	if txn.AfterState()[5] != 5 {
		t.Fatal("concurrent first calls built more than one AfterState map")
	}
}

// TestTransactionUpdateReadsLiveClocks: a transaction's updates are
// encoded from the clocks the store has when each is encoded, as yjs
// encodes from the store: a follow-up that inserts from the V1 handler
// (before the V2 update is encoded) shows in the V2 update of the
// transaction and not in its V1 one. The transaction's own state maps
// keep their start and Commit.
func TestTransactionUpdateReadsLiveClocks(t *testing.T) {
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 7})
	txt := ygo.NewText(d, "t")
	var root *doc.TransactionMut
	offA := d.OnAfterTransaction(func(tm *doc.TransactionMut) {
		if doc.Opener(tm) == nil && root == nil {
			root = tm
		}
	})
	defer offA()
	var v1, v2 [][]byte
	opened := false
	offV1 := d.OnUpdate(func(u []byte, _ any) {
		v1 = append(v1, append([]byte(nil), u...))
		if opened || root == nil {
			return
		}
		opened = true
		if f := doc.OpenFollowUp(root); f != nil {
			if err := txt.Insert(f, 0, "late"); err != nil {
				t.Error(err)
			}
		}
	})
	defer offV1()
	offV2 := d.OnUpdateV2(func(u []byte, _ any) { v2 = append(v2, append([]byte(nil), u...)) })
	defer offV2()

	txn := d.WriteTxn()
	if err := txt.Insert(txn, 0, "first"); err != nil {
		t.Fatal(err)
	}
	txn.Commit()
	if !opened || len(v1) != 2 || len(v2) != 2 {
		t.Fatalf("opened %v, %d V1 and %d V2 updates, want a follow-up and two of each", opened, len(v1), len(v2))
	}
	for i := range v1 {
		pinUpdate(t, fmt.Sprintf("follow-up same client v1[%d]", i), v1[i])
		pinUpdate(t, fmt.Sprintf("follow-up same client v2[%d]", i), v2[i])
	}
	if got := snapText(t, v1[0], false); got != "first" {
		t.Fatalf("the transaction's V1 update holds %q, want %q", got, "first")
	}
	if got := snapText(t, v2[0], true); got != "latefirst" {
		t.Fatalf("the transaction's V2 update holds %q, want %q (the follow-up inserted before it was encoded)", got, "latefirst")
	}
	if got, want := root.BeforeState(), (store.StateVector{}); !maps.Equal(got, want) {
		t.Fatalf("BeforeState = %v, want %v", got, want)
	}
	if got, want := root.AfterState(), (store.StateVector{7: 5}); !maps.Equal(got, want) {
		t.Fatalf("AfterState = %v, want %v (frozen at Commit, before the follow-up)", got, want)
	}
	if got := txt.String(); got != "latefirst" {
		t.Fatalf("text = %q", got)
	}
}

// TestTransactionUpdateReadsLiveClients: as above, with the follow-up
// writing under another client than the transaction: a remote update's
// transaction, whose V1 handler inserts locally. The V2 update of the
// remote transaction holds the local insert too (the clients whose clock
// moved when it is encoded, not at its Commit).
func TestTransactionUpdateReadsLiveClients(t *testing.T) {
	src := ygo.NewDocWithOptions(ygo.Options{ClientID: 2})
	st := ygo.NewText(src, "t")
	w := src.WriteTxn()
	if err := st.Insert(w, 0, "remote"); err != nil {
		t.Fatal(err)
	}
	w.Commit()

	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 7})
	txt := ygo.NewText(d, "t")
	var root *doc.TransactionMut
	offA := d.OnAfterTransaction(func(tm *doc.TransactionMut) {
		if doc.Opener(tm) == nil && root == nil {
			root = tm
		}
	})
	defer offA()
	var v1, v2 [][]byte
	opened := false
	offV1 := d.OnUpdate(func(u []byte, _ any) {
		v1 = append(v1, append([]byte(nil), u...))
		if opened || root == nil {
			return
		}
		opened = true
		if f := doc.OpenFollowUp(root); f != nil {
			if err := txt.Insert(f, 0, "local"); err != nil {
				t.Error(err)
			}
		}
	})
	defer offV1()
	offV2 := d.OnUpdateV2(func(u []byte, _ any) { v2 = append(v2, append([]byte(nil), u...)) })
	defer offV2()
	if err := ygo.ApplyUpdate(d, ygo.EncodeStateAsUpdate(src)); err != nil {
		t.Fatal(err)
	}
	if !opened || len(v1) != 2 || len(v2) != 2 {
		t.Fatalf("opened %v, %d V1 and %d V2 updates", opened, len(v1), len(v2))
	}
	for i := range v1 {
		pinUpdate(t, fmt.Sprintf("follow-up other client v1[%d]", i), v1[i])
		pinUpdate(t, fmt.Sprintf("follow-up other client v2[%d]", i), v2[i])
	}
	if got := snapText(t, v1[0], false); got != "remote" {
		t.Fatalf("the remote transaction's V1 update holds %q, want %q", got, "remote")
	}
	if got := snapText(t, v2[0], true); got != "localremote" {
		t.Fatalf("the remote transaction's V2 update holds %q, want %q", got, "localremote")
	}
	if got, want := root.AfterState(), (store.StateVector{2: 6}); !maps.Equal(got, want) {
		t.Fatalf("AfterState = %v, want %v", got, want)
	}
}

// TestUpdateOfPendingRelease: an update that releases one waiting for it
// is emitted with both clients' structs, and a delete-only transaction
// with no structs.
func TestUpdateOfPendingRelease(t *testing.T) {
	a := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
	at := ygo.NewText(a, "t")
	w := a.WriteTxn()
	if err := at.Insert(w, 0, "ab"); err != nil {
		t.Fatal(err)
	}
	w.Commit()
	first := ygo.EncodeStateAsUpdate(a)
	b := ygo.NewDocWithOptions(ygo.Options{ClientID: 2})
	if err := ygo.ApplyUpdate(b, first); err != nil {
		t.Fatal(err)
	}
	bt := ygo.NewText(b, "t")
	w = b.WriteTxn()
	if err := bt.Insert(w, 1, "X"); err != nil {
		t.Fatal(err)
	}
	w.Commit()

	r := ygo.NewDocWithOptions(ygo.Options{ClientID: 3})
	rt := ygo.NewText(r, "t")
	var v1, v2 [][]byte
	off1 := r.OnUpdate(func(u []byte, _ any) { v1 = append(v1, append([]byte(nil), u...)) })
	off2 := r.OnUpdateV2(func(u []byte, _ any) { v2 = append(v2, append([]byte(nil), u...)) })
	defer off1()
	defer off2()
	// Client 2's struct alone waits: apply an update holding only it.
	diff, err := ygo.EncodeDiff(b, ygo.EncodeStateVector(a))
	if err != nil {
		t.Fatal(err)
	}
	if err := ygo.ApplyUpdate(r, diff); err != nil {
		t.Fatal(err)
	}
	if rt.String() != "" || len(v1) != 0 {
		t.Fatalf("the waiting update integrated: %q, %d updates", rt.String(), len(v1))
	}
	if err := ygo.ApplyUpdate(r, first); err != nil {
		t.Fatal(err)
	}
	if rt.String() != "aXb" || len(v1) != 1 || len(v2) != 1 {
		t.Fatalf("after the release: %q, %d V1 / %d V2 updates", rt.String(), len(v1), len(v2))
	}
	if got := snapText(t, v1[0], false); got != "aXb" {
		t.Fatalf("the releasing transaction's V1 update holds %q, want both clients' structs", got)
	}
	if got := snapText(t, v2[0], true); got != "aXb" {
		t.Fatalf("the releasing transaction's V2 update holds %q", got)
	}

	w = r.WriteTxn()
	if err := rt.Delete(w, 0, 3); err != nil {
		t.Fatal(err)
	}
	w.Commit()
	if len(v1) != 2 || len(v2) != 2 {
		t.Fatalf("a delete-only transaction emitted %d / %d updates", len(v1)-1, len(v2)-1)
	}
	for i := range v1 {
		pinUpdate(t, fmt.Sprintf("pending release v1[%d]", i), v1[i])
		pinUpdate(t, fmt.Sprintf("pending release v2[%d]", i), v2[i])
	}
	replica := ygo.NewDocWithOptions(ygo.Options{ClientID: 5})
	rep := ygo.NewText(replica, "t")
	for _, u := range v1 {
		if err := ygo.ApplyUpdate(replica, u); err != nil {
			t.Fatal(err)
		}
	}
	if rep.String() != "" {
		t.Fatalf("replica after the delete-only update: %q", rep.String())
	}
}
