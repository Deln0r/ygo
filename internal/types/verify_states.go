package types

import (
	"fmt"

	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/doc"
)

// The checks below run only under the ygoverify build tag (store.Verify):
// each compares a reading of t's published state vectors with the same
// reading of the maps captured from the client lists at t's start and
// Commit (doc.LegacyStates).

// verifyAdds checks the adds() predicate.
func verifyAdds(t *doc.TransactionMut, it *block.Item, added bool) {
	before, _ := doc.LegacyStates(t)
	if want := it.ID.Clock >= before[it.ID.Client]; want != added {
		panic(fmt.Sprintf("types: adds(%d/%d) = %v, the map code %v", it.ID.Client, it.ID.Clock, added, want))
	}
}

// verifyCleanupWindow checks the clock window the format cleanup walks
// for client.
func verifyCleanupWindow(t *doc.TransactionMut, client, from, to uint64) {
	before, after := doc.LegacyStates(t)
	if before[client] != from || after[client] != to {
		panic(fmt.Sprintf("types: cleanup window of client %d [%d, %d), the map code [%d, %d)", client, from, to, before[client], after[client]))
	}
}
