package store

import (
	"maps"
	"math"
	"math/rand"
	"testing"

	"github.com/Deln0r/ygo/internal/block"
)

// published is a snapshot with the state vector it had when published.
type published struct {
	snap *SVSnap
	want StateVector
}

// checkSnap compares snap with want through every reader.
func checkSnap(t *testing.T, snap *SVSnap, want StateVector) {
	t.Helper()
	if got := snap.Map(); !maps.Equal(got, want) {
		t.Fatalf("Map = %v, want %v", got, want)
	}
	if snap.Len() != len(want) {
		t.Fatalf("Len = %d, want %d", snap.Len(), len(want))
	}
	for c, clock := range want {
		if got, ok := snap.Lookup(c); !ok || got != clock {
			t.Fatalf("Lookup(%d) = %d, %v, want %d", c, got, ok, clock)
		}
	}
	n := 0
	snap.Range(func(c, clock uint64) {
		n++
		if want[c] != clock {
			t.Fatalf("Range gave %d at %d, want %d", c, clock, want[c])
		}
	})
	if n != len(want) {
		t.Fatalf("Range visited %d clients, want %d", n, len(want))
	}
}

// diff is what ChangedClients must report between two maps.
func diff(a, b StateVector) map[uint64][2]uint64 {
	out := map[uint64][2]uint64{}
	for c, cb := range b {
		if ca := a[c]; ca != cb {
			out[c] = [2]uint64{ca, cb}
		}
	}
	for c, ca := range a {
		if _, ok := b[c]; !ok && ca != 0 {
			out[c] = [2]uint64{ca, 0}
		}
	}
	return out
}

func changed(a, b *SVSnap) map[uint64][2]uint64 {
	out := map[uint64][2]uint64{}
	ChangedClients(a, b, func(c, x, y uint64) bool {
		if _, dup := out[c]; dup {
			panic("ChangedClients reported a client twice")
		}
		out[c] = [2]uint64{x, y}
		return true
	})
	return out
}

// sameShard returns n client IDs that all fall in shard 0 of a table of
// 1<<bits shards.
func sameShard(n int, bits uint8) []uint64 {
	var out []uint64
	for c := uint64(1); len(out) < n; c++ {
		if svShard(c, bits) == 0 {
			out = append(out, c)
		}
	}
	return out
}

// TestSVSnapRandom drives a store through random new clients, pushes and
// publications (crossing every re-shard up to 1024 clients) and checks
// that every published snapshot still reads as it did when published,
// that the newest equals the lists' state vector, and that
// ChangedClients between any two equals the difference of their maps.
func TestSVSnapRandom(t *testing.T) {
	for seed := int64(0); seed < 20; seed++ {
		r := rand.New(rand.NewSource(seed))
		s := NewBlockStore()
		special := []uint64{0, math.MaxUint64, math.MaxUint64 - 1}
		special = append(special, sameShard(40, 4)...)
		var clients []uint64
		var pubs []published
		for step := 0; step < 3000; step++ {
			switch k := r.Intn(10); {
			case k < 3 && len(clients) < 1100:
				var c uint64
				if len(special) > 0 && r.Intn(4) == 0 {
					c, special = special[0], special[1:]
				} else {
					c = r.Uint64()
				}
				if s.GetClient(c) != nil {
					continue
				}
				clients = append(clients, c)
				if r.Intn(8) == 0 {
					s.GetClientMut(c) // a list that stays at clock 0
					continue
				}
				fallthrough
			case k < 8 && len(clients) > 0:
				c := clients[r.Intn(len(clients))]
				start := s.GetClock(c)
				s.PushGC(c, start, start+uint64(r.Intn(4)))
			default:
				pubs = append(pubs, published{s.Snapshot(), s.GetStateVector()})
			}
		}
		pubs = append(pubs, published{s.Snapshot(), s.GetStateVector()})
		for _, p := range pubs {
			checkSnap(t, p.snap, p.want)
		}
		for i := 0; i < 200; i++ {
			a, b := pubs[r.Intn(len(pubs))], pubs[r.Intn(len(pubs))]
			if got, want := changed(a.snap, b.snap), diff(a.want, b.want); !maps.Equal(got, want) {
				t.Fatalf("seed %d: ChangedClients = %v, want %v", seed, got, want)
			}
		}
		if last := pubs[len(pubs)-1]; last.snap.bits == 0 {
			t.Fatalf("seed %d: %d clients still in one shard", seed, last.snap.Len())
		}
	}
}

