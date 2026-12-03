package attribution

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// fuzzSeeds adds the fixtures' inputs to a fuzz target's corpus.
func fuzzSeeds(f *testing.F, kind string) {
	fx := loadFixtures(f)
	for _, c := range fx.Decode {
		if c.Kind == kind {
			b, _ := hex.DecodeString(c.Input)
			f.Add(b)
		}
	}
}

// FuzzDecodeIdMap: decoding never panics, and what it decodes writes the
// same bytes once normalised (writing is a fixed point after one pass).
func FuzzDecodeIdMap(f *testing.F) {
	fuzzSeeds(f, "map")
	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := DecodeIdMap(data)
		if err != nil {
			return
		}
		once := EncodeIdMap(m)
		again, err := DecodeIdMap(once)
		if err != nil {
			t.Fatalf("own bytes %x: %v", once, err)
		}
		if twice := EncodeIdMap(again); !bytes.Equal(once, twice) {
			t.Fatalf("not a fixed point:\n %x\n %x", once, twice)
		}
	})
}

// FuzzDecodeIdSet: both decoders never panic, and a decoded set writes
// bytes that decode to an equal set.
func FuzzDecodeIdSet(f *testing.F) {
	fuzzSeeds(f, "setV1")
	fuzzSeeds(f, "setV2")
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, v2 := range []bool{false, true} {
			dec := DecodeIdSetV1
			if v2 {
				dec = DecodeIdSetV2
			}
			s, err := dec(data)
			if err != nil {
				continue
			}
			// A client left without ranges is written with none and, as
			// in yjs, not read back: compare without such clients.
			want := withoutEmpty(s)
			back, err := DecodeIdSetV1(s.EncodeV1())
			if err != nil || !back.Equal(want) {
				t.Fatalf("V1 round trip (v2 input %v): %v", v2, err)
			}
			if b, err := s.EncodeV2(); err == nil {
				back, err := DecodeIdSetV2(b)
				if err != nil || !back.Equal(want) {
					t.Fatalf("V2 round trip (v2 input %v): %v", v2, err)
				}
			}
		}
	})
}

// FuzzUpdateIdRanges: reading an update's ID ranges never panics.
func FuzzUpdateIdRanges(f *testing.F) {
	for _, c := range loadFixtures(f).Updates {
		b, _ := hex.DecodeString(c.Update)
		f.Add(b, c.V2)
	}
	f.Fuzz(func(t *testing.T, data []byte, v2 bool) {
		if v2 {
			_, _ = UpdateIdRangesV2(data)
		} else {
			_, _ = UpdateIdRanges(data)
		}
	})
}

func withoutEmpty(s *IdSet) *IdSet {
	out := NewIdSet()
	s.ForEach(func(c uint64, r Range) { out.Add(c, r.Clock, r.Len) })
	return out
}
