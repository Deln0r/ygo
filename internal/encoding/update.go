package encoding

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/lib0"
	"github.com/Deln0r/ygo/internal/store"
)

// BlockKind discriminates the three on-the-wire block variants:
// regular Item, GC tombstone range, Skip range.
type BlockKind uint8

const (
	WireBlockItem BlockKind = 0
	WireBlockGC   BlockKind = 1
	WireBlockSkip BlockKind = 2
)

// Block is one block-shaped record inside an Update. For WireBlockItem
// the Item field carries the parsed *block.Item with Origin /
// RightOrigin set but Left / Right nil (Repair fixes those at apply
// time). For WireBlockGC and WireBlockSkip only ID and Len matter.
type Block struct {
	Kind BlockKind
	// read marks an item of a merge's store stream (buildMergePlan): it is
	// written as yjs's update reader leaves an item, which takes the key
	// only from an item without origins. Set instead of a copy without
	// ParentSub, since the store's items must not change.
	read bool
	Item *block.Item // WireBlockItem
	ID   block.ID    // WireBlockGC, WireBlockSkip
	Len  uint64      // WireBlockGC, WireBlockSkip
}

// Update is the parsed-but-not-yet-applied form of a V1 wire update.
// Blocks groups records by client; per-client lists are stored in
// emission order (clock-ascending within a client).
type Update struct {
	Blocks    map[uint64][]Block
	DeleteSet *IdSet
}

// NewUpdate returns an empty Update.
func NewUpdate() *Update {
	return &Update{
		Blocks:    map[uint64][]Block{},
		DeleteSet: NewIdSet(),
	}
}

// EncodeStateAsUpdate returns the V1 wire bytes for the doc's full
// state — equivalent to encoding against an empty remote state vector.
// The caller may pass an existing transaction for read access; if nil
// a fresh ReadTxn is acquired and released.
//
// It leaves the pending buffer out: the store's state alone, as a
// transaction's update and a snapshot hold it. ygo.EncodeStateAsUpdate
// includes it (EncodeStateAsUpdateWithPending), as yjs does.
func EncodeStateAsUpdate(d *doc.Doc) []byte {
	txn := d.ReadTxn()
	defer txn.Close()
	return EncodeDiff(d, txn, nil)
}

// EncodeDiff returns the V1 wire bytes for the blocks the local doc
// has that the remote doc (per remoteSV) does not. A nil remoteSV is
// treated as the empty SV — emit everything.
//
// Mirrors yjs writeStateAsUpdate: the structs from writeClientsStructs
// (each client from the remote's clock, the first struct cut at that
// clock) and the delete set of the whole store.
func EncodeDiff(d *doc.Doc, txn *doc.Transaction, remoteSV store.StateVector) []byte {
	bs := txn.Store()
	buf := writeClientsStructs(nil, bs, remoteSV)
	ds := buildDeleteSetFromStore(bs)
	return ds.Encode(buf)
}

// clientRun is one client's part of an update: its structs from clock
// on, where clock falls inside the cell at list index idx.
type clientRun struct {
	client uint64
	clock  uint64
	list   *store.ClientBlockList
	idx    int
}

// diffRuns returns a run for every client whose local clock is ahead of
// remoteSV, starting at the remote's clock (yjs writeStructs: never
// before the client's first struct). Runs are in DESCENDING clientID
// order, as yjs writeClientsStructs sorts them ("heavily improves the
// conflict algorithm").
func diffRuns(bs *store.BlockStore, remoteSV store.StateVector) []clientRun {
	runs := make([]clientRun, 0, bs.ClientCount())
	bs.RangeClients(func(c uint64, list *store.ClientBlockList) {
		runs = appendRun(runs, c, list, remoteSV[c])
	})
	sortRuns(runs)
	return runs
}

// runsSince is diffRuns against the state vector a transaction started
// from: only the clients whose clock moved since (store.ChangedSince)
// can be ahead of it, so the others are not looked at. The live clocks
// are read, as yjs writeClientsStructs(store, beforeState) reads the
// store when the update is encoded.
func runsSince(bs *store.BlockStore, before *store.SVSnap) []clientRun {
	var runs []clientRun
	bs.ChangedSince(before, func(c, from, _ uint64) bool {
		runs = appendRun(runs, c, bs.GetClient(c), from)
		return true
	})
	sortRuns(runs)
	return runs
}

// appendRun adds client c's run from clock from, when its list has
// structs past it.
func appendRun(runs []clientRun, c uint64, list *store.ClientBlockList, from uint64) []clientRun {
	if list == nil || list.Len() == 0 || list.Clock() <= from {
		return runs
	}
	first, _ := list.Get(0)
	clock := max(from, first.ClockStart())
	idx, ok := list.FindPivot(clock)
	if !ok {
		return runs
	}
	return append(runs, clientRun{client: c, clock: clock, list: list, idx: idx})
}

