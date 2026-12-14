package store

import "slices"

// SVSnap is a state vector the store has published: every client's next
// free clock, as GetStateVector lists them (a client whose list holds no
// struct yet has clock 0). It is never changed after it is published, so a
// transaction can hold the one at its start and the one at its Commit
// without copying every client.
//
// The clients are spread over 1<<bits shards by a hash of their ID, each
// shard sorted by client. A change after publication copies the shard
// table (one slice header per shard) and the shards it touches, so a
// transaction that adds structs costs about the square root of the client
// count, not the count: the shard count is the largest power of two whose
// square does not exceed it (one shard for up to three clients, 16 for
// 489, 64 for 5000).
type SVSnap struct {
	bits   uint8
	n      int
	shards [][]svEntry
}

type svEntry struct{ client, clock uint64 }

// maxSVBits caps the shard table at 4096 shards (16M clients before a
// shard grows past 4096 entries).
const maxSVBits = 12

func newSVSnap(bits uint8) *SVSnap {
	return &SVSnap{bits: bits, shards: make([][]svEntry, 1<<bits)}
}

// svShard is the shard of client c in a table of 1<<bits shards: the top
// bits of a multiplicative hash, so sequential and random IDs spread alike.
func svShard(c uint64, bits uint8) int {
	if bits == 0 {
		return 0
	}
	return int((c * 0x9E3779B97F4A7C15) >> (64 - bits))
}

// svSearch is the index of the first entry of sh whose client is not
// below c.
func svSearch(sh []svEntry, c uint64) int {
	lo, hi := 0, len(sh)
	for lo < hi {
		m := int(uint(lo+hi) >> 1)
		if sh[m].client < c {
			lo = m + 1
		} else {
			hi = m
		}
	}
	return lo
}

// Get returns client c's clock, 0 when c is not in the snapshot. A nil
// snapshot is empty.
func (s *SVSnap) Get(c uint64) uint64 {
	clock, _ := s.Lookup(c)
	return clock
}

// Lookup returns client c's clock and whether c is in the snapshot.
func (s *SVSnap) Lookup(c uint64) (uint64, bool) {
	if s == nil {
		return 0, false
	}
	sh := s.shards[svShard(c, s.bits)]
	if i := svSearch(sh, c); i < len(sh) && sh[i].client == c {
		return sh[i].clock, true
	}
	return 0, false
}

// Len returns the number of clients in the snapshot.
func (s *SVSnap) Len() int {
	if s == nil {
		return 0
	}
	return s.n
}

// Range calls fn for every client of the snapshot, in no promised order.
func (s *SVSnap) Range(fn func(client, clock uint64)) {
	if s == nil {
		return
	}
	for _, sh := range s.shards {
		for _, e := range sh {
			fn(e.client, e.clock)
		}
	}
}

// Map returns the snapshot as a new StateVector.
func (s *SVSnap) Map() StateVector {
	m := make(StateVector, s.Len())
	s.Range(func(c, clock uint64) { m[c] = clock })
	return m
}

// ChangedClients calls fn(client, clock in a, clock in b) for every client
// whose clock differs between a and b (a client missing from one has clock
// 0 there), in no promised order, until fn returns false. Shards that a
// and b share are skipped without being read, so comparing a transaction's
// start with its Commit reads only the shards the transaction touched.
func ChangedClients(a, b *SVSnap, fn func(client, before, after uint64) bool) {
	if a == nil || b == nil || a.bits != b.bits {
		changedSlow(a, b, fn)
		return
	}
	for i := range b.shards {
		sa, sb := a.shards[i], b.shards[i]
		if len(sa) == len(sb) && (len(sa) == 0 || &sa[0] == &sb[0]) {
			continue
		}
		if !changedShard(sa, sb, fn) {
			return
		}
	}
}

// changedShard merge-walks two sorted shards.
func changedShard(sa, sb []svEntry, fn func(client, before, after uint64) bool) bool {
	i, j := 0, 0
	for i < len(sa) || j < len(sb) {
		switch {
		case j == len(sb) || (i < len(sa) && sa[i].client < sb[j].client):
			if sa[i].clock != 0 && !fn(sa[i].client, sa[i].clock, 0) {
				return false
			}
			i++
		case i == len(sa) || sb[j].client < sa[i].client:
			if sb[j].clock != 0 && !fn(sb[j].client, 0, sb[j].clock) {
				return false
			}
			j++
		default:
			if sa[i].clock != sb[j].clock && !fn(sb[j].client, sa[i].clock, sb[j].clock) {
				return false
			}
			i++
			j++
		}
	}
	return true
}

