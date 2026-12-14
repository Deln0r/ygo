package types

import (
	"unicode/utf8"

	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/doc"
)

// Array is the user-facing wrapper around a positional Branch. The
// branch's Start linked list holds the document-order sequence; we
// count live (non-deleted, countable) items to translate user-facing
// positions to *Item references.
//
// Construct via NewArray; usually obtained as
// types.NewArray(d.Branch("name")).
//
// Array shares its underlying Branch with Map's possible usage of
// the same name — Map uses Branch.Map (string-keyed), Array uses
// Branch.Start (positional). The two surfaces operate on disjoint
// fields of the same Branch and may technically coexist, though in
// practice each root branch is used as one type.
type Array struct {
	branch *block.Branch
}

// NewArray wraps the given branch as an Array.
func NewArray(branch *block.Branch) *Array {
	return &Array{branch: branch}
}

// Branch returns the underlying *block.Branch for low-level access.
func (a *Array) Branch() *block.Branch { return a.branch }

// Len returns the number of live elements. O(1) — reads
// branch.BlockLen, which Item.Integrate (+countable.Len) and
// TransactionMut.Delete (-countable.Len) maintain.
//
// Per types-array.md finding 5: Map keys are excluded from
// BlockLen; the counter only tracks positional, countable, live
// items.
func (a *Array) Len() uint64 { return a.branch.BlockLen }

// Insert inserts a single value at idx. Convenience for
// InsertRange with a one-element slice.
//
// idx should be in [0, Len]. A larger idx appends the value after the
// last item of the list, deleted or not, as Push does; yjs throws
// instead.
func (a *Array) Insert(txn *doc.TransactionMut, idx uint64, value any) {
	a.InsertRange(txn, idx, []any{value})
}

// Push appends one or more values to the end of the array: after the
// last item of the list, deleted or not, as yjs typeListPushGenerics
// does. InsertRange at Len() puts them right after the last live
// element instead, before any trailing tombstones, as yjs insert(length)
// does; the difference shows when a tombstone at the end comes back
// through undo or meets a concurrent insert.
func (a *Array) Push(txn *doc.TransactionMut, values ...any) {
	if len(values) == 0 {
		return
	}
	shape := checkValues("Array.Push", values)
	last, _ := startFromMarker(a.branch, a.Len())
	if last == nil {
		last = a.branch.Start
	}
	for last != nil && last.Right != nil {
		last = last.Right
	}
	a.insertBetween(txn, a.Len(), last, nil, values, shape)
}

// InsertRange inserts every value at idx in order, as yjs
// typeListInsertGenericsAfter does: consecutive values packed into one
// ContentAny item, each []byte in a ContentBinary item of its own.
//
// The values are those Map.Set takes. Any other value panics with an error
// wrapping ErrUnsupportedValue before the document changes, nothing of the
// slice inserted (yjs keeps the values packed before a value it rejects,
// except before an undefined). ygo writes Undefined and BigInt at the top
// of the slice, which yjs rejects there and reads from a peer.
//
// Mid-block inserts trigger Store.SplitBlock to materialize a clean
// boundary at idx.
func (a *Array) InsertRange(txn *doc.TransactionMut, idx uint64, values []any) {
	if len(values) == 0 {
		return
	}
	shape := checkValues("Array.InsertRange", values)

	left, right := findInsertPosition(a.branch, txn, idx)
	a.insertBetween(txn, idx, left, right, values, shape)
}

// validValues returns values with anyval.Valid applied to each, copying the
// slice only when one of them changes, so the caller's slice is not modified.
func validValues(values []any) []any {
	var out []any
	for i, v := range values {
		if anyval.NeedsFix(v) {
			if out == nil {
				out = append([]any(nil), values...)
			}
			out[i] = anyval.Valid(v)
		}
	}
	if out == nil {
		return values
	}
	return out
}

// valuesShape is what checkValues found in the values to insert.
type valuesShape struct {
	bytes bool // some value is a []byte, packed in a ContentBinary item of its own
	fix   bool // anyval.Valid changes some value
}