// TestSVSnapReshardInsideTransaction: a transaction that adds the 4th,
// the 16th, or a hundred clients re-shards the table between its start
// and its Commit; the two snapshots still compare exactly, and the one
// taken first is untouched.
func TestSVSnapReshardInsideTransaction(t *testing.T) {
	for _, tc := range []struct{ have, add int }{{3, 1}, {15, 1}, {3, 100}, {60, 300}} {
		s := NewBlockStore()
		for c := 1; c <= tc.have; c++ {
			s.PushGC(uint64(c), 0, 0)
		}
		before := s.Snapshot()
		beforeMap := s.GetStateVector()
		s.PushGC(1, 1, 4) // an existing client moves too
		for c := tc.have + 1; c <= tc.have+tc.add; c++ {
			s.PushGC(uint64(c), 0, uint64(c%3))
		}
		after := s.Snapshot()
		if before.bits == after.bits {
			t.Fatalf("%v: no re-shard between the snapshots (bits %d)", tc, after.bits)
		}
		checkSnap(t, before, beforeMap)
		checkSnap(t, after, s.GetStateVector())
		if got, want := changed(before, after), diff(beforeMap, s.GetStateVector()); !maps.Equal(got, want) {
			t.Fatalf("%v: ChangedClients = %v, want %v", tc, got, want)
		}
		// Writes into the re-sharded table after its publication leave it
		// as published.
		afterMap := s.GetStateVector()
		s.PushGC(2, s.GetClock(2), s.GetClock(2)+2)
		s.PushGC(9999, 0, 0)
		checkSnap(t, after, afterMap)
		live := map[uint64][2]uint64{}
		s.ChangedSince(after, func(c, x, y uint64) bool { live[c] = [2]uint64{x, y}; return true })
		if want := diff(afterMap, s.GetStateVector()); !maps.Equal(live, want) {
			t.Fatalf("%v: ChangedSince = %v, want %v", tc, live, want)
		}
	}
}

// TestSVSnapOwnership: after a publication the first write to a shard
// copies it, so the published snapshot never sees a later write, even to
// a client in the same shard; a second publication starts over.
func TestSVSnapOwnership(t *testing.T) {
	ids := sameShard(3, 0)
	s := NewBlockStore()
	for _, c := range ids {
		s.PushGC(c, 0, 0)
	}
	s1 := s.Snapshot()
	m1 := s.GetStateVector()
	s.PushGC(ids[0], 1, 1)
	s.PushGC(ids[1], 1, 1)
	s.sv.sync()
	if &s.sv.live.shards[0][0] == &s1.shards[0][0] {
		t.Fatal("the live table writes into the published shard")
	}
	checkSnap(t, s1, m1)
	s2 := s.Snapshot()
	m2 := s.GetStateVector()
	s.PushGC(ids[2], 1, 1)
	checkSnap(t, s1, m1)
	checkSnap(t, s2, m2)
	s3 := s.Snapshot()
	if s3 == s2 {
		t.Fatal("Snapshot after a write returned the earlier one")
	}
	if again := s.Snapshot(); again != s3 {
		t.Fatal("Snapshot with no write in between returned a new one")
	}
}

// TestSVSnapClockZeroMember: a list made without a struct is in the
// snapshot at clock 0, as GetStateVector lists it, and is not a change.
func TestSVSnapClockZeroMember(t *testing.T) {
	s := NewBlockStore()
	before := s.Snapshot()
	s.GetClientMut(7)
	after := s.Snapshot()
	if clock, ok := after.Lookup(7); !ok || clock != 0 {
		t.Fatalf("Lookup(7) = %d, %v, want 0, true", clock, ok)
	}
	if got := changed(before, after); len(got) != 0 {
		t.Fatalf("ChangedClients = %v, want none", got)
	}
}