// changedSlow compares two snapshots of different shard tables (the store
// re-sharded between them) entry by entry.
func changedSlow(a, b *SVSnap, fn func(client, before, after uint64) bool) {
	stop := false
	b.Range(func(c, clock uint64) {
		if stop {
			return
		}
		if before := a.Get(c); before != clock && !fn(c, before, clock) {
			stop = true
		}
	})
	a.Range(func(c, clock uint64) {
		if stop || clock == 0 {
			return
		}
		if _, ok := b.Lookup(c); !ok && !fn(c, clock, 0) {
			stop = true
		}
	})
}

// svTable is the store's side of its state vector: the live table, which
// becomes a published SVSnap when Snapshot hands it out, and what it may
// still write in place.
type svTable struct {
	live *SVSnap
	// published: live was handed out; the next change copies the table.
	published bool
	// epoch counts publications from 1; owner[i] == epoch says shard i
	// of live was copied since the last one and may be written in place.
	// 0 marks a shard as not owned: the epoch never takes it (publish
	// restarts at 1 when the counter wraps, clearing every mark), so a
	// shard copied long ago never reads as owned again.
	epoch uint32
	owner []uint32
	// moved holds the lists whose clock moved since the table last read
	// them (ClientBlockList.svMoved): a push only marks its list, once,
	// and the table takes the clocks when it is read (sync), so a
	// transaction that pushes many structs looks a client up once.
	moved []*ClientBlockList
	// fresh holds the lists made since the last publication. A list
	// enters the table when sync first reads it after its clock moved;
	// one that never moved (clock 0, only tests make such) enters at
	// publication, so a snapshot lists every client GetStateVector lists.
	// Clock-0 entries never change what ChangedClients reports, so the
	// live table needs no such pass.
	fresh []*ClientBlockList
}

// sync takes the clocks of the lists that moved since the last sync.
func (t *svTable) sync() {
	for _, l := range t.moved {
		t.set(l.client, l.Clock())
		l.inSV, l.svMoved = true, false
	}
	clear(t.moved)
	t.moved = t.moved[:0]
}

func (t *svTable) init() {
	t.live = newSVSnap(0)
	t.epoch = 1
	t.owner = []uint32{1}
}

// publish hands out the live table; it stays the same until a clock moves.
func (t *svTable) publish() *SVSnap {
	t.sync()
	for _, l := range t.fresh {
		if !l.inSV {
			t.set(l.client, l.Clock())
			l.inSV = true
		}
	}
	clear(t.fresh)
	t.fresh = t.fresh[:0]
	if !t.published {
		t.published = true
		t.epoch++
		if t.epoch == 0 {
			clear(t.owner)
			t.epoch = 1
		}
	}
	return t.live
}

// set records client c's clock: a new client enters, a known one moves.
func (t *svTable) set(c, clock uint64) {
	s := t.live
	i := svShard(c, s.bits)
	sh := s.shards[i]
	j := svSearch(sh, c)
	found := j < len(sh) && sh[j].client == c
	if found && sh[j].clock == clock {
		return
	}
	if t.published {
		s = &SVSnap{bits: s.bits, n: s.n, shards: slices.Clone(s.shards)}
		t.live, t.published = s, false
	}
	if t.owner[i] != t.epoch {
		sh = append(make([]svEntry, 0, len(sh)+1), sh...)
		t.owner[i] = t.epoch
	}
	if found {
		sh[j].clock = clock
	} else {
		sh = slices.Insert(sh, j, svEntry{c, clock})
		s.n++
	}
	s.shards[i] = sh
	if !found && s.bits < maxSVBits && s.n >= 1<<(2*(s.bits+1)) {
		t.reshard(s.bits + 1)
	}
}

// reshard moves every entry into a new table of 1<<bits shards, all of
// them owned (none is shared with a published snapshot).
func (t *svTable) reshard(bits uint8) {
	old := t.live
	s := newSVSnap(bits)
	s.n = old.n
	// Room for what each shard holds now and as much again: the table is
	// re-sharded when the client count has grown fourfold.
	counts := make([]int, len(s.shards))
	old.Range(func(c, _ uint64) { counts[svShard(c, bits)]++ })
	for i, k := range counts {
		s.shards[i] = make([]svEntry, 0, 2*k)
	}
	old.Range(func(c, clock uint64) {
		i := svShard(c, bits)
		s.shards[i] = append(s.shards[i], svEntry{c, clock})
	})
	for _, sh := range s.shards {
		slices.SortFunc(sh, func(x, y svEntry) int {
			switch {
			case x.client < y.client:
				return -1
			case x.client > y.client:
				return 1
			}
			return 0
		})
	}
	t.live, t.published = s, false
	t.owner = make([]uint32, 1<<bits)
	for i := range t.owner {
		t.owner[i] = t.epoch
	}
}
