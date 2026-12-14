package encoding

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/store"
)

// The checks below run only under the ygoverify build tag (store.Verify):
// each runs the map code a reader of published state vectors replaced,
// on the state vector built from the client lists when t started
// (doc.LegacyStates, captured then) and on the lists as they are now, and
// panics when the two disagree.

// legacyDiffRuns is diffRuns as it was: every client of a state vector
// rebuilt from the lists, compared with remoteSV.
func legacyDiffRuns(bs *store.BlockStore, remoteSV store.StateVector) []clientRun {
	var runs []clientRun
	for c, localClock := range bs.GetStateVector() {
		if localClock <= remoteSV[c] {
			continue
		}
		list := bs.GetClient(c)
		if list == nil || list.Len() == 0 {
			continue
		}
		first, _ := list.Get(0)
		clock := max(remoteSV[c], first.ClockStart())
		idx, ok := list.FindPivot(clock)
		if !ok {
			continue
		}
		runs = append(runs, clientRun{client: c, clock: clock, list: list, idx: idx})
	}
	slices.SortFunc(runs, func(a, b clientRun) int { return cmp.Compare(b.client, a.client) })
	return runs
}

// verifyRuns checks the runs of a transaction's update (which clients,
// from which clock and cell) against the former map code. The bytes are
// written from the runs by the writer both paths share; tests pin them
// (state_snapshot_test.go).
func verifyRuns(t *doc.TransactionMut, runs []clientRun) {
	before, _ := doc.LegacyStates(t)
	if want := legacyDiffRuns(t.Store(), before); !slices.Equal(runs, want) {
		panic(fmt.Sprintf("encoding: transaction update runs %v, the map code %v", runs, want))
	}
}

// verifyTransactionChanged checks transactionChanged's clock test against
// the former map code.
func verifyTransactionChanged(t *doc.TransactionMut, changed bool) {
	before, _ := doc.LegacyStates(t)
	want := false
	for c, clock := range t.Store().GetStateVector() {
		if clock != before[c] {
			want = true
			break
		}
	}
	if changed != want {
		panic(fmt.Sprintf("encoding: transactionChanged clocks %v, the map code %v", changed, want))
	}
}