// sortRuns puts runs in descending client order, as yjs writes them.
func sortRuns(runs []clientRun) {
	slices.SortFunc(runs, func(a, b clientRun) int { return cmp.Compare(b.client, a.client) })
}

// writeClientsStructs appends the struct section of an update holding
// everything the store has beyond remoteSV. Mirrors yjs
// writeClientsStructs / writeStructs: per client the struct count, the
// client, the first clock, then the first struct written from that
// clock (encodeCellFrom) and the rest whole.
func writeClientsStructs(buf []byte, bs *store.BlockStore, remoteSV store.StateVector) []byte {
	return writeRuns(buf, diffRuns(bs, remoteSV))
}

// writeRuns appends the struct section holding runs.
func writeRuns(buf []byte, runs []clientRun) []byte {
	buf = lib0.WriteVarUint(buf, uint64(len(runs)))
	for _, run := range runs {
		buf = lib0.WriteVarUint(buf, uint64(run.list.Len()-run.idx))
		buf = lib0.WriteVarUint(buf, run.client)
		buf = lib0.WriteVarUint(buf, run.clock)
		first, _ := run.list.Get(run.idx)
		buf = encodeCellFrom(buf, first, run.clock-first.ClockStart())
		for i := run.idx + 1; i < run.list.Len(); i++ {
			cell, _ := run.list.Get(i)
			buf = encodeCell(buf, cell)
		}
	}
	return buf
}

// encodeCellFrom writes cell as if it began offset clocks later, the
// way yjs GC.write / Item.write(encoder, offset) write the first struct
// of a client run: a GC range shortened by offset, an item cut by
// itemFrom.
func encodeCellFrom(buf []byte, cell store.BlockCell, offset uint64) []byte {
	if offset == 0 {
		return encodeCell(buf, cell)
	}
	switch cell.Kind {
	case store.CellKindGC:
		buf = lib0.WriteVarUint(buf, uint64(0)) // BLOCK_GC_REF_NUMBER
		return lib0.WriteVarUint(buf, cell.GC.Len()-offset)
	case store.CellKindItem:
		return encodeItem(buf, itemFrom(cell.Item, offset))
	default:
		panic(fmt.Sprintf("encoding.encodeCellFrom: unknown cell kind %d", cell.Kind))
	}
}

// itemFrom returns a copy of it holding only its clocks from offset on,
// as yjs Item.write(encoder, offset) writes it: the origin becomes the
// clock just before (so the parent is not written) and the content
// drops its first offset elements. A string cut inside a surrogate
// pair starts with U+FFFD, as the lone half yjs writes encodes. The
// store's item is not modified: Content.Split only reassigns the
// copy's string and slice headers.
func itemFrom(it *block.Item, offset uint64) *block.Item {
	cp := *it
	if err := sliceWireItemRight(&cp, offset); err != nil {
		panic(fmt.Sprintf("encoding.itemFrom: cannot write %v from offset %d: %v", it.ID, offset, err))
	}
	return &cp
}

// encodeCell writes one whole cell's wire record (info byte +
// conditional fields + content). encodeCellFrom writes a cell from an
// offset.
func encodeCell(buf []byte, cell store.BlockCell) []byte {
	switch cell.Kind {
	case store.CellKindGC:
		buf = lib0.WriteVarUint(buf, uint64(0)) // BLOCK_GC_REF_NUMBER
		return lib0.WriteVarUint(buf, cell.GC.Len())
	case store.CellKindItem:
		return encodeItem(buf, cell.Item)
	default:
		panic(fmt.Sprintf("encoding.encodeCell: unknown cell kind %d", cell.Kind))
	}
}

// encodeItem writes a full Item record (no slicing).
func encodeItem(buf []byte, it *block.Item) []byte {
	return encodeItemInfo(buf, it, it.Info())
}

// readInfo is the info byte of it as yjs's update reader leaves the item
// (Block.read): one with an origin or a right origin has no key, so no key
// bit.
func readInfo(it *block.Item) byte {
	info := it.Info()
	if info&(block.InfoHasOrigin|block.InfoHasRightOrigin) != 0 {
		info &^= block.InfoHasParentSub
	}
	return info
}

