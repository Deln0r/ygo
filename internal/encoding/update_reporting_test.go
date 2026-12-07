package encoding

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math/rand"
	"testing"

	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/types"
)

// reportHex decodes a hex update of the test.
func reportHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// report applies u to d and returns what ApplyUpdateReporting said.
func report(t *testing.T, d *doc.Doc, u []byte) Applied {
	t.Helper()
	a, rethrow, err := ApplyUpdateReporting(d, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	rethrow()
	return a
}

// edits makes n transactions on a client's "items" array and returns the
// update of each (what Doc.OnUpdate reports).
func edits(clientID uint64, n int) (*doc.Doc, [][]byte) {
	d := doc.NewDocWithOptions(doc.Options{ClientID: clientID})
	var out [][]byte
	d.OnUpdate(func(u []byte, _ any) { out = append(out, append([]byte(nil), u...)) })
	arr := types.NewArray(d.Branch("items"))
	for i := 0; i < n; i++ {
		txn := d.WriteTxn()
		arr.Push(txn, fmt.Sprintf("%d-%d", clientID, i))
		txn.Commit()
	}
	return d, out
}

// stateOf is the document as one update, the pending buffer included.
func stateOf(d *doc.Doc) []byte { return EncodeStateAsUpdateWithPending(d) }

// wantForward checks what goes on for the applied update raw.
func wantForward(t *testing.T, name string, a Applied, raw []byte, want ...[]byte) {
	t.Helper()
	got := a.Forward(raw)
	if len(got) != len(want) {
		t.Fatalf("%s: %d updates go on, want %d (%+v)", name, len(got), len(want), a)
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("%s: update %d\n got  %x\n want %x", name, i, got[i], want[i])
		}
	}
}

