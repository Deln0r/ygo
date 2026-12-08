package encoding

import (
	"slices"

	"github.com/Deln0r/ygo/internal/doc"
)

// PendingStats describes what a document holds that it cannot integrate
// yet: its pending structs and its pending delete set (yjs
// doc.store.pendingStructs and pendingDs).
type PendingStats struct {
	// Structs is the number of structs the queue holds, as PendingUpdate
	// writes them (items and GC runs, after merging; Skips not counted).
	Structs int
	// DeleteRanges is the number of delete ranges the queue holds, joined
	// where they touch.
	DeleteRanges int
	// MissingFor lists the clients the queued structs wait on, ascending
	// (yjs pendingStructs.missing). Nil when nothing waits.
	MissingFor []uint64
}

// pendingSections is the queue's structs as one update writes them: yjs's
// mergeUpdatesV2 of the queue with an empty update, which drops Skips,
// writes one Skip for each gap and keeps every struct, a zero-length one at
// clock 0 included (queueStream, which diffs against a state vector, would
// drop it).
func pendingSections(p *Pending) []mergeSection {
	if p == nil || len(p.Blocks) == 0 {
		return nil
	}
	return sections(mergeStructs(nil, clientStream(p.Blocks)))
}

// PendingStatsOf counts what t's document holds in its pending buffer. t is
// a transaction of either kind.
func PendingStatsOf(t interface{ PendingState() any }) PendingStats {
	p, _ := t.PendingState().(*Pending)
	if p.IsEmpty() {
		return PendingStats{}
	}
	var st PendingStats
	for _, sec := range pendingSections(p) {
		for _, b := range sec.blocks {
			if b.Kind != WireBlockSkip {
				st.Structs++
			}
		}
	}
	if p.DeleteSet != nil {
		p.DeleteSet.Iterate(func(_ uint64, ranges []Range) { st.DeleteRanges += len(ranges) })
	}
	for c := range p.Missing {
		st.MissingFor = append(st.MissingFor, c)
	}
	slices.Sort(st.MissingFor)
	return st
}

// EncodePendingUpdate writes what t's document holds in its pending buffer
// as one V1 update: the queued structs (pendingSections), then the queued
// delete set. Nil when nothing is queued. The bytes are yjs's
// convertUpdateFormatV2ToV1(mergeUpdatesV2([emptyUpdate,
// pendingStructs.update, pendingDs])) for a causal history.
func EncodePendingUpdate(t *doc.Transaction) []byte {
	p := GetPending(t)
	if p.IsEmpty() {
		return nil
	}
	buf := writeSections(nil, pendingSections(p))
	return pendingDeleteSet(p).Encode(buf)
}

// EncodePendingUpdateV2 is EncodePendingUpdate in V2.
func EncodePendingUpdateV2(t *doc.Transaction) []byte {
	p := GetPending(t)
	if p.IsEmpty() {
		return nil
	}
	enc := NewEncoderV2()
	writeSectionsV2(enc, pendingSections(p))
	writeDeleteSetV2(enc, pendingDeleteSet(p))
	return enc.Bytes()
}

// pendingDeleteSet is the queued delete set, empty when there is none.
func pendingDeleteSet(p *Pending) *IdSet {
	if p.DeleteSet == nil {
		return NewIdSet()
	}
	return p.DeleteSet
}
