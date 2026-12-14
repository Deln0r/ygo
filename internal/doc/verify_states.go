package doc

import (
	"fmt"
	"maps"

	"github.com/Deln0r/ygo/internal/store"
)

// verifyChanged panics, under the ygoverify build tag, when the clients
// store.ChangedClients reports between two published state vectors differ
// from the clients whose clock differs between the maps built from the
// client lists at the same points.
func verifyChanged(legacyBefore, legacyAfter store.StateVector, before, after *store.SVSnap) {
	if !maps.Equal(legacyBefore, before.Map()) || (after != nil && !maps.Equal(legacyAfter, after.Map())) {
		panic(fmt.Sprintf("doc: published state vectors differ from the lists: before %v / %v, after %v / %v", before.Map(), legacyBefore, after.Map(), legacyAfter))
	}
	want := map[uint64][2]uint64{}
	for c, a := range legacyAfter {
		if b := legacyBefore[c]; a != b {
			want[c] = [2]uint64{b, a}
		}
	}
	for c, b := range legacyBefore {
		if _, ok := legacyAfter[c]; !ok && b != 0 {
			want[c] = [2]uint64{b, 0}
		}
	}
	got := map[uint64][2]uint64{}
	store.ChangedClients(before, after, func(c, b, a uint64) bool {
		got[c] = [2]uint64{b, a}
		return true
	})
	if !maps.Equal(got, want) {
		panic(fmt.Sprintf("doc: changed clients %v, the maps say %v", got, want))
	}
}
