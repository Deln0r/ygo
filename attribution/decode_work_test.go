package attribution

import (
	"strings"
	"testing"

	"github.com/Deln0r/ygo/internal/lib0"
)

// TestDecodeIdMap_HashingWork: many attributes sharing one long name cost
// the name once. Before, each definition hashed the whole name again: 4096
// definitions of a 64 KiB name in 76 KiB of input meant 256 MiB of hashing.
func TestDecodeIdMap_HashingWork(t *testing.T) {
	const defs = 4096
	name := strings.Repeat("n", 64<<10)
	b := lib0.WriteVarUint(nil, 1) // one client
	b = lib0.WriteVarUint(b, 0)    // client 0
	b = lib0.WriteVarUint(b, 1)    // one range
	b = lib0.WriteVarUint(b, 0)    // clock 0
	b = lib0.WriteVarUint(b, 0)    // length 1
	b = lib0.WriteVarUint(b, defs)
	for i := 0; i < defs; i++ {
		b = lib0.WriteVarUint(b, uint64(i)) // a new attribute
		b = lib0.WriteVarUint(b, 0)         // name 0
		if i == 0 {
			b = lib0.WriteVarString(b, name)
		}
		b = append(b, 125)
		b = lib0.WriteVarInt(b, int64(i)) // a distinct value each
	}
	before := fingerprinted.Load()
	m, err := DecodeIdMap(b)
	if err != nil {
		t.Fatal(err)
	}
	if work := fingerprinted.Load() - before; work > 2*int64(len(b)) {
		t.Fatalf("decoding %d bytes hashed %d", len(b), work)
	}
	if got := len(m.Ranges(0)[0].Attrs); got != defs {
		t.Fatalf("%d attributes", got)
	}
	// The fingerprints are the ones a fresh computation gives.
	for _, a := range m.Ranges(0)[0].Attrs[:3] {
		fresh := &Attribute{Name: a.Name, Value: a.Value, order: a.order}
		if fresh.Fingerprint() != a.Fingerprint() {
			t.Fatal("a resumed fingerprint differs from a fresh one")
		}
	}
	// Normalising a range of thousands of attributes next to an equal one
	// compares the lists in linear time; this only has to finish.
	m.Add(0, 1, 1, m.Ranges(0)[0].Attrs)
	if got := m.Ranges(0); len(got) != 1 || got[0].Len != 2 {
		t.Fatalf("equal neighbours not merged: %d ranges", len(got))
	}
}