// checkValues is mustWritable for each of values, in order, all of them
// checked before the caller changes anything, and in the same pass notes
// what the insert needs to know, so it does not walk the values again.
// A scalar the Any encoder writes as it is takes the switch alone: it can
// neither fail the check nor need a fix, except a string that is not
// valid UTF-8 (TestCheckValuesScalars keeps the list in step with
// anyval.CheckWritable and anyval.NeedsFix).
func checkValues(op string, values []any) (shape valuesShape) {
	for _, v := range values {
		switch x := v.(type) {
		case nil, bool, int, int32, int64, float32, float64, block.Undefined, block.BigInt:
			continue
		case string:
			if !utf8.ValidString(x) {
				shape.fix = true
			}
			continue
		case []byte:
			shape.bytes = true
			continue
		}
		mustWritable(op, v)
		if !shape.fix && anyval.NeedsFix(v) {
			shape.fix = true
		}
	}
	return shape
}

// insertBetween integrates values between left and right, at user index
// idx (for the search markers), as yjs typeListInsertGenericsAfter does:
// each run of values that are not []byte in one ContentAny item, each
// []byte in a ContentBinary item, every item after the one before it. An
// idx past the end is recorded as Len, where the items land. shape is
// checkValues' report on values.
func (a *Array) insertBetween(txn *doc.TransactionMut, idx uint64, left, right *block.Item, values []any, shape valuesShape) {
	idx = min(idx, a.Len())
	start := 0
	if shape.bytes {
		for i, v := range values {
			b, ok := v.([]byte)
			if !ok {
				continue
			}
			if start < i {
				left = a.insertItem(txn, idx, left, right, anyContent(values[start:i], shape.fix))
				idx += uint64(i - start)
			}
			left = a.insertItem(txn, idx, left, right, valueContent(b))
			idx++
			start = i + 1
		}
	}
	if start < len(values) {
		a.insertItem(txn, idx, left, right, anyContent(values[start:], shape.fix))
	}
}

// anyContent packs values into one ContentAny, anyval.Valid applied to
// each when fix says some value needs it (the caller's slice is not
// modified).
func anyContent(values []any, fix bool) block.Content {
	if fix {
		values = validValues(values)
	}
	anys := make([]block.Any, len(values))
	copy(anys, values)
	return block.Content{Kind: block.KindAny, Anys: anys}
}

// insertItem integrates one item of content between left and right at
// user index idx and returns it, the left neighbour of what follows.
func (a *Array) insertItem(txn *doc.TransactionMut, idx uint64, left, right *block.Item, content block.Content) *block.Item {
	var origin, rightOrigin *block.ID
	if left != nil {
		lid := left.LastID()
		origin = &lid
	}
	if right != nil {
		// Per types-array.md finding 4: array Items carry
		// right_origin = right.ID (Map sets it nil).
		rid := right.ID
		rightOrigin = &rid
	}

	clientID := txn.Doc().ClientID()
	clock := txn.Store().GetClock(clientID)

	item := &block.Item{
		ID:          block.ID{Client: clientID, Clock: clock},
		Len:         content.Len(block.OffsetUtf16),
		Origin:      origin,
		Left:        left,
		RightOrigin: rightOrigin,
		Right:       right,
		Content:     content,
		Parent:      block.Parent{Kind: block.ParentBranch, Branch: a.branch},
		// ParentSub: nil — positional, not map-key.
		Flags: block.FlagCountable,
	}

	txn.Store().PushBlock(item)
	if dropped := item.IntegrateTracked(txn); dropped {
		txn.Delete(item)
		return item
	}
	// Shift markers past the insertion point so they keep pointing
	// at the right user-facing index.
	a.branch.Markers.ShiftAfter(idx, item.Len)
	// Remember the just-inserted item so the next call near idx
	// short-circuits the walk.
	rememberMarker(a.branch, item, idx)
	return item
}