// encodeItemInfo writes it with the given info byte, which differs from
// it.Info() only in the key bit (readInfo).
func encodeItemInfo(buf []byte, it *block.Item, info byte) []byte {
	cantCopyParentInfo := info&(block.InfoHasOrigin|block.InfoHasRightOrigin) == 0
	buf = append(buf, info)
	if it.Origin != nil {
		buf = encodeID(buf, *it.Origin)
	}
	if it.RightOrigin != nil {
		buf = encodeID(buf, *it.RightOrigin)
	}
	if cantCopyParentInfo {
		switch it.Parent.Kind {
		case block.ParentBranch:
			b := it.Parent.Branch
			if b == nil {
				panic("encoding.encodeItem: ParentBranch with nil Branch")
			}
			if b.Item != nil {
				// Nested branch — emit as parent-by-ID.
				buf = append(buf, 0x00) // parent_info: false
				buf = encodeID(buf, b.Item.ID)
			} else if b.Root || b.Name != "" {
				// Root branch — emit by name, which can be empty.
				buf = append(buf, 0x01) // parent_info: true
				buf = lib0.WriteVarString(buf, b.Name)
			} else {
				panic("encoding.encodeItem: ParentBranch with neither nested item nor root name")
			}
		case block.ParentNamed:
			buf = append(buf, 0x01)
			buf = lib0.WriteVarString(buf, it.Parent.Named)
		case block.ParentID:
			buf = append(buf, 0x00)
			buf = encodeID(buf, it.Parent.ID)
		case block.ParentUnknown:
			panic("encoding.encodeItem: ParentUnknown — cannot emit")
		}
		if it.ParentSub != nil {
			buf = lib0.WriteVarString(buf, *it.ParentSub)
		}
	}
	return EncodeContent(buf, it.Content)
}

func encodeID(buf []byte, id block.ID) []byte {
	buf = lib0.WriteVarUint(buf, id.Client)
	return lib0.WriteVarUint(buf, id.Clock)
}

// buildDeleteSetFromStore produces the wire DeleteSet by scanning
// every cell (Items and GC alike) and recording deleted ID ranges.
//
// Mirrors yrs IdSet::from_store (id_set.rs:432-448), simplified. One pass
// per client: a client's cells are in clock order with no gaps, so a
// deleted cell either continues the range the cell before it ended (that
// cell was deleted too) or starts a new one. The ranges come out sorted
// and merged, as Insert would leave them, without a search per cell.
func buildDeleteSetFromStore(bs *store.BlockStore) *IdSet {
	ds := NewIdSet()
	// Clients in ascending order, which is also the order the set
	// records them in (IdSet.order).
	clients := make([]uint64, 0, bs.ClientCount())
	bs.RangeClients(func(c uint64, _ *store.ClientBlockList) {
		clients = append(clients, c)
	})
	slices.Sort(clients)
	for _, c := range clients {
		l := bs.GetClient(c)
		if l == nil {
			continue
		}
		var ranges []Range
		for i := 0; i < l.Len(); i++ {
			cell, _ := l.Get(i)
			if !cell.IsDeleted() {
				continue
			}
			start, n := cell.ClockStart(), cell.Len()
			if n == 0 {
				continue
			}
			if k := len(ranges) - 1; k >= 0 && ranges[k].End() == start {
				ranges[k].Length += n
				continue
			}
			ranges = append(ranges, Range{Start: start, Length: n})
		}
		if len(ranges) > 0 {
			ds.clients[c] = ranges
			ds.order = append(ds.order, c)
		}
	}
	return ds
}

// DecodeUpdate parses V1 wire bytes into an Update. The returned
// Update is ready for Apply but its blocks have nil Left/Right —
// Repair fills those at apply time.
//
// Mirrors yrs Update::decode (update.rs:497-516).
// checkDecodeCount guards a wire-supplied element count against the
// bytes still available to decode it. Every V1/V2 element consumes at
// least one input byte, so a count larger than the remaining input
// cannot come from a valid encoder; it is the length-prefix
// amplification DoS, where a handful of bytes name a huge count and
// force an unbounded make()/decode loop (a fuzzer turned a 9-byte
// update into a multi-terabyte allocation here). Reject it as the
// truncated input it effectively is.
func checkDecodeCount(count uint64, remaining int) error {
	if remaining < 0 || count > uint64(remaining) {
		return lib0.ErrTruncated
	}
	return nil
}

// MaxClock is the largest clock this decoder accepts from the wire.
//
// It is Number.MAX_SAFE_INTEGER, because the reference implementation keeps
// clocks in JavaScript numbers and cannot represent anything above it: a yjs
// peer handed a larger value throws "Integer out of Range" (measured against
// yjs 13.6.32). Accepting what the reference refuses buys nothing and lets a
// sender push a client's clock space somewhere no honest peer can follow.
//
// This is a fidelity bound, not a safety guarantee. A clock range BELOW it is
// still enough for a room member to silence another client or tombstone their
// content - yjs behaves identically, measured both ways - because the Yjs
// update format does not authenticate deletes. See the package documentation
// on what that means for untrusted transports.
const MaxClock = uint64(1)<<53 - 1

