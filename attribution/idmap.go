package attribution

import (
	"slices"
	"sort"
)

// AttrRange is a run of clocks of one client with the attributes it has,
// yjs 14's AttrRange. In IdMap.Slice a part the map does not cover has nil
// Attrs, which is not the same as an empty list.
type AttrRange struct {
	Clock, Len uint64
	Attrs      []*Attribute
}

// attrRanges is yjs 14's AttrRanges: ranges added in any order; a read
// sorts them, splits overlapping ones and joins their attributes, and
// merges touching ones with the same attributes.
type attrRanges struct {
	ids    []AttrRange
	sorted bool
}

func (r *attrRanges) add(clock, length uint64, attrs []*Attribute) {
	if length == 0 {
		return
	}
	r.sorted = false
	r.ids = append(r.ids, AttrRange{clock, length, attrs})
}

// get is AttrRanges.getIds.
func (r *attrRanges) get() []AttrRange {
	if r.sorted {
		return r.ids
	}
	r.sorted = true
	ids := r.ids
	sort.SliceStable(ids, func(a, b int) bool { return ids[a].Clock < ids[b].Clock })
	for i := 0; i < len(ids)-1; {
		rg, next := ids[i], ids[i+1]
		if rg.Clock < next.Clock {
			if rg.Clock+rg.Len > next.Clock {
				diff := next.Clock - rg.Clock
				ids[i] = AttrRange{rg.Clock, diff, rg.Attrs}
				ids = slices.Insert(ids, i+1, AttrRange{next.Clock, rg.Len - diff, rg.Attrs})
			}
			i++
			continue
		}
		// rg.Clock == next.Clock: the shorter length gets both attribute
		// lists, the rest of the longer goes back in clock order.
		larger := next
		if rg.Len > next.Len {
			larger = rg
		}
		smaller := min(rg.Len, next.Len)
		ids[i] = AttrRange{rg.Clock, smaller, joinAttrs(rg.Attrs, next.Attrs)}
		if rg.Len == next.Len {
			ids = slices.Delete(ids, i+1, i+2)
		} else {
			ids[i+1] = AttrRange{rg.Clock + smaller, larger.Len - smaller, larger.Attrs}
			bubbleByClock(ids, i+1)
		}
		if smaller == 0 {
			i++
		}
	}
	for len(ids) > 0 && ids[0].Len == 0 {
		ids = slices.Delete(ids, 0, 1)
	}
	j := 1
	for i := 1; i < len(ids); i++ {
		left, right := ids[j-1], ids[i]
		if left.Clock+left.Len == right.Clock && attrsEqual(left.Attrs, right.Attrs) {
			ids[j-1] = AttrRange{left.Clock, left.Len + right.Len, left.Attrs}
		} else if right.Len != 0 {
			ids[j] = right
			j++
		}
	}
	switch {
	case len(ids) == 0:
	case ids[j-1].Len == 0:
		ids = ids[:j-1]
	default:
		ids = ids[:j]
	}
	r.ids = ids
	return ids
}

// bubbleByClock is lib0's array.bubblesortItem by clock: the item at i
// moves right past items with a smaller clock, or else left past items
// with a larger one.
func bubbleByClock(arr []AttrRange, i int) {
	n, j := arr[i], i
	for j+1 < len(arr) && n.Clock > arr[j+1].Clock {
		arr[j] = arr[j+1]
		j++
		arr[j] = n
	}
	if i == j && j > 0 {
		for j > 0 && arr[j-1].Clock > n.Clock {
			arr[j] = arr[j-1]
			j--
			arr[j] = n
		}
	}
}

// hasAttr is yjs's idmapAttrsHas: by identity.
func hasAttr(attrs []*Attribute, a *Attribute) bool { return slices.Contains(attrs, a) }

// attrSet is a membership test over a list: a scan for a short one, a set
// for a long one, so that comparing and joining long lists (which decoded
// bytes can hold) stays linear. The answers are hasAttr's.
type attrSet struct {
	list []*Attribute
	set  map[*Attribute]struct{}
}