// Get returns the value at idx, or nil if idx is out of range or
// the underlying content kind is not unpacked by extractValueAt.
//
// O(N) over the linked list. Search markers help only when callers
// alternate Get with Insert/Delete near the same area; pure Get
// loops still walk from start (no marker write occurs here).
func (a *Array) Get(idx uint64) any {
	var counted uint64 = 0
	for cur := a.branch.Start; cur != nil; cur = cur.Right {
		if cur.IsDeleted() || !cur.IsCountable() {
			continue
		}
		if counted+cur.Len > idx {
			offset := idx - counted
			return extractValueAt(cur.Content, offset)
		}
		counted += cur.Len
	}
	return nil
}

// Delete removes length elements starting at idx. Items that
// straddle the [idx, idx+length) range are split via SplitBlock so
// the deletion lands on Item boundaries.
//
// length == 0 is a no-op. Out-of-range deletions clip to Len().
func (a *Array) Delete(txn *doc.TransactionMut, idx, length uint64) {
	if length == 0 {
		return
	}
	end := idx + length
	if end > a.Len() {
		end = a.Len()
	}
	if idx >= end {
		return
	}
	defer a.branch.Markers.ShrinkAfter(idx, end-idx)

	var counted uint64 = 0
	cur := a.branch.Start
	for cur != nil && counted < end {
		if cur.IsDeleted() || !cur.IsCountable() {
			cur = cur.Right
			continue
		}

		blockStart := counted
		blockEnd := counted + cur.Len

		if blockEnd <= idx {
			counted = blockEnd
			cur = cur.Right
			continue
		}
		if blockStart >= end {
			break
		}

		// Block overlaps the delete range. Split at start boundary
		// if needed.
		if blockStart < idx {
			right := txn.Store().SplitBlock(cur, idx-blockStart)
			if right == nil {
				// Should not happen for valid offset; guard anyway.
				cur = cur.Right
				continue
			}
			counted = idx
			cur = right
			blockStart = counted
			blockEnd = counted + cur.Len
		}

		// Split at end boundary if the block extends past `end`.
		if blockEnd > end {
			if right := txn.Store().SplitBlock(cur, end-blockStart); right == nil {
				// Defensive.
				return
			}
			blockEnd = end
		}

		// Now [blockStart, blockEnd) ⊆ [idx, end). Delete cur and
		// advance.
		next := cur.Right
		txn.Delete(cur)
		counted = blockEnd
		cur = next
	}
}

// Range visits live elements in document order. The callback returns
// false to stop early. For ContentAny items with Len > 1 (squashed
// runs from InsertRange / Push) each element is yielded individually.
func (a *Array) Range(fn func(idx uint64, value any) bool) {
	var idx uint64
	for cur := a.branch.Start; cur != nil; cur = cur.Right {
		if cur.IsDeleted() || !cur.IsCountable() {
			continue
		}
		for offset := uint64(0); offset < cur.Len; offset++ {
			v := extractValueAt(cur.Content, offset)
			if !fn(idx, v) {
				return
			}
			idx++
		}
	}
}

// ToSlice materializes the array into a fresh []any. Convenience
// for tests; production callers should prefer Range to avoid the
// allocation.
func (a *Array) ToSlice() []any {
	out := make([]any, 0, a.Len())
	a.Range(func(_ uint64, v any) bool {
		out = append(out, v)
		return true
	})
	return out
}