// checkClockRange rejects a wire-supplied run, of structs or of deletes, that
// would place a clock beyond what the reference implementation can
// represent. The last clock is MaxClock, so a run may end at MaxClock+1
// (2^53, exact in a JavaScript number): yjs reads such a run, holds 2^53 in
// its state vector and writes the run back unchanged; a run of no clocks may
// start there too (an empty struct or section after such a run). A run past
// it, yjs reads with its end rounded. Overflow-safe: the sum is checked
// without computing it.
func checkClockRange(start, length uint64) error {
	if start > MaxClock+1 || length > MaxClock+1 || start > MaxClock+1-length {
		return fmt.Errorf("%w: clock range %d+%d exceeds the %d-clock space the wire format can represent", lib0.ErrTruncated, start, length, MaxClock)
	}
	return nil
}

// DecodeUpdate decodes a V1 update. A string with invalid UTF-8 returns
// lib0.ErrInvalidUTF8, as yjs throws on it.
func DecodeUpdate(buf []byte) (*Update, []byte, error) {
	return decodeUpdate(buf, strictStrings)
}

// DecodeStoredUpdate is DecodeUpdate for bytes ygo itself stored: strings
// are read as stored, so an update a release before v1.26 stored with
// invalid UTF-8 still decodes, unchanged (lib0.ReadVarStringAsStored), and
// shared type refs as releases before 1.53.0 read them (checkTypeRef).
func DecodeStoredUpdate(buf []byte) (*Update, []byte, error) {
	return decodeUpdate(buf, storedStrings)
}

// DecodeOwnUpdate is DecodeUpdate for bytes ygo just encoded from its own
// document: strings are read strictly, shared type refs as
// DecodeStoredUpdate reads them.
func DecodeOwnUpdate(buf []byte) (*Update, []byte, error) {
	return decodeUpdate(buf, ownStrings)
}

func decodeUpdate(buf []byte, strs stringMode) (*Update, []byte, error) {
	return decodeUpdateInto(buf, strs, nil)
}

// decodeUpdateInto is decodeUpdate that, given raw, also records every
// struct in wire order (raw.stream) and reads the delete set as written
// (raw.ds) instead of into u.DeleteSet: the update as yjs's lazy reader
// and readDeleteSet see it, which merging and diffing bytes need.
func decodeUpdateInto(buf []byte, strs stringMode, raw *rawUpdate) (*Update, []byte, error) {
	clientCount, n, err := lib0.ReadVarUint(buf)
	if err != nil {
		return nil, buf, err
	}
	buf = buf[n:]
	if err := checkDecodeCount(clientCount, len(buf)); err != nil {
		return nil, buf, err
	}

	u := NewUpdate()
	var orders orderTable
	for i := uint64(0); i < clientCount; i++ {
		blockCount, n, err := lib0.ReadVarUint(buf)
		if err != nil {
			return nil, buf, err
		}
		buf = buf[n:]
		client, n, err := lib0.ReadVarUint(buf)
		if err != nil {
			return nil, buf, err
		}
		buf = buf[n:]
		clock, n, err := lib0.ReadVarUint(buf)
		if err != nil {
			return nil, buf, err
		}
		buf = buf[n:]
		if err := checkClockRange(clock, 0); err != nil {
			return nil, buf, err
		}

		if err := checkDecodeCount(blockCount, len(buf)); err != nil {
			return nil, buf, err
		}
		visit := raw != nil && raw.visit != nil
		var blocks []Block
		if !visit {
			blocks = make([]Block, 0, blockCount)
		}
		for j := uint64(0); j < blockCount; j++ {
			b, tail, err := decodeBlock(buf, block.ID{Client: client, Clock: clock}, strs, &orders)
			if err != nil {
				return nil, buf, err
			}
			// Every block, items too (GC and Skip check their run when
			// read): the next block's clock must not wrap.
			if err := checkClockRange(clock, b.length()); err != nil {
				return nil, buf, err
			}
			if visit {
				raw.visit(&b)
				// The struct is not kept, so neither are the orders of its
				// content: a fresh table per struct.
				orders = orderTable{}
			} else {
				blocks = append(blocks, b)
			}
			clock += b.length()
			buf = tail
		}
		if !visit {
			u.Blocks[client] = blocks
			if raw != nil {
				raw.stream = append(raw.stream, blocks...)
			}
		}
	}

	if raw != nil {
		if raw.structsOnly {
			return u, buf, nil
		}
		ds, tail, err := decodeRawDeleteSet(buf)
		if err != nil {
			return nil, buf, err
		}
		raw.ds = ds
		return u, tail, nil
	}
	ds, tail, err := DecodeIdSet(buf)
	if err != nil {
		return nil, buf, err
	}
	u.DeleteSet = ds
	return u, tail, nil
}