// TestListInsertAtEndMovesSnapshot: a store-owned list's Insert that adds
// the last cell moves the clock in the snapshot; one that splits a cell
// in the middle keeps it.
func TestListInsertAtEndMovesSnapshot(t *testing.T) {
	s := NewBlockStore()
	s.PushGC(5, 0, 2)
	if got := s.Snapshot().Get(5); got != 3 {
		t.Fatalf("snapshot clock %d after the push, want 3", got)
	}
	l := s.GetClient(5)
	l.Insert(l.Len(), CellOfGC(3, 6))
	if got := s.Snapshot().Get(5); got != 7 {
		t.Fatalf("after an Insert at the end the snapshot has clock %d, want 7", got)
	}
	before := s.Snapshot()
	it := &block.Item{ID: block.ID{Client: 5, Clock: 7}, Len: 4, Content: block.Content{Kind: block.KindDeleted, DeletedLen: 4}}
	s.PushBlock(it)
	if right := s.SplitBlock(it, 2); right == nil {
		t.Fatal("SplitBlock declined")
	}
	after := s.Snapshot()
	if got := after.Get(5); got != 11 {
		t.Fatalf("snapshot clock %d after the push and split, want 11", got)
	}
	if got := changed(before, after); !maps.Equal(got, map[uint64][2]uint64{5: {7, 11}}) {
		t.Fatalf("ChangedClients = %v", got)
	}
}

// TestMergesKeepSnapshot: squashing, merging and replacing cells of a
// store-owned list keep its clock, so the snapshot stays what the lists
// say and the merges copy no shard.
func TestMergesKeepSnapshot(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	s := NewBlockStore()
	s.PushGC(1, 0, 0)
	for _, l := range []*ClientBlockList{randomMergeList(r, 40)} {
		owned := s.GetClientMut(2)
		for _, c := range l.list {
			owned.Push(c)
		}
	}
	l := s.GetClient(2)
	snap := s.Snapshot()
	want := s.GetStateVector()
	check := func(step string) {
		t.Helper()
		checkSnap(t, snap, want)
		if got := s.Snapshot(); got != snap {
			t.Fatalf("%s: a new snapshot after a merge that kept every clock", step)
		}
		if !maps.Equal(s.GetStateVector(), want) {
			t.Fatalf("%s: the lists' clocks changed", step)
		}
	}
	l.SquashFrom(1)
	check("SquashFrom")
	l.MergeLeftsDownTo(1)
	check("MergeLeftsDownTo")
	for i := 0; i < l.Len(); i++ {
		if c, _ := l.Get(i); c.Kind == CellKindItem {
			l.ReplaceWithGC(i)
		}
	}
	check("ReplaceWithGC")
	m := l.BeginMerges()
	if m.Len() > 1 {
		m.MergeWithLefts(m.Len() - 1)
	}
	m.Close()
	check("BeginMerges")
}

// TestSVSnapEpochWrap: a shard last copied in an epoch the counter
// reaches again after wrapping does not read as owned: the publication
// that wraps clears every mark, so a write to that shard still copies
// it and no published snapshot changes. The dormant shard is stamped 0
// (what the counter would reach without the restart at 1) and 1 (what
// it reaches with the restart but without the clearing).
func TestSVSnapEpochWrap(t *testing.T) {
	for _, stamp := range []uint32{0, 1} {
		s := NewBlockStore()
		for c := uint64(1); c <= 8; c++ {
			s.PushGC(c, 0, 0)
		}
		snap := s.Snapshot()
		if snap.bits == 0 {
			t.Fatal("one shard")
		}
		// a and b: clients in different shards.
		a, b := uint64(1), uint64(0)
		for c := uint64(2); c <= 8; c++ {
			if svShard(c, snap.bits) != svShard(a, snap.bits) {
				b = c
				break
			}
		}
		tb := &s.sv
		tb.epoch = math.MaxUint32 - 2
		tb.owner[svShard(a, snap.bits)] = stamp
		var pubs []published
		for i := 0; i < 3; i++ {
			s.PushGC(b, s.GetClock(b), s.GetClock(b))
			pubs = append(pubs, published{s.Snapshot(), s.GetStateVector()})
		}
		s.PushGC(a, s.GetClock(a), s.GetClock(a)+5)
		for _, p := range pubs {
			checkSnap(t, p.snap, p.want)
		}
		if got := changed(pubs[len(pubs)-1].snap, s.Snapshot()); !maps.Equal(got, map[uint64][2]uint64{a: {1, 7}}) {
			t.Fatalf("stamp %d: ChangedClients after the wrap = %v", stamp, got)
		}
	}
}
