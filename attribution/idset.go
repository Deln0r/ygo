package attribution

import (
	"slices"
	"sort"
)

// Range is a run of clocks of one client: [Clock, Clock+Len).
type Range struct {
	Clock, Len uint64
}

// MaybeRange is a part of a span IdSet.Slice was asked about: in the set
// or not.
type MaybeRange struct {
	Clock, Len uint64
	Exists     bool
}

// idRanges is yjs 14's IdRanges: ranges added in any order, sorted and
// merged when read.
type idRanges struct {
	ids    []Range
	sorted bool
}

// add is IdRanges.add: a range that starts where the last one ends extends
// it, anything else is appended.
func (r *idRanges) add(clock, length uint64) {
	if n := len(r.ids); n > 0 && r.ids[n-1].Clock+r.ids[n-1].Len == clock {
		r.ids[n-1].Len += length
		return
	}
	r.sorted = false
	r.ids = append(r.ids, Range{clock, length})
}

// get is IdRanges.getIds: sorted by clock (stably), overlapping and
// touching ranges merged, a zero-length range dropped.
func (r *idRanges) get() []Range {
	if r.sorted {
		return r.ids
	}
	r.sorted = true
	ids := r.ids
	if len(ids) == 0 {
		return ids
	}
	sort.SliceStable(ids, func(a, b int) bool { return ids[a].Clock < ids[b].Clock })
	j := 1
	for i := 1; i < len(ids); i++ {
		left, right := ids[j-1], ids[i]
		switch {
		case left.Clock+left.Len >= right.Clock:
			if end := right.Clock + right.Len - left.Clock; left.Len < end {
				ids[j-1] = Range{left.Clock, end}
			}
		case left.Len == 0:
			ids[j-1] = right
		default:
			ids[j] = right
			j++
		}
	}
	if ids[j-1].Len == 0 {
		j--
	}
	r.ids = ids[:j]
	return r.ids
}

// IdSet is a set of item IDs, yjs 14's IdSet: for each client, ranges of
// clocks. Ranges may be added in any order; a read sorts and merges them.
//
// Experimental: follows yjs 14.0.0-16 (see the package documentation).
type IdSet struct {
	clients map[uint64]*idRanges
	order   []uint64 // clients in the order first added, as a JavaScript Map keeps them
}

// NewIdSet returns an empty IdSet.
func NewIdSet() *IdSet { return &IdSet{clients: map[uint64]*idRanges{}} }

func (s *IdSet) set(client uint64, r *idRanges) {
	if s.clients == nil {
		s.clients = map[uint64]*idRanges{}
	}
	if _, ok := s.clients[client]; !ok {
		s.order = append(s.order, client)
	}
	s.clients[client] = r
}

func (s *IdSet) remove(client uint64) {
	delete(s.clients, client)
	s.order = slices.DeleteFunc(s.order, func(c uint64) bool { return c == client })
}

// freeze sorts and merges every client's ranges, so that later reads do
// not (a read sorts lazily, which is a write).
func (s *IdSet) freeze() {
	if s == nil {
		return
	}
	for _, r := range s.clients {
		r.get()
	}
}

// IsEmpty reports whether the set has no client.
func (s *IdSet) IsEmpty() bool { return s == nil || len(s.clients) == 0 }

// Clients returns the set's clients in the order they were first added.
func (s *IdSet) Clients() []uint64 {
	if s == nil {
		return nil
	}
	return slices.Clone(s.order)
}

// Ranges returns client's ranges, sorted and merged, as a copy.
func (s *IdSet) Ranges(client uint64) []Range {
	if s == nil || s.clients[client] == nil {
		return nil
	}
	return slices.Clone(s.clients[client].get())
}

// Has reports whether the set holds the ID (client, clock).
func (s *IdSet) Has(client, clock uint64) bool {
	if s == nil || s.clients[client] == nil {
		return false
	}
	_, ok := findRange(s.clients[client].get(), clock)
	return ok
}