func (b Block) length() uint64 {
	if b.Kind == WireBlockItem {
		return b.Item.Len
	}
	return b.Len
}

// decodeBlock parses one block record at the given starting ID.
//
// Mirrors yrs Update::decode_block (update.rs:364-393).
func decodeBlock(buf []byte, id block.ID, strs stringMode, orders *orderTable) (Block, []byte, error) {
	if len(buf) < 1 {
		return Block{}, buf, lib0.ErrTruncated
	}
	info := buf[0]
	buf = buf[1:]

	// yjs reads a GC wherever the content bits are 0 (info & BITS5), and a
	// Skip only as 10 exactly (its lazy reader; an item otherwise).
	if info&0x1f == 0 {
		info = 0
	}
	switch info {
	case 0: // BLOCK_GC_REF_NUMBER
		l, n, err := lib0.ReadVarUint(buf)
		if err != nil {
			return Block{}, buf, err
		}
		if err := checkClockRange(id.Clock, l); err != nil {
			return Block{}, buf, err
		}
		return Block{Kind: WireBlockGC, ID: id, Len: l}, buf[n:], nil
	case 10: // BLOCK_SKIP_REF_NUMBER
		l, n, err := lib0.ReadVarUint(buf)
		if err != nil {
			return Block{}, buf, err
		}
		if err := checkClockRange(id.Clock, l); err != nil {
			return Block{}, buf, err
		}
		return Block{Kind: WireBlockSkip, ID: id, Len: l}, buf[n:], nil
	}

	cantCopyParentInfo := info&(block.InfoHasOrigin|block.InfoHasRightOrigin) == 0
	var origin, rightOrigin *block.ID
	if info&block.InfoHasOrigin != 0 {
		idVal, tail, err := decodeID(buf)
		if err != nil {
			return Block{}, buf, err
		}
		origin = &idVal
		buf = tail
	}
	if info&block.InfoHasRightOrigin != 0 {
		idVal, tail, err := decodeID(buf)
		if err != nil {
			return Block{}, buf, err
		}
		rightOrigin = &idVal
		buf = tail
	}

	parent := block.Parent{Kind: block.ParentUnknown}
	if cantCopyParentInfo {
		// A varuint, as yjs reads it (readVarUint(...) === 1): an overlong
		// 1 names a root too.
		parentInfo, n, err := lib0.ReadVarUint(buf)
		if err != nil {
			return Block{}, buf, err
		}
		buf = buf[n:]
		if parentInfo == 1 {
			name, n, err := strs.readString(buf)
			if err != nil {
				return Block{}, buf, err
			}
			parent = block.Parent{Kind: block.ParentNamed, Named: name}
			buf = buf[n:]
		} else {
			pid, tail, err := decodeID(buf)
			if err != nil {
				return Block{}, buf, err
			}
			parent = block.Parent{Kind: block.ParentID, ID: pid}
			buf = tail
		}
	}

	var parentSub *string
	if cantCopyParentInfo && info&block.InfoHasParentSub != 0 {
		s, n, err := strs.readString(buf)
		if err != nil {
			return Block{}, buf, err
		}
		parentSub = &s
		buf = buf[n:]
	}

	content, tail, err := decodeContent(buf, info&block.InfoContentMask, strs, orders)
	if err != nil {
		return Block{}, buf, err
	}
	buf = tail

	it := &block.Item{
		ID:          id,
		Len:         content.Len(block.OffsetUtf16),
		Origin:      origin,
		RightOrigin: rightOrigin,
		Content:     content,
		Parent:      parent,
		ParentSub:   parentSub,
	}
	if content.IsCountable() {
		it.SetCountable(true)
	}
	return Block{Kind: WireBlockItem, Item: it}, buf, nil
}

func decodeID(buf []byte) (block.ID, []byte, error) {
	client, n, err := lib0.ReadVarUint(buf)
	if err != nil {
		return block.ID{}, buf, err
	}
	buf = buf[n:]
	clock, n, err := lib0.ReadVarUint(buf)
	if err != nil {
		return block.ID{}, buf, err
	}
	return block.ID{Client: client, Clock: clock}, buf[n:], nil
}

// Apply integrates every block and delete-set entry in u into the
// doc represented by txn. Items whose causal dependencies the local
// store has not yet seen — Origin, RightOrigin, or Parent-by-ID
// references to unseen clocks — are queued in the doc's pending
// buffer (Pending) for automatic retry on subsequent Apply calls
// that satisfy them. Delete-set ranges targeting unseen IDs are
// likewise queued.
//
// Always returns nil. The previous ErrMissingDependency contract
// is retired; see docs/tech-debt.md "Pending update buffer not
// implemented" (now resolved). The signature stays
// `(*TransactionMut) error` for backwards compatibility with
// callers that check the error path.
//
// Mirrors yrs Update::integrate (update.rs:234-301) plus the
// pending-buffer retry loop yrs runs in `Store::try_integrate_pending`.
func (u *Update) Apply(txn *doc.TransactionMut) error {
	u.apply(txn)
	return nil
}