func newAttrSet(list []*Attribute) attrSet {
	s := attrSet{list: list}
	if len(list) > 16 {
		s.set = make(map[*Attribute]struct{}, len(list))
		for _, a := range list {
			s.set[a] = struct{}{}
		}
	}
	return s
}

func (s attrSet) has(a *Attribute) bool {
	if s.set != nil {
		_, ok := s.set[a]
		return ok
	}
	return hasAttr(s.list, a)
}

// attrsEqual is yjs's idmapAttrsEqual: the same length and every one of a
// in b (so [x, x] equals [x, y]).
func attrsEqual(a, b []*Attribute) bool {
	if len(a) != len(b) {
		return false
	}
	in := newAttrSet(b)
	for _, x := range a {
		if !in.has(x) {
			return false
		}
	}
	return true
}

// joinAttrs is yjs's idmapAttrRangeJoin: a, then those of b not in a.
func joinAttrs(a, b []*Attribute) []*Attribute {
	out := slices.Clip(slices.Clone(a))
	if out == nil {
		out = []*Attribute{}
	}
	in := newAttrSet(a)
	for _, x := range b {
		if !in.has(x) {
			out = append(out, x)
		}
	}
	return out
}

// registry is an IdMap's attrs and attrsH: the attributes it holds and,
// by fingerprint, the one it hands out for that fact. DiffIdMap's result
// shares its source's, as in yjs.
type registry struct {
	held  map[*Attribute]struct{}
	byFP  map[[16]byte]*Attribute
	order []*Attribute // held in the order added
}

func newRegistry() *registry {
	return &registry{held: map[*Attribute]struct{}{}, byFP: map[[16]byte]*Attribute{}}
}

func (g *registry) hold(a *Attribute) {
	if _, ok := g.held[a]; !ok {
		g.held[a] = struct{}{}
		g.order = append(g.order, a)
	}
}

// ensure is yjs's _ensureAttrs: an attribute the map holds stays itself;
// another becomes the one registered for its fingerprint, or is
// registered. The list keeps its length and order.
func (g *registry) ensure(attrs []*Attribute) []*Attribute {
	out := make([]*Attribute, len(attrs))
	for i, a := range attrs {
		if _, ok := g.held[a]; ok {
			out[i] = a
			continue
		}
		fp := a.Fingerprint()
		if b, ok := g.byFP[fp]; ok {
			out[i] = b
			continue
		}
		g.byFP[fp] = a
		g.hold(a)
		out[i] = a
	}
	return out
}

// IdMap maps item IDs to the attributes they have, yjs 14's IdMap: for
// each client, ranges of clocks with an attribute list. Ranges may be
// added in any order and may overlap; a read splits overlapping ranges
// and joins their lists.
//
// Experimental: follows yjs 14.0.0-16 (see the package documentation).
type IdMap struct {
	clients map[uint64]*attrRanges
	order   []uint64
	reg     *registry
}

// NewIdMap returns an empty IdMap.
func NewIdMap() *IdMap {
	return &IdMap{clients: map[uint64]*attrRanges{}, reg: newRegistry()}
}

func (m *IdMap) init() {
	if m.clients == nil {
		m.clients = map[uint64]*attrRanges{}
	}
	if m.reg == nil {
		m.reg = newRegistry()
	}
}

func (m *IdMap) set(client uint64, r *attrRanges) {
	m.init()
	if _, ok := m.clients[client]; !ok {
		m.order = append(m.order, client)
	}
	m.clients[client] = r
}

// freeze sorts, splits and merges every client's ranges, so that later
// reads do not (a read does it lazily, which is a write).
func (m *IdMap) freeze() {
	if m == nil {
		return
	}
	for _, r := range m.clients {
		r.get()
	}
}

// IsEmpty reports whether the map has no client.
func (m *IdMap) IsEmpty() bool { return m == nil || len(m.clients) == 0 }

// Clients returns the map's clients in the order first added.
func (m *IdMap) Clients() []uint64 {
	if m == nil {
		return nil
	}
	return slices.Clone(m.order)
}

// Ranges returns client's ranges, split, joined and merged, as a copy.
// The attribute lists are shared: do not change them.
func (m *IdMap) Ranges(client uint64) []AttrRange {
	if m == nil || m.clients[client] == nil {
		return nil
	}
	return slices.Clone(m.clients[client].get())
}