// TestApplyUpdateReporting_NewKnownPartly: an update the document has none
// of goes on as given, without the transaction's update being encoded; one
// it holds goes nowhere; one it holds in part goes on as the transaction's
// update, the bytes Doc.OnUpdate reports.
func TestApplyUpdateReporting_NewKnownPartly(t *testing.T) {
	src, ups := edits(1, 3)
	d := doc.NewDoc()
	var events [][]byte
	d.OnUpdate(func(u []byte, _ any) { events = append(events, append([]byte(nil), u...)) })

	a := report(t, d, ups[0])
	if !a.AsGiven || a.Update != nil || a.Released || len(a.FollowUps) != 0 {
		t.Fatalf("a new update: %+v, want as given and nothing encoded", a)
	}
	wantForward(t, "new", a, ups[0], ups[0])

	a = report(t, d, ups[0])
	if a.AsGiven || a.Update != nil {
		t.Fatalf("the same update again: %+v, want nothing", a)
	}
	wantForward(t, "known", a, ups[0])

	a = report(t, d, []byte{0, 0})
	wantForward(t, "empty", a, []byte{0, 0})

	// The whole state: one item known, two new.
	whole := EncodeStateAsUpdate(src)
	events = nil
	a = report(t, d, whole)
	if a.AsGiven || a.Update == nil {
		t.Fatalf("a partly known update: %+v, want the transaction's update", a)
	}
	if len(events) != 1 || !bytes.Equal(events[0], a.Update) {
		t.Fatalf("the reported update is not the OnUpdate bytes:\n got  %x\n want %x", a.Update, events)
	}
	if bytes.Equal(a.Update, whole) {
		t.Fatal("the transaction's update is the received bytes: the known item went on")
	}
	wantForward(t, "partly known", a, whole, a.Update)
	// A peer that had the first update needs only what went on.
	peer := doc.NewDoc()
	for _, u := range [][]byte{ups[0], a.Update} {
		if err := ApplyUpdate(peer, u); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(stateOf(peer), stateOf(d)) {
		t.Fatal("the peer differs from the document")
	}
}

// TestApplyUpdateReporting_DeleteSets: a delete set the document already
// applied goes nowhere, also next to a new struct (a connecting client's
// SyncStep2 carries its whole delete set); a new deletion goes on as given.
func TestApplyUpdateReporting_DeleteSets(t *testing.T) {
	src := doc.NewDocWithOptions(doc.Options{ClientID: 1})
	arr := types.NewArray(src.Branch("items"))
	txn := src.WriteTxn()
	arr.Push(txn, "a", "b", "c")
	txn.Commit()
	d := doc.NewDoc()
	report(t, d, EncodeStateAsUpdate(src))

	var del []byte
	off := src.OnUpdate(func(u []byte, _ any) { del = append([]byte(nil), u...) })
	txn = src.WriteTxn()
	arr.Delete(txn, 1, 1)
	txn.Commit()
	off()

	a := report(t, d, del)
	if !a.AsGiven || a.Update != nil {
		t.Fatalf("a new deletion: %+v, want as given", a)
	}
	a = report(t, d, del)
	wantForward(t, "known deletion", a, del)

	// What a client that has the document sends as SyncStep2: no structs,
	// its whole delete set.
	sv := func() []byte {
		r := d.ReadTxn()
		defer r.Close()
		return EncodeStateVector(r.Store().GetStateVector(), nil)
	}()
	remote, _, err := DecodeStateVector(sv)
	if err != nil {
		t.Fatal(err)
	}
	r := src.ReadTxn()
	step2 := EncodeDiff(src, r, remote)
	r.Close()
	a = report(t, d, step2)
	wantForward(t, "SyncStep2 of a known delete set", a, step2)

	// The same with one new struct: only the struct goes on.
	var ins []byte
	off = src.OnUpdate(func(u []byte, _ any) { ins = append([]byte(nil), u...) })
	txn = src.WriteTxn()
	arr.Push(txn, "d")
	txn.Commit()
	off()
	r = src.ReadTxn()
	step2 = EncodeDiff(src, r, remote)
	r.Close()
	a = report(t, d, step2)
	if a.AsGiven || !bytes.Equal(a.Update, ins) {
		t.Fatalf("a known delete set and a new struct: %+v\n want the struct alone %x", a, ins)
	}
}

// TestApplyUpdateReporting_DeleteRangeHeldInPart: one delete range that
// covers an item the document deleted already and one it did not. The
// range says more than it changes, so the transaction's update goes on:
// the new deletion alone.
func TestApplyUpdateReporting_DeleteRangeHeldInPart(t *testing.T) {
	src := doc.NewDocWithOptions(doc.Options{ClientID: 1})
	arr := types.NewArray(src.Branch("items"))
	txn := src.WriteTxn()
	arr.Push(txn, "a", "b")
	txn.Commit()
	base := EncodeStateAsUpdate(src)
	other := doc.NewDocWithOptions(doc.Options{ClientID: 9})
	if err := ApplyUpdate(other, base); err != nil {
		t.Fatal(err)
	}
	capture := func(d *doc.Doc, edit func(*doc.TransactionMut)) []byte {
		var u []byte
		off := d.OnUpdate(func(b []byte, _ any) { u = append([]byte(nil), b...) })
		defer off()
		txn := d.WriteTxn()
		edit(txn)
		txn.Commit()
		return u
	}
	delA := capture(src, func(txn *doc.TransactionMut) { arr.Delete(txn, 0, 1) })
	otherArr := types.NewArray(other.Branch("items"))
	delBoth := capture(other, func(txn *doc.TransactionMut) { otherArr.Delete(txn, 0, 2) })

	d := doc.NewDoc()
	report(t, d, base)
	report(t, d, delA)
	var events [][]byte
	d.OnUpdate(func(u []byte, _ any) { events = append(events, append([]byte(nil), u...)) })
	a := report(t, d, delBoth)
	if a.AsGiven || a.Update == nil {
		t.Fatalf("a delete range held in part: %+v, want the transaction's update", a)
	}
	if len(events) != 1 || !bytes.Equal(events[0], a.Update) || bytes.Equal(a.Update, delBoth) {
		t.Fatalf("went on %x, events %x, received %x: want the new deletion alone", a.Update, events, delBoth)
	}
	peer := doc.NewDoc()
	for _, u := range [][]byte{base, delA, a.Update} {
		if err := ApplyUpdate(peer, u); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(stateOf(peer), stateOf(d)) {
		t.Fatal("the peer differs from the document")
	}
}

// TestApplyUpdateReporting_Parked: an update that waits for content the
// document lacks goes on as given (no transaction's update carries what is
// parked), also when it comes again; the update that releases it goes on as
// the transaction's update, which holds both.
func TestApplyUpdateReporting_Parked(t *testing.T) {
	_, ups := edits(1, 3)
	d := doc.NewDoc()
	a := report(t, d, ups[1])
	if !a.AsGiven || a.Update != nil {
		t.Fatalf("a parked update: %+v, want as given", a)
	}
	a = report(t, d, ups[1])
	if !a.AsGiven {
		t.Fatalf("a parked update again: %+v, want as given (it is not known to be held)", a)
	}
	var events [][]byte
	d.OnUpdate(func(u []byte, _ any) { events = append(events, append([]byte(nil), u...)) })
	a = report(t, d, ups[0])
	if a.AsGiven || !a.Released || a.Update == nil {
		t.Fatalf("the releasing update: %+v, want the transaction's update", a)
	}
	if len(events) != 1 || !bytes.Equal(events[0], a.Update) {
		t.Fatalf("not the OnUpdate bytes: %x, events %x", a.Update, events)
	}
	// One that never saw the parked bytes gets them with the release.
	late := doc.NewDoc()
	if err := ApplyUpdate(late, a.Update); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stateOf(late), stateOf(d)) {
		t.Fatal("the released content did not go on")
	}
}

// TestApplyUpdateReporting_ParkedDelete: a delete of items not seen yet
// waits and goes on as given; released by the items' arrival, the deletion
// is in that transaction's update.
func TestApplyUpdateReporting_ParkedDelete(t *testing.T) {
	src := doc.NewDocWithOptions(doc.Options{ClientID: 1})
	arr := types.NewArray(src.Branch("items"))
	var ups [][]byte
	src.OnUpdate(func(u []byte, _ any) { ups = append(ups, append([]byte(nil), u...)) })
	txn := src.WriteTxn()
	arr.Push(txn, "a", "b")
	txn.Commit()
	txn = src.WriteTxn()
	arr.Delete(txn, 0, 1)
	txn.Commit()

	d := doc.NewDoc()
	a := report(t, d, ups[1])
	if !a.AsGiven || a.Update != nil {
		t.Fatalf("a parked delete: %+v, want as given", a)
	}
	a = report(t, d, ups[0])
	if a.AsGiven || !a.Released || a.Update == nil {
		t.Fatalf("the items arriving: %+v, want the transaction's update", a)
	}
	late := doc.NewDoc()
	if err := ApplyUpdate(late, a.Update); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stateOf(late), stateOf(src)) {
		t.Fatal("the released deletion did not go on")
	}
}