// applySeen is what applying an update did, as far as it shows without
// encoding anything: what a caller that forwards the update goes by
// (ApplyUpdateReporting).
type applySeen struct {
	// integrated: a block of the update moved its client's clock.
	integrated bool
	// deleted: the update's own delete set deleted an item.
	deleted bool
	// known: the store already had a block of the update, whole or in
	// part, or had deleted some of one of its delete ranges.
	known bool
	// parked: blocks or delete ranges of the update were left in the
	// pending buffer (also when it held them already).
	parked bool
	// released: blocks that waited were tried again, or a delete range
	// that waited deleted something.
	released bool
	// cut: a block the store already had, of the update or one that
	// waited and was tried again, cut an item at one of its references
	// for good (cutAtRefs): through a surrogate pair, which becomes two
	// U+FFFD, or an item an undo brought back, whose pieces never merge.
	// The document changed and no clock or deletion shows it.
	cut bool
}

// apply is Apply that reports what it saw.
func (u *Update) apply(txn *doc.TransactionMut) applySeen {
	var seen applySeen
	shareOrders(txn.OrderSet(), u)
	p := getOrCreatePending(txn)
	bs := txn.Store()
	// The order of yjs readUpdateV2: the update's own blocks first, by
	// dependency stack; then, if blocks were queued before, whether the
	// store has now passed a clock they wait on; the update's leftovers
	// join the queue; the update's delete set, then the queued delete set;
	// then, on a retry, the queued blocks once more and the queued delete
	// set after them. Integrating the queued blocks first changed which
	// map keys are set first, and so what an undo restores; retrying
	// whenever something was queued integrated a block one update earlier
	// than yjs when its dependency arrived below the recorded clock.
	rest, missing := integrateStack(txn, u.Blocks, &seen)
	for _, blocks := range rest {
		if len(blocks) > 0 {
			seen.parked = true
			break
		}
	}
	retry := false
	if len(p.Blocks) > 0 {
		for client, clock := range p.Missing {
			if clock < bs.GetClock(client) {
				retry = true
				break
			}
		}
		for client, clock := range missing {
			if m, ok := p.Missing[client]; !ok || clock < m {
				p.Missing[client] = clock
			}
		}
	} else {
		p.Missing = missing
	}
	p.mergeBlocks(rest)
	fresh := NewPending()
	fresh.foldDeleteSet(u)
	seen.deleted = fresh.applyDeletes(txn, true, &seen.known) > 0
	if p.applyDeletes(txn, false, nil) > 0 {
		seen.released = true
	}
	fresh.DeleteSet.Iterate(func(client uint64, ranges []Range) {
		if len(ranges) > 0 {
			seen.parked = true
		}
		p.DeleteSet.insertRanges(client, ranges)
	})
	if retry {
		seen.released = true
		queued := p.Blocks
		p.Blocks, p.queued = map[uint64][]Block{}, 0
		// A block that waited and that the store has by now still cuts at
		// its references (cutAtRefs), for good or not, like the update's own.
		var again applySeen
		rest, p.Missing = integrateStack(txn, queued, &again)
		seen.cut = seen.cut || again.cut
		p.mergeBlocks(rest)
		p.applyDeletes(txn, false, nil)
	}
	// Remote deletions moved indices the types' search markers knew.
	txn.InvalidatePositionalMarkers()
	if p.IsEmpty() {
		txn.SetPendingState(nil)
	} else {
		txn.SetPendingState(p)
	}
	return seen
}

// maxSharedContents is the most contents with key orders an update can
// hold for its orders to go through the document's OrderSet. Live edits
// hold a few. A larger update shares its orders within itself already
// (orderTable), and keeping the shapes of all its objects would cost the
// document memory for little: 5,000 records of shapes of their own held
// 8% more.
const maxSharedContents = 64

// shareOrders gives the contents of u, an update of a few contents with
// orders, the document's orders of their shapes (block.OrderSet), so
// objects of one shape that arrive in updates of their own share one.
func shareOrders(set *block.OrderSet, u *Update) {
	n := 0
	for _, blocks := range u.Blocks {
		for _, b := range blocks {
			if b.Kind == WireBlockItem && b.Item != nil && b.Item.Content.Orders != nil {
				if n++; n > maxSharedContents {
					return
				}
			}
		}
	}
	for _, blocks := range u.Blocks {
		for _, b := range blocks {
			if b.Kind == WireBlockItem && b.Item != nil && b.Item.Content.Orders != nil {
				b.Item.Content.Orders = set.Orders(b.Item.Content.Orders)
			}
		}
	}
}