// Add adds the range [clock, clock+length) of client. A zero length adds
// nothing.
func (s *IdSet) Add(client, clock, length uint64) {
	if length == 0 {
		return
	}
	if r := s.clients[client]; r != nil {
		r.add(clock, length)
		return
	}
	s.set(client, &idRanges{ids: []Range{{clock, length}}})
}

// Delete removes the range [clock, clock+length) of client.
func (s *IdSet) Delete(client, clock, length uint64) {
	r := s.clients[client]
	if r == nil || length == 0 {
		return
	}
	ids, empty := deleteRange(r.get(), clock, length)
	if empty {
		s.remove(client)
		return
	}
	r.ids = ids
}

// Slice is yjs 14's IdSet.slice: the span [clock, clock+length) of client
// cut where the set's ranges start and end, each part marked in the set or
// not. A zero length gives one zero-length part not in the set.
func (s *IdSet) Slice(client, clock, length uint64) []MaybeRange {
	var res []MaybeRange
	if s != nil && s.clients[client] != nil {
		ranges := s.clients[client].get()
		prevEnd, havePrev := clock, false
		for i := rangeStart(ranges, clock); i < len(ranges); i++ {
			c, l, ok := clip(ranges[i].Clock, ranges[i].Len, clock, length)
			if !ok {
				break
			}
			if !havePrev {
				prevEnd = clock
			}
			if prevEnd < c {
				res = append(res, MaybeRange{prevEnd, c - prevEnd, false})
			}
			res = append(res, MaybeRange{c, l, true})
			prevEnd, havePrev = c+l, true
		}
	}
	if len(res) == 0 {
		return []MaybeRange{{clock, length, false}}
	}
	if last := res[len(res)-1]; last.Clock+last.Len < clock+length {
		end := last.Clock + last.Len
		res = append(res, MaybeRange{end, clock + length - end, false})
	}
	return res
}

// ForEach calls fn for each range, client by client in the order first
// added, each client's ranges sorted and merged.
func (s *IdSet) ForEach(fn func(client uint64, r Range)) {
	if s == nil {
		return
	}
	for _, c := range slices.Clone(s.order) {
		if r := s.clients[c]; r != nil {
			for _, rg := range r.get() {
				fn(c, rg)
			}
		}
	}
}

// Equal is yjs 14's equalIdSets: the same clients with the same sorted and
// merged ranges.
func (s *IdSet) Equal(o *IdSet) bool {
	if len(s.clientsMap()) != len(o.clientsMap()) {
		return false
	}
	for c, r := range s.clientsMap() {
		or := o.clientsMap()[c]
		if or == nil || !slices.Equal(r.get(), or.get()) {
			return false
		}
	}
	return true
}

func (s *IdSet) clientsMap() map[uint64]*idRanges {
	if s == nil {
		return nil
	}
	return s.clients
}

// clip is the part of the range (rc, rl) inside the span [clock,
// clock+length), as yjs's slice cuts it; ok false where yjs's length comes
// out zero or negative.
func clip(rc, rl, clock, length uint64) (c, l uint64, ok bool) {
	c, end := rc, rc+rl
	if c < clock {
		c = clock
	}
	if end > clock+length {
		end = clock + length
	}
	if end <= c {
		return 0, 0, false
	}
	return c, end - c, true
}

// spanned is what a range of an IdSet or an IdMap gives the algorithms
// both share.
type spanned interface {
	Range | AttrRange
}

func clockOf[R spanned](r R) uint64 {
	switch x := any(r).(type) {
	case Range:
		return x.Clock
	case AttrRange:
		return x.Clock
	}
	return 0
}

func lenOf[R spanned](r R) uint64 {
	switch x := any(r).(type) {
	case Range:
		return x.Len
	case AttrRange:
		return x.Len
	}
	return 0
}