// TestApplyUpdateReporting_ReleaseNextToPark: an update that releases
// parked content and parks content of its own goes on as given and then as
// the transaction's update: a destination that never got the first parked
// bytes (a Store that refused them) still gets their content.
func TestApplyUpdateReporting_ReleaseNextToPark(t *testing.T) {
	_, one := edits(1, 2) // one[1] waits for one[0]
	_, two := edits(2, 2) // two[1] waits for two[0]
	d := doc.NewDoc()
	report(t, d, one[1])
	mixed, err := MergeUpdateBytes([][]byte{one[0], two[1]}, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	a := report(t, d, mixed)
	if !a.AsGiven || !a.Released || a.Update == nil {
		t.Fatalf("a release next to a park: %+v, want as given and the transaction's update", a)
	}
	wantForward(t, "release next to park", a, mixed, mixed, a.Update)
	// The destination that missed one[1].
	late := doc.NewDoc()
	for _, u := range a.Forward(mixed) {
		if err := ApplyUpdate(late, u); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(stateOf(late), stateOf(d)) {
		t.Fatal("a destination without the first parked bytes differs")
	}
}

// TestApplyUpdateReporting_LastingCut: a block the document already has
// still cuts at its references, and a cut through a surrogate pair turns
// the pair into two U+FFFD for good (yjs 13.6.33, testdata/undo-wire
// "surrogates: a known block whose origin is the high surrogate"). No
// clock moves and nothing is deleted, so the transaction's update is nil
// while the text changed: the bytes go on as given, and a peer makes the
// same cut.
func TestApplyUpdateReporting_LastingCut(t *testing.T) {
	for _, c := range []struct{ name, known string }{
		{"origin is the high surrogate", "01010103840101016200"},
		{"right origin is the low surrogate", "01010103440102016200"},
	} {
		t.Run(c.name, func(t *testing.T) {
			state := reportHex(t, "01010100040101720661f09f98806200") // "a😀b", one item
			known := reportHex(t, c.known)
			d, peer := doc.NewDoc(), doc.NewDoc()
			for _, x := range []*doc.Doc{d, peer} {
				report(t, x, state)
			}
			events := 0
			d.OnUpdate(func([]byte, any) { events++ })
			a := report(t, d, known)
			if got := hex.EncodeToString(EncodeStateAsUpdate(d)); got != "01010100040101720861efbfbdefbfbd6200" {
				t.Fatalf("state %s: the known block did not cut the pair", got)
			}
			if events != 0 {
				t.Fatalf("%d update events for a cut: the premise changed", events)
			}
			if !a.AsGiven || a.Update != nil {
				t.Fatalf("%+v, want as given", a)
			}
			for _, u := range a.Forward(known) {
				report(t, peer, u)
			}
			if !bytes.Equal(stateOf(peer), stateOf(d)) {
				t.Fatal("the peer kept the pair")
			}
			// The cut is made once.
			a = report(t, d, known)
			wantForward(t, "again", a, known)
		})
	}
}

// TestApplyUpdateReporting_LastingCutOfCollected: a new block that hangs
// off collected content integrates as a GC run, after its references cut
// (yjs 13.6.33, testdata/undo-wire "surrogates: a block hanging off a GC
// run, its right origin the low surrogate"). When the update goes on as the
// transaction's update, because the document held part of it, the GC run
// in it makes no cut at a peer: the bytes go on as given.
func TestApplyUpdateReporting_LastingCutOfCollected(t *testing.T) {
	state := reportHex(t, "01010100040101720661f09f98806200") // "a😀b", one item
	gc := reportHex(t, "01010200000100")                      // client 2: a GC run of one clock
	both := reportHex(t, "010202000001c402000102017800")      // the run, and "x" hanging off it, right origin the low surrogate
	d, peer := doc.NewDoc(), doc.NewDoc()
	for _, x := range []*doc.Doc{d, peer} {
		report(t, x, state)
		report(t, x, gc)
	}
	a := report(t, d, both)
	if got := hex.EncodeToString(EncodeStateAsUpdate(d)); got != "020102000002010100040101720861efbfbdefbfbd620102010002" {
		t.Fatalf("state %s: not yjs's", got)
	}
	if !a.AsGiven {
		t.Fatalf("%+v, want as given", a)
	}
	for _, u := range a.Forward(both) {
		report(t, peer, u)
	}
	if !bytes.Equal(stateOf(peer), stateOf(d)) {
		t.Fatalf("the peer kept the pair:\n peer %x\n doc  %x", stateOf(peer), stateOf(d))
	}
}

// TestApplyUpdateReporting_LastingCutOnRetry: a block the document has
// waits for one of its references; when that arrives, by a local edit
// here, the next update of any kind tries the block again, and its other
// reference cuts a surrogate pair for good. The update that set this off
// changed nothing itself, yet the text changed: it goes on as given, so
// the document counts as changed (a server's ETag moves).
func TestApplyUpdateReporting_LastingCutOnRetry(t *testing.T) {
	d := doc.NewDocWithOptions(doc.Options{ClientID: 2})
	report(t, d, reportHex(t, "01010100040101720661f09f98806200")) // "a😀b", client 1
	// Client 1's last unit again, its origin 2:0 (not here yet), its right
	// origin the low surrogate: known, and parked on 2:0.
	waiting := reportHex(t, "01010103c402000102016200")
	a := report(t, d, waiting)
	if !a.AsGiven {
		t.Fatalf("the waiting block: %+v, want as given (parked)", a)
	}
	other := types.NewArray(d.Branch("other"))
	txn := d.WriteTxn()
	other.Push(txn, "x") // 2:0
	txn.Commit()
	before := EncodeStateAsUpdate(d)

	empty := []byte{0, 0}
	a = report(t, d, empty)
	after := EncodeStateAsUpdate(d)
	if bytes.Equal(before, after) {
		t.Fatal("the retry changed nothing: the premise changed")
	}
	if !bytes.Contains(after, []byte("a\xef\xbf\xbd\xef\xbf\xbdb")) {
		t.Fatalf("state %x: the pair was not cut", after)
	}
	if !a.AsGiven || a.Update != nil {
		t.Fatalf("%+v, want as given: the document changed and no update says so", a)
	}
	wantForward(t, "a retry that cut", a, empty, empty)
	// Tried once: the next update finds nothing waiting.
	a = report(t, d, empty)
	wantForward(t, "again", a, empty)
}

// nestedBold returns the updates of two clients that bolded the same two
// characters of a text under a map key at once, and the start they share.
func nestedBold(t *testing.T) (start, boldA, boldB []byte) {
	t.Helper()
	a := doc.NewDocWithOptions(doc.Options{ClientID: 3141592653})
	b := doc.NewDocWithOptions(doc.Options{ClientID: 271828182})
	ma := types.NewMap(a.Branch("m"))
	txn := a.WriteTxn()
	ta := ma.SetText(txn, "t")
	_ = ta.Insert(txn, 0, "xy")
	txn.Commit()
	start = EncodeStateAsUpdate(a)
	if err := ApplyUpdate(b, start); err != nil {
		t.Fatal(err)
	}
	tb, _ := types.NewMap(b.Branch("m")).Get("t").(*types.Text)
	if tb == nil {
		t.Fatal("no nested text")
	}
	off := a.OnUpdate(func(u []byte, _ any) { boldA = append([]byte(nil), u...) })
	txn = a.WriteTxn()
	_ = ta.Format(txn, 0, 2, types.Attrs{"bold": true})
	txn.Commit()
	off()
	off = b.OnUpdate(func(u []byte, _ any) { boldB = append([]byte(nil), u...) })
	txn = b.WriteTxn()
	_ = tb.Format(txn, 0, 2, types.Attrs{"bold": true})
	txn.Commit()
	off()
	return start, boldA, boldB
}

// TestApplyUpdateReporting_FollowUp: the format cleanup that follows an
// applied update is a transaction of its own, whose update no received
// bytes hold: it is reported, with or without update handlers, and another
// receiver's cleanup update is then held.
func TestApplyUpdateReporting_FollowUp(t *testing.T) {
	start, boldA, boldB := nestedBold(t)
	for _, handlers := range []bool{false, true} {
		d := doc.NewDoc()
		report(t, d, start)
		var events [][]byte
		if handlers {
			d.OnUpdate(func(u []byte, _ any) {
				events = append(events, append([]byte(nil), u...))
				for i := range u {
					u[i] = 0xff // a handler that writes into its slice
				}
			})
		}
		report(t, d, boldA)
		events = nil
		a := report(t, d, boldB)
		if !a.AsGiven || len(a.FollowUps) != 1 {
			t.Fatalf("handlers %v: %+v, want as given and one follow-up", handlers, a)
		}
		const cleanup = "0001d689cf8101010001" // yjs 13.6.33: delete 271828182:0
		if got := hex.EncodeToString(a.FollowUps[0]); got != cleanup {
			t.Fatalf("handlers %v: follow-up %s, want %s", handlers, got, cleanup)
		}
		wantForward(t, "an update and its cleanup", a, boldB, boldB, reportHex(t, cleanup))
		if handlers && (len(events) != 2 || hex.EncodeToString(events[1]) != cleanup) {
			t.Fatalf("handlers saw %x", events)
		}
		// Another receiver's cleanup arrives: held.
		a = report(t, d, reportHex(t, cleanup))
		wantForward(t, "a receiver's cleanup", a, reportHex(t, cleanup))
	}
}

// TestCollectUpdates: Collected is what the commit's update handlers were
// given, for the transaction and its follow-ups, and nothing for a
// transaction that changed nothing or was not asked.
func TestCollectUpdates(t *testing.T) {
	d := doc.NewDocWithOptions(doc.Options{ClientID: 5})
	var events [][]byte
	d.OnUpdate(func(u []byte, _ any) { events = append(events, append([]byte(nil), u...)) })
	arr := types.NewArray(d.Branch("items"))

	txn := d.WriteTxn()
	txn.CollectUpdates(true)
	arr.Push(txn, "x")
	txn.Commit()
	own, follow := txn.Collected()
	if len(events) != 1 || !bytes.Equal(own, events[0]) || len(follow) != 0 {
		t.Fatalf("collected %x %x, handlers %x", own, follow, events)
	}

	txn = d.WriteTxn()
	txn.CollectUpdates(true)
	txn.Commit()
	if own, follow = txn.Collected(); own != nil || follow != nil {
		t.Fatalf("an empty transaction collected %x %x", own, follow)
	}

	txn = d.WriteTxn()
	txn.CollectUpdates(false)
	arr.Push(txn, "y")
	txn.Commit()
	if own, _ = txn.Collected(); own != nil {
		t.Fatalf("own update collected without being asked: %x", own)
	}

	txn = d.WriteTxn()
	arr.Push(txn, "z")
	txn.Commit()
	if own, follow = txn.Collected(); own != nil || follow != nil {
		t.Fatalf("collected without CollectUpdates: %x %x", own, follow)
	}
}

// TestApplyUpdateReporting_ForwardConverges feeds a document updates of
// three writers in random order, with repeats, merged pairs and whole
// states, so that it holds some, lacks others and parks the rest, and a
// peer and a log only what Forward returns. After every step the peer
// equals the document, pending buffer included, and so does a replay of
// the log; an update the document held adds nothing to either.
func TestApplyUpdateReporting_ForwardConverges(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		rng := rand.New(rand.NewSource(seed))
		var pool [][]byte
		var writers []*doc.Doc
		for w := uint64(1); w <= 3; w++ {
			d := doc.NewDocWithOptions(doc.Options{ClientID: w})
			d.OnUpdate(func(u []byte, _ any) { pool = append(pool, append([]byte(nil), u...)) })
			writers = append(writers, d)
		}
		// Edits that depend on each other across writers: inserts into a
		// shared text, deletes, and syncs between writers.
		for i := 0; i < 30; i++ {
			w := writers[rng.Intn(len(writers))]
			tx := types.NewText(w.Branch("t"))
			txn := w.WriteTxn()
			if n := uint64(len([]rune(tx.String()))); n > 2 && rng.Intn(4) == 0 {
				_ = tx.Delete(txn, uint64(rng.Intn(int(n-1))), 1)
			} else {
				_ = tx.Insert(txn, uint64(rng.Intn(int(n+1))), string(rune('a'+rng.Intn(26))))
			}
			txn.Commit()
			if rng.Intn(3) == 0 {
				other := writers[rng.Intn(len(writers))]
				if other != w {
					n := len(pool)
					if err := ApplyUpdate(other, EncodeStateAsUpdate(w)); err != nil {
						t.Fatal(err)
					}
					pool = pool[:n] // not a writer's own edit
				}
			}
		}
		var inputs [][]byte
		for _, i := range rng.Perm(len(pool)) {
			inputs = append(inputs, pool[i])
			switch rng.Intn(6) {
			case 0: // a repeat
				inputs = append(inputs, pool[rng.Intn(len(pool))])
			case 1: // two merged
				m, err := MergeUpdateBytes([][]byte{pool[rng.Intn(len(pool))], pool[rng.Intn(len(pool))]}, false, 0)
				if err != nil {
					t.Fatal(err)
				}
				inputs = append(inputs, m)
			case 2: // a writer's whole state
				inputs = append(inputs, EncodeStateAsUpdate(writers[rng.Intn(len(writers))]))
			}
		}
		d, peer := doc.NewDoc(), doc.NewDoc()
		var log [][]byte
		for step, in := range inputs {
			before := stateOf(d)
			a := report(t, d, in)
			out := a.Forward(in)
			if len(out) == 0 && !bytes.Equal(before, stateOf(d)) {
				t.Fatalf("seed %d step %d: nothing goes on, but the document changed", seed, step)
			}
			for _, u := range out {
				log = append(log, u)
				if err := ApplyUpdate(peer, u); err != nil {
					t.Fatal(err)
				}
			}
			if !bytes.Equal(stateOf(peer), stateOf(d)) {
				t.Fatalf("seed %d step %d: the peer differs from the document\n peer %x\n doc  %x", seed, step, stateOf(peer), stateOf(d))
			}
		}
		replay := doc.NewDoc()
		for _, u := range log {
			if err := ApplyUpdate(replay, u); err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(stateOf(replay), stateOf(d)) {
			t.Fatalf("seed %d: a replay of the log differs from the document", seed)
		}
		if len(log) >= len(inputs) {
			t.Fatalf("seed %d: %d updates went on for %d inputs with repeats: none was held", seed, len(log), len(inputs))
		}
	}
}