// getOrCreatePending returns the doc's pending buffer, lazily
// constructing one if none has been installed. Caller already
// holds the doc's write lock via txn.
func getOrCreatePending(txn *doc.TransactionMut) *Pending {
	if s := txn.PendingState(); s != nil {
		if p, ok := s.(*Pending); ok && p != nil {
			return p
		}
	}
	return NewPending()
}

// ApplyUpdate is the top-level convenience entry point. It opens a
// write transaction on d, decodes raw, integrates the result, and
// returns. Equivalent to:
//
//	upd, _, err := DecodeUpdate(raw)
//	if err != nil { return err }
//	txn := d.WriteTxn()
//	txn.Local = false
//	defer txn.Commit()
//	return upd.Apply(txn)
//
// Returns the decode error verbatim when raw is malformed. The
// pending buffer absorbs any missing-dependency items silently;
// inspect with GetPending afterwards if the caller cares.
func ApplyUpdate(d *doc.Doc, raw []byte) error {
	return ApplyUpdateWithOrigin(d, raw, nil)
}

// ApplyUpdateWithOrigin is ApplyUpdate with origin as the transaction's
// Origin, which observers, update handlers and UndoManager origin
// filters see (yjs applyUpdate's transactionOrigin).
// ApplyUpdateHolding applies raw as ApplyUpdateWithOrigin does and holds
// back a panic raised by a callback of its commit (an observer or handler
// the application registered): when it returns, the update is applied, the
// commit done and the document free, and rethrow re-raises that panic. A
// caller that forwards what it applied (a server: peers, Store, backplane)
// forwards first and calls rethrow after, so a failing callback does not
// keep the update from them. rethrow does nothing when nothing panicked.
//
// Only a panic of a commit that finished is held: one while the
// transaction opens or the update integrates goes on at once, before the
// caller can forward an update the document did not take.
func ApplyUpdateHolding(d *doc.Doc, raw []byte, origin any) (rethrow func(), err error) {
	rethrow = func() {}
	upd, _, err := DecodeUpdate(raw)
	if err != nil {
		return rethrow, fmt.Errorf("ApplyUpdate decode: %w", err)
	}
	txn := d.WriteTxn()
	txn.Origin = origin
	txn.Local = false // an update made elsewhere, as yjs applyUpdate
	integrated := false
	defer func() {
		// The integration panicked: commit what it did and let it go on.
		if !integrated {
			txn.Commit()
		}
	}()
	err = upd.Apply(txn)
	integrated = true
	return txn.CommitHolding(), err
}

// Applied is what ApplyUpdateReporting reports of an applied update: what
// a relay forwards for it (Forward).
type Applied struct {
	// AsGiven says the update's own bytes go on: the document had none of
	// it, so they are what it changed (the usual update, and nothing is
	// encoded for it); or part of it waits in the pending buffer, which no
	// transaction's update carries; or a block the document had cut an
	// item for good (a surrogate pair, an item an undo brought back),
	// which no transaction's update carries either.
	AsGiven bool
	// Update is the V1 update of the apply's transaction (the bytes
	// Doc.OnUpdate handlers get): the part of the update the document did
	// not have, with whatever its arrival released from the pending
	// buffer. nil when the transaction changed nothing, and when AsGiven
	// is set and nothing was released: the bytes as given hold it all.
	Update []byte
	// Released says the apply tried blocks that waited in the pending
	// buffer again, or applied a delete range that waited: Update can
	// then hold content that came in earlier updates.
	Released bool
	// FollowUps are the V1 updates of the follow-up transactions the
	// apply's commit ran and that changed something (the format cleanup
	// after it), in order. They are changes this document made itself.
	FollowUps [][]byte
}

// Own returns what to send on for the applied update raw itself, in
// order: none when the document already held all of it.
func (a Applied) Own(raw []byte) [][]byte {
	var out [][]byte
	if a.AsGiven {
		out = append(out, raw)
	}
	if a.Update != nil {
		out = append(out, a.Update)
	}
	return out
}

// Forward returns every update to send on for the applied update raw, in
// order: Own, then the follow-ups.
func (a Applied) Forward(raw []byte) [][]byte {
	return append(a.Own(raw), a.FollowUps...)
}