// Attributes returns the attributes the map holds, in the order it took
// them.
func (m *IdMap) Attributes() []*Attribute {
	if m == nil || m.reg == nil {
		return nil
	}
	return slices.Clone(m.reg.order)
}

// Has reports whether the map covers the ID (client, clock).
func (m *IdMap) Has(client, clock uint64) bool {
	if m == nil || m.clients[client] == nil {
		return false
	}
	_, ok := findRange(m.clients[client].get(), clock)
	return ok
}

// Add adds the range [clock, clock+length) of client with attrs. Each
// attribute becomes the one the map holds for its fingerprint; the list
// keeps its length and order. A zero length adds nothing.
func (m *IdMap) Add(client, clock, length uint64, attrs []*Attribute) {
	if length == 0 {
		return
	}
	m.init()
	attrs = m.reg.ensure(attrs)
	if r := m.clients[client]; r != nil {
		r.add(clock, length, attrs)
		return
	}
	m.set(client, &attrRanges{ids: []AttrRange{{clock, length, attrs}}})
}

// Delete removes the range [clock, clock+length) of client.
func (m *IdMap) Delete(client, clock, length uint64) {
	if m == nil {
		return
	}
	r := m.clients[client]
	if r == nil || length == 0 {
		return
	}
	ids, empty := deleteRange(r.get(), clock, length)
	if empty {
		delete(m.clients, client)
		m.order = slices.DeleteFunc(m.order, func(c uint64) bool { return c == client })
		return
	}
	r.ids = ids
}

// Slice is yjs 14's IdMap.slice: the span [clock, clock+length) of client
// cut where the map's ranges start and end, each part with its attributes,
// nil where the map does not cover it. A zero length gives one zero-length
// part with nil attributes.
func (m *IdMap) Slice(client, clock, length uint64) []AttrRange {
	var res []AttrRange
	if m != nil && m.clients[client] != nil {
		ranges := m.clients[client].get()
		prevEnd := clock
		for i := rangeStart(ranges, clock); i < len(ranges); i++ {
			c, l, ok := clip(ranges[i].Clock, ranges[i].Len, clock, length)
			if !ok {
				break
			}
			if prevEnd < c {
				res = append(res, AttrRange{prevEnd, c - prevEnd, nil})
			}
			res = append(res, AttrRange{c, l, ranges[i].Attrs})
			prevEnd = c + l
		}
	}
	if len(res) == 0 {
		return []AttrRange{{clock, length, nil}}
	}
	if last := res[len(res)-1]; last.Clock+last.Len < clock+length {
		end := last.Clock + last.Len
		res = append(res, AttrRange{end, clock + length - end, nil})
	}
	return res
}

// ForEach calls fn for each range, client by client in the order first
// added.
func (m *IdMap) ForEach(fn func(client uint64, r AttrRange)) {
	if m == nil {
		return
	}
	for _, c := range slices.Clone(m.order) {
		if r := m.clients[c]; r != nil {
			for _, rg := range r.get() {
				fn(c, rg)
			}
		}
	}
}

func (m *IdMap) attrRangesOf(client uint64) ([]AttrRange, bool) {
	if m == nil || m.clients[client] == nil {
		return nil, false
	}
	return m.clients[client].get(), true
}

// IdMapFromIdSet is yjs 14's createIdMapFromIdSet: every range of set with
// attrs, each attribute registered once (a repeated one is dropped from
// the list).
func IdMapFromIdSet(set *IdSet, attrs []*Attribute) *IdMap {
	m := NewIdMap()
	attrs = m.reg.ensure(attrs)
	checked := []*Attribute{}
	seen := map[*Attribute]bool{}
	for _, a := range attrs {
		if !seen[a] {
			seen[a] = true
			checked = append(checked, a)
		}
	}
	if set == nil {
		return m
	}
	for _, c := range set.order {
		ids := set.clients[c].get()
		out := make([]AttrRange, len(ids))
		for i, r := range ids {
			out[i] = AttrRange{r.Clock, r.Len, checked}
		}
		m.set(c, &attrRanges{ids: out, sorted: true})
	}
	return m
}