// findInsertPosition resolves the user-facing index to the (left,
// right) neighbour pair that the YATA integrate algorithm needs.
//
// Walks branch.Start counting live, countable items. If idx lands
// mid-block, calls Store.SplitBlock to materialize a clean boundary
// and returns the (truncated-left, new-right) halves.
//
// Edge cases:
//   - idx == 0: left = nil, right = branch.Start (which may itself
//     be a deleted item; YATA preserves links through tombstones).
//   - idx == Len(): left = last item in linked list (live or
//     deleted, since YATA needs the immediate-list neighbour, not
//     the last live one), right = nil.
//   - idx > Len(): clipped to Len() (treated as append).
//
// Per types-array.md finding 2: this is the eager-split flavour —
// we split immediately rather than deferring via a rel cursor.
//
// Search-marker fast path: if branch.Markers has a marker whose
// Index is closer to idx than the linear-from-start walk would
// be, start the walk from that marker instead. Successful walks
// add a fresh marker at the landing position to amortize the
// cost across subsequent calls near the same area (the B4 trace
// motivator).
func findInsertPosition(branch *block.Branch, txn *doc.TransactionMut, idx uint64) (*block.Item, *block.Item) {
	if idx == 0 {
		return nil, branch.Start
	}

	startItem, startIdx := startFromMarker(branch, idx)

	counted := startIdx
	lastSeen := startItem
	cur := startItem
	if cur == nil {
		cur = branch.Start
	}
	// Marker boundary case: marker said "cur starts at counted" and
	// caller wants idx == counted. Without this guard the walk falls into
	// the `counted+cur.Len > idx` branch and tries to split cur at offset
	// 0, which corrupts the linked list. The new item goes right after the
	// last live element before cur, ahead of any tombstones, where a walk
	// from the start puts it and where yjs typeListInsertGenerics puts it
	// (n = n.prev, the previous undeleted item).
	if cur != nil && counted == idx {
		p := cur.Left
		for p != nil && p.IsDeleted() {
			p = p.Left
		}
		if p == nil {
			return nil, branch.Start
		}
		return p, p.Right
	}
	for ; cur != nil; cur = cur.Right {
		lastSeen = cur
		if cur.IsDeleted() || !cur.IsCountable() {
			continue
		}
		if counted+cur.Len == idx {
			rememberMarker(branch, cur.Right, idx)
			return cur, cur.Right
		}
		if counted+cur.Len > idx {
			splitOffset := idx - counted
			right := txn.Store().SplitBlock(cur, splitOffset)
			if right == nil {
				return cur, cur.Right
			}
			rememberMarker(branch, right, idx)
			return cur, right
		}
		counted += cur.Len
	}

	return lastSeen, nil
}

// startFromMarker picks the starting point for a forward position walk
// to idx: an item and the number of live countable units before it,
// which is at most idx. It starts from the marker nearest idx. A marker
// at or before idx is returned as it is. From a marker past idx it walks
// left to the live countable item that starts at or before idx, as yjs
// findMarker does, when that is closer than idx itself; otherwise the
// walk starts at branch.Start (nil, 0).
func startFromMarker(branch *block.Branch, idx uint64) (*block.Item, uint64) {
	if branch.Markers == nil {
		return nil, 0
	}
	mk := branch.Markers.Nearest(idx)
	if mk == nil || mk.Item == nil || mk.Index == 0 {
		return nil, 0
	}
	if mk.Index <= idx {
		branch.Markers.Touch(mk)
		return mk.Item, mk.Index
	}
	if mk.Index-idx >= idx {
		return nil, 0
	}
	p, pidx := mk.Item, mk.Index
	for pidx > idx {
		p = p.Left
		if p == nil {
			return nil, 0
		}
		if !p.IsDeleted() && p.IsCountable() {
			if p.Len > pidx {
				return nil, 0
			}
			pidx -= p.Len
		}
	}
	branch.Markers.Touch(mk)
	return p, pidx
}

// rememberMarker records the (item, idx) pair so the next call
// with a target near idx can short-circuit the walk. Allocates
// branch.Markers lazily.
func rememberMarker(branch *block.Branch, item *block.Item, idx uint64) {
	if item == nil || idx == 0 {
		return
	}
	if branch.Markers == nil {
		branch.Markers = block.NewMarkerList()
	}
	branch.Markers.Add(item, idx)
}

// extractValueAt returns the offset-th element of c. For
// ContentAny (the variant we emit from Insert/InsertRange) this is
// Anys[offset]. ContentString uses byte indexing as a placeholder
// pending the Text type's UTF-16 storage decision; ContentBinary
// returns the whole []byte at offset 0 (it's a single-element
// variant). ContentType returns the wrapped nested *Map/*Array/*Text
// at offset 0 (Len == 1 always for KindType items). Other kinds
// return nil.
func extractValueAt(c block.Content, offset uint64) any {
	switch c.Kind {
	case block.KindAny:
		if offset < uint64(len(c.Anys)) {
			return c.Anys[offset]
		}
	case block.KindString:
		if offset < uint64(len(c.Str)) {
			return string(c.Str[offset])
		}
	case block.KindBinary:
		if offset == 0 {
			return c.Bytes
		}
	case block.KindType, block.KindDoc:
		// A shared type (XML nodes included) or a subdocument handle, as
		// Map.Get reads one.
		if offset != 0 {
			return nil
		}
		return extractValue(c)
	}
	return nil
}