// with is yjs's copyWith: the same range (its attributes kept) at a new
// clock and length.
func with[R spanned](r R, clock, length uint64) R {
	switch x := any(r).(type) {
	case Range:
		return any(Range{clock, length}).(R)
	case AttrRange:
		return any(AttrRange{Clock: clock, Len: length, Attrs: x.Attrs}).(R)
	}
	return r
}

// findRange is yjs's findIndexInIdRanges.
func findRange[R spanned](ranges []R, clock uint64) (int, bool) {
	left, right := 0, len(ranges)-1
	for left <= right {
		mid := (left + right) / 2
		mc := clockOf(ranges[mid])
		if mc <= clock {
			if clock < mc+lenOf(ranges[mid]) {
				return mid, true
			}
			left = mid + 1
		} else {
			right = mid - 1
		}
	}
	return 0, false
}

// rangeStart is yjs's findRangeStartInIdRanges: the first range that holds
// clock or comes after it, len(ranges) for none.
func rangeStart[R spanned](ranges []R, clock uint64) int {
	left, right := 0, len(ranges)-1
	for left <= right {
		mid := (left + right) / 2
		mc := clockOf(ranges[mid])
		if mc <= clock {
			if clock < mc+lenOf(ranges[mid]) {
				return mid
			}
			left = mid + 1
		} else {
			right = mid - 1
		}
	}
	return left
}

// deleteRange is yjs's _deleteRangeFromIdSet on one client's sorted
// ranges: empty reports that the client goes (yjs deletes it when its only
// range is covered).
func deleteRange[R spanned](ids []R, clock, length uint64) (out []R, empty bool) {
	end := clock + length
	for i := rangeStart(ids, clock); i < len(ids) && clockOf(ids[i]) < end; i++ {
		r := ids[i]
		rc, re := clockOf(r), clockOf(r)+lenOf(r)
		switch {
		case rc < clock:
			ids[i] = with(r, rc, clock-rc)
			if end < re {
				ids = slices.Insert(ids, i+1, with(r, end, re-end))
			}
		case end < re:
			ids[i] = with(r, end, re-end)
		case len(ids) == 1:
			return nil, true
		default:
			ids = slices.Delete(ids, i, i+1)
			i--
		}
	}
	return ids, false
}

// diffRanges is yjs 14's _diffSet for one client: the parts of set's
// ranges that no range of exclude covers. Both are sorted and merged.
func diffRanges[R spanned, E spanned](set []R, exclude []E) []R {
	var res []R
	i, j := 0, 0
	if len(set) == 0 {
		return nil
	}
	curr, have := set[0], true
	for i < len(set) && j < len(exclude) {
		e := exclude[j]
		cc, cl := clockOf(curr), lenOf(curr)
		ec, el := clockOf(e), lenOf(e)
		switch {
		case cc+cl <= ec:
			if cl > 0 {
				res = append(res, curr)
			}
			i++
			curr, have = at(set, i)
		case ec+el <= cc:
			j++
		case ec <= cc:
			newClock := ec + el
			if cc+cl > newClock {
				curr = with(curr, newClock, cc+cl-newClock)
				j++
			} else {
				i++
				curr, have = at(set, i)
			}
		default:
			nextLen := ec - cc
			res = append(res, with(curr, cc, nextLen))
			rest := uint64(0)
			if cl > el+nextLen {
				rest = cl - el - nextLen
			}
			curr = with(curr, cc+el+nextLen, rest)
			if rest == 0 {
				i++
				curr, have = at(set, i)
			} else {
				j++
			}
		}
	}
	if have {
		res = append(res, curr)
	}
	for i++; i < len(set); i++ {
		res = append(res, set[i])
	}
	return res
}

func at[R spanned](rs []R, i int) (R, bool) {
	if i < len(rs) {
		return rs[i], true
	}
	var zero R
	return zero, false
}

// Ids is an IdSet or an IdMap, as the second operand of Diff and
// Intersect.
type Ids interface {
	attrRangesOf(client uint64) ([]AttrRange, bool)
}