// MergeIdMaps is yjs 14's mergeIdMaps: a new map with every range of the
// maps, each attribute replaced by the one the new map registers for its
// fingerprint, so equal facts from different maps become one.
func MergeIdMaps(maps ...*IdMap) *IdMap {
	merged := NewIdMap()
	mapper := map[*Attribute]*Attribute{}
	for k, src := range maps {
		if src == nil {
			continue
		}
		for _, c := range src.order {
			if _, done := merged.clients[c]; done {
				continue
			}
			ids := slices.Clone(src.clients[c].get())
			for _, next := range maps[k+1:] {
				if next != nil && next.clients[c] != nil {
					ids = append(ids, next.clients[c].get()...)
				}
			}
			for i, r := range ids {
				attrs := make([]*Attribute, len(r.Attrs))
				for j, a := range r.Attrs {
					b, ok := mapper[a]
					if !ok {
						b = merged.reg.ensure([]*Attribute{a})[0]
						mapper[a] = b
					}
					attrs[j] = b
				}
				ids[i] = AttrRange{r.Clock, r.Len, attrs}
			}
			merged.set(c, &attrRanges{ids: ids})
		}
	}
	return merged
}

// InsertIntoIdMap is yjs 14's insertIntoIdMap: src's ranges added to dest
// with src's attribute objects as they are (not registered with dest). A
// client dest does not have yet takes src's ranges as held, marked sorted.
func InsertIntoIdMap(dest, src *IdMap) {
	if src == nil {
		return
	}
	dest.init()
	for _, c := range src.order {
		if tr := dest.clients[c]; tr != nil {
			tr.ids = append(tr.get(), src.clients[c].get()...)
			tr.sorted = false
		} else {
			dest.set(c, &attrRanges{ids: slices.Clone(src.clients[c].ids), sorted: true})
		}
	}
}

// DiffIdMap is yjs 14's diffIdMap: a new map with the parts of m's ranges
// that exclude does not cover, by ID only, sharing m's attribute registry.
func DiffIdMap(m *IdMap, exclude Ids) *IdMap {
	res := NewIdMap()
	if m == nil {
		return res
	}
	m.init()
	res.reg = m.reg
	for _, c := range m.order {
		ranges := m.clients[c].get()
		var out []AttrRange
		if ex, ok := excludeRanges(exclude, c); !ok {
			out = slices.Clone(ranges)
		} else {
			out = diffRanges(ranges, ex)
		}
		if len(out) > 0 {
			res.set(c, &attrRanges{ids: out})
		}
	}
	return res
}

// IntersectIdMaps is yjs 14's intersectSets with an IdMap first: a new map
// with the IDs both cover, each overlap with a's attributes followed by
// b's (none when b is an IdSet), so intersecting a map with itself doubles
// every list. As in yjs the new map registers none of them.
func IntersectIdMaps(a *IdMap, b Ids) *IdMap {
	res := NewIdMap()
	if a == nil {
		return res
	}
	for _, c := range a.order {
		br, ok := excludeRanges(b, c)
		if !ok {
			continue
		}
		var out []AttrRange
		forOverlaps(a.clients[c].get(), br, func(clock, length uint64, x AttrRange, y AttrRange) {
			attrs := append(slices.Clip(slices.Clone(x.Attrs)), y.Attrs...)
			if attrs == nil {
				attrs = []*Attribute{}
			}
			out = append(out, AttrRange{clock, length, attrs})
		})
		if len(out) > 0 {
			res.set(c, &attrRanges{ids: out})
		}
	}
	return res
}

// FilterIdMap returns a new map with the ranges of m whose attributes keep
// says to keep. yjs 14.0.0-16 has no such function; reearth/ygo's
// FilterIDMap does the same.
func FilterIdMap(m *IdMap, keep func(attrs []*Attribute) bool) *IdMap {
	res := NewIdMap()
	m.ForEach(func(client uint64, r AttrRange) {
		if keep(r.Attrs) {
			res.Add(client, r.Clock, r.Len, r.Attrs)
		}
	})
	return res
}