// InsertMap inserts a freshly-constructed nested Map at idx and
// returns the wrapper. Per docs/yrs-port-notes/nested-types.md §6.
//
// Like InsertRange, an idx past Len appends; the new Map element
// occupies one slot (Len contribution = 1).
func (a *Array) InsertMap(txn *doc.TransactionMut, idx uint64) *Map {
	inner := &block.Branch{
		TypeRef: block.TypeRefMap,
		Map:     map[string]*block.Item{},
	}
	a.insertNested(txn, idx, inner)
	return &Map{branch: inner}
}

// InsertArray inserts a freshly-constructed nested Array at idx.
func (a *Array) InsertArray(txn *doc.TransactionMut, idx uint64) *Array {
	inner := &block.Branch{TypeRef: block.TypeRefArray}
	a.insertNested(txn, idx, inner)
	return &Array{branch: inner}
}

// InsertText inserts a freshly-constructed nested Text at idx
// (plain-text only).
func (a *Array) InsertText(txn *doc.TransactionMut, idx uint64) *Text {
	inner := &block.Branch{TypeRef: block.TypeRefText}
	a.insertNested(txn, idx, inner)
	return &Text{branch: inner}
}

// InsertSubdoc inserts a reference to sub at idx, which becomes a
// subdocument of the array's document, as yjs array.insert(idx, [doc]):
// see Map.SetSubdoc for the options and the events. It returns
// ErrSubdocInUse, changing nothing, when sub is already a reference (here
// or in another document), was one, or is the parent.
func (a *Array) InsertSubdoc(txn *doc.TransactionMut, idx uint64, sub *doc.Doc) error {
	if err := txn.Doc().ClaimSubdoc(sub); err != nil {
		return err
	}
	left, right := findInsertPosition(a.branch, txn, idx)
	// Past the end the reference goes last, as Insert does; the search
	// marker gets the index it lands at.
	a.insertItem(txn, min(idx, a.Len()), left, right, doc.SubdocContent(sub))
	return nil
}

// GetDoc returns the subdocument referenced at idx, or (nil, false) when
// the element there is not a subdocument reference. The handle is the
// reference's own (Get gives the same); d is not used and stays for
// symmetry with Map.GetDoc.
func (a *Array) GetDoc(d *doc.Doc, idx uint64) (*doc.Doc, bool) {
	sub, ok := a.Get(idx).(*doc.Doc)
	return sub, ok
}

// insertNested is the shared scaffolding for InsertMap/InsertArray/
// InsertText: build an Item with KindType content at position idx
// and integrate. Item.Integrate KindType arm wires Branch.Item back
// to the Item.
func (a *Array) insertNested(txn *doc.TransactionMut, idx uint64, inner *block.Branch) {
	left, right := findInsertPosition(a.branch, txn, idx)
	idx = min(idx, a.Len())

	var origin, rightOrigin *block.ID
	if left != nil {
		lid := left.LastID()
		origin = &lid
	}
	if right != nil {
		rid := right.ID
		rightOrigin = &rid
	}

	clientID := txn.Doc().ClientID()
	clock := txn.Store().GetClock(clientID)

	item := &block.Item{
		ID:          block.ID{Client: clientID, Clock: clock},
		Len:         1,
		Origin:      origin,
		Left:        left,
		RightOrigin: rightOrigin,
		Right:       right,
		Content:     block.Content{Kind: block.KindType, Branch: inner},
		Parent:      block.Parent{Kind: block.ParentBranch, Branch: a.branch},
		Flags:       block.FlagCountable,
	}

	txn.Store().PushBlock(item)
	if dropped := item.IntegrateTracked(txn); dropped {
		txn.Delete(item)
		return
	}
	a.branch.Markers.ShiftAfter(idx, item.Len)
	rememberMarker(a.branch, item, idx)
}
