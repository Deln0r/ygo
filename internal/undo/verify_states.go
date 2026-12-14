package undo

import (
	"fmt"
	"slices"

	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
)

// verifyInsertions panics, under the ygoverify build tag, when si's
// insertions or the order of their clients differ from what the former
// map code builds from the state vectors captured from the client lists
// at mut's start and Commit (doc.LegacyStates).
func (um *UndoManager) verifyInsertions(mut *doc.TransactionMut, si *StackItem) {
	before, after := doc.LegacyStates(mut)
	store := mut.Store()
	want := newStackItem()
	for client, end := range after {
		um.recordInsertions(want, store, client, before[client], end)
	}
	for _, client := range store.ClientOrder() {
		if after[client] > before[client] {
			want.noteInsertion(client)
		}
	}
	if got, w := si.insertionClients(), want.insertionClients(); !slices.Equal(got, w) {
		panic(fmt.Sprintf("undo: insertion clients %v, the map code %v", got, w))
	}
	for _, c := range want.insertionClients() {
		if got, w := si.Insertions.ClientRanges(c), want.Insertions.ClientRanges(c); !slices.Equal(got, w) {
			panic(fmt.Sprintf("undo: insertions of client %d %v, the map code %v", c, got, w))
		}
	}
	si.Insertions.Iterate(func(c uint64, ranges []encoding.Range) {
		if len(ranges) > 0 && len(want.Insertions.ClientRanges(c)) == 0 {
			panic(fmt.Sprintf("undo: insertions of client %d %v, the map code none", c, ranges))
		}
	})
}