func (s *IdSet) attrRangesOf(client uint64) ([]AttrRange, bool) {
	if s == nil || s.clients[client] == nil {
		return nil, false
	}
	ids := s.clients[client].get()
	out := make([]AttrRange, len(ids))
	for i, r := range ids {
		out[i] = AttrRange{Clock: r.Clock, Len: r.Len, Attrs: []*Attribute{}}
	}
	return out, true
}

// MergeIdSets is yjs 14's mergeIdSets: a new set with every range of the
// sets, merged when read.
func MergeIdSets(sets ...*IdSet) *IdSet {
	merged := NewIdSet()
	for k, s := range sets {
		if s == nil {
			continue
		}
		for _, c := range s.order {
			if _, done := merged.clients[c]; done {
				continue
			}
			ids := slices.Clone(s.clients[c].get())
			for _, next := range sets[k+1:] {
				if next != nil && next.clients[c] != nil {
					ids = append(ids, next.clients[c].get()...)
				}
			}
			merged.set(c, &idRanges{ids: ids})
		}
	}
	return merged
}

// InsertIntoIdSet is yjs 14's insertIntoIdSet: src's ranges added to dest.
// As in yjs, a client dest does not have yet takes src's ranges as they
// are held (not sorted or merged first) and marked sorted.
func InsertIntoIdSet(dest, src *IdSet) {
	if src == nil {
		return
	}
	for _, c := range src.order {
		if tr := dest.clients[c]; tr != nil {
			tr.ids = append(tr.get(), src.clients[c].get()...)
			tr.sorted = false
		} else {
			dest.set(c, &idRanges{ids: slices.Clone(src.clients[c].ids), sorted: true})
		}
	}
}

// DiffIdSet is yjs 14's diffIdSet: a new set with the ranges of set that
// exclude does not hold.
func DiffIdSet(set *IdSet, exclude Ids) *IdSet {
	res := NewIdSet()
	if set == nil {
		return res
	}
	for _, c := range set.order {
		ranges := set.clients[c].get()
		var out []Range
		if ex, ok := excludeRanges(exclude, c); !ok {
			out = slices.Clone(ranges)
		} else {
			out = diffRanges(ranges, ex)
		}
		if len(out) > 0 {
			res.set(c, &idRanges{ids: out})
		}
	}
	return res
}

func excludeRanges(exclude Ids, client uint64) ([]AttrRange, bool) {
	if exclude == nil {
		return nil, false
	}
	return exclude.attrRangesOf(client)
}

// IntersectIdSets is yjs 14's intersectSets with an IdSet first: a new set
// with the IDs both hold.
func IntersectIdSets(a *IdSet, b Ids) *IdSet {
	res := NewIdSet()
	if a == nil {
		return res
	}
	for _, c := range a.order {
		br, ok := excludeRanges(b, c)
		if !ok {
			continue
		}
		var out []Range
		forOverlaps(a.clients[c].get(), br, func(clock, length uint64, _ Range, _ AttrRange) {
			out = append(out, Range{clock, length})
		})
		if len(out) > 0 {
			res.set(c, &idRanges{ids: out})
		}
	}
	return res
}

// forOverlaps is the walk of yjs 14's _intersectSets: fn gets each
// nonempty overlap of a range of as with a range of bs.
func forOverlaps[A spanned](as []A, bs []AttrRange, fn func(clock, length uint64, a A, b AttrRange)) {
	for i, j := 0, 0; i < len(as) && j < len(bs); {
		a, b := as[i], bs[j]
		ac, al, bc, bl := clockOf(a), lenOf(a), b.Clock, b.Len
		clock := max(ac, bc)
		// yjs computes min(a.len - (clock - a.clock), b.len - (clock -
		// b.clock)) and keeps it when positive.
		if ae, be := ac+al, bc+bl; ae > clock && be > clock {
			fn(clock, min(ae, be)-clock, a, b)
		}
		if ac+al < bc+bl {
			i++
		} else {
			j++
		}
	}
}
