package store

import "fmt"

// verifySnapshot panics when snap differs from the state vector built
// from the client lists (GetStateVector): the oracle of the ygoverify
// build tag, independent of the table the lists keep.
func (s *BlockStore) verifySnapshot(snap *SVSnap) {
	want := s.GetStateVector()
	if snap.Len() != len(want) {
		panic(fmt.Sprintf("store: published state vector has %d clients, the lists %d", snap.Len(), len(want)))
	}
	for c, clock := range want {
		if got, ok := snap.Lookup(c); !ok || got != clock {
			panic(fmt.Sprintf("store: published state vector has client %d at %d (present %v), the list at %d", c, got, ok, clock))
		}
	}
}