// ApplyUpdateReporting is ApplyUpdateHolding that also reports what the
// apply changed, decided under the lock the apply holds, for a caller
// that forwards it: a server sends, stores and publishes Forward(raw)
// and not raw, so an update the document already held goes nowhere and
// one it held in part goes on without that part.
func ApplyUpdateReporting(d *doc.Doc, raw []byte, origin any) (a Applied, rethrow func(), err error) {
	rethrow = func() {}
	upd, _, err := DecodeUpdate(raw)
	if err != nil {
		return a, rethrow, fmt.Errorf("ApplyUpdate decode: %w", err)
	}
	txn := d.WriteTxn()
	txn.Origin = origin
	txn.Local = false // an update made elsewhere, as yjs applyUpdate
	integrated := false
	defer func() {
		// The integration panicked: commit what it did and let it go on.
		if !integrated {
			txn.Commit()
		}
	}()
	seen := upd.apply(txn)
	integrated = true
	a.AsGiven, a.Released = seen.asGiven(), seen.released
	// The transaction's update is encoded only when the bytes as given
	// do not go on, or do not hold all of it: cutting its first struct at
	// the start clock walks that struct, and an edit made a moment ago
	// elsewhere, the usual update, is all new.
	txn.CollectUpdates(!a.AsGiven || seen.released)
	rethrow = txn.CommitHolding()
	a.Update, a.FollowUps = txn.Collected()
	return a, rethrow, nil
}

// asGiven reports whether the update's bytes as given are what to send
// on (Applied.AsGiven).
func (s applySeen) asGiven() bool {
	if s.parked || s.cut {
		return true
	}
	// All of it new, and nothing else moved: the bytes are the change.
	return !s.known && !s.released && (s.integrated || s.deleted)
}

func ApplyUpdateWithOrigin(d *doc.Doc, raw []byte, origin any) error {
	upd, _, err := DecodeUpdate(raw)
	if err != nil {
		return fmt.Errorf("ApplyUpdate decode: %w", err)
	}
	txn := d.WriteTxn()
	txn.Origin = origin
	txn.Local = false // an update made elsewhere, as yjs applyUpdate
	defer txn.Commit()
	return upd.Apply(txn)
}

// ApplyStoredUpdate is ApplyUpdate for bytes ygo itself stored, decoded
// with DecodeStoredUpdate.
func ApplyStoredUpdate(d *doc.Doc, raw []byte) error {
	upd, _, err := DecodeStoredUpdate(raw)
	if err != nil {
		return fmt.Errorf("ApplyUpdate decode: %w", err)
	}
	txn := d.WriteTxn()
	txn.Local = false
	defer txn.Commit()
	return upd.Apply(txn)
}

// GetPending returns the doc's current pending buffer, or nil if
// no pending state is installed (queue is empty). Caller MUST hold
// at least a read transaction on d.
//
// The returned pointer is the live buffer — mutate at your peril.
// Use Pending.MissingSV and Pending.BlockCount for safe inspection.
func GetPending(t *doc.Transaction) *Pending {
	s := t.PendingState()
	if s == nil {
		return nil
	}
	p, _ := s.(*Pending)
	return p
}

// PendingFingerprint identifies what the pending buffer holds: the IDs and
// lengths of its queued blocks, client by client, and its queued delete
// ranges. It is empty when nothing is pending; two buffers holding the same
// blocks and ranges give the same bytes. t is a transaction of either kind.
func PendingFingerprint(t interface{ PendingState() any }) []byte {
	p, _ := t.PendingState().(*Pending)
	if p.IsEmpty() {
		return nil
	}
	clients := make([]uint64, 0, len(p.Blocks))
	for c := range p.Blocks {
		clients = append(clients, c)
	}
	slices.Sort(clients)
	buf := lib0.WriteVarUint(nil, uint64(len(clients)))
	for _, c := range clients {
		bs := p.Blocks[c]
		buf = lib0.WriteVarUint(buf, c)
		buf = lib0.WriteVarUint(buf, uint64(len(bs)))
		for _, b := range bs {
			buf = append(buf, byte(b.Kind))
			buf = lib0.WriteVarUint(buf, blockStartClock(b))
			buf = lib0.WriteVarUint(buf, blockLen(b))
		}
	}
	if p.DeleteSet != nil {
		buf = p.DeleteSet.Encode(buf)
	}
	return buf
}

// HasPending reports whether the doc has any queued items awaiting
// dependencies.
func HasPending(t *doc.Transaction) bool {
	p := GetPending(t)
	return !p.IsEmpty()
}

// MissingSV returns the state-vector of clocks the doc needs to
// receive in order to drain its pending buffer. Sync-protocol
// servers send this back to peers as a re-fetch request.
//
// Returns an empty SV when the pending buffer is empty.
func MissingSV(t *doc.Transaction) store.StateVector {
	p := GetPending(t)
	if p == nil {
		return make(store.StateVector)
	}
	return p.MissingSV(t.Store())
}
