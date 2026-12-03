package attribution

import (
	"sync"
	"sync/atomic"
)

// rabin128 is lib0's StandardIrreducible128 (lib0/hash/rabin.js), the
// polynomial yjs 14 fingerprints an attribute with.
var rabin128 = [17]byte{1, 94, 109, 166, 228, 6, 222, 102, 239, 27, 128, 184, 13, 50, 112, 169, 199}

var (
	rabinOnce  sync.Once
	rabinCache [256 * 17]byte
)

// rabinTable is lib0's ensureCache for rabin128: for each most significant
// byte, the value to xor in to reduce it.
func rabinTable() *[256 * 17]byte {
	rabinOnce.Do(func() {
		const n = len(rabin128)
		copy(rabinCache[n:2*n], rabin128[:])
		for bit := 1; bit < 8; bit++ {
			shifted := shiftBitsLeft(rabin128, bit)
			high := 1 << bit
			for j := 0; j < high; j++ {
				msb := high | j
				rest := msb ^ int(shifted[0])
				for i := 0; i < n; i++ {
					rabinCache[msb*n+i] = rabinCache[rest*n+i] ^ shifted[i]
				}
			}
		}
	})
	return &rabinCache
}

// shiftBitsLeft is lib0's buffer.shiftNBitsLeft.
func shiftBitsLeft(bs [17]byte, n int) [17]byte {
	bs[0] <<= n
	for i := 1; i < len(bs); i++ {
		bs[i-1] |= bs[i] >> (8 - n)
		bs[i] <<= n
	}
	return bs
}

// rabinState is lib0's RabinEncoder for rabin128: a fingerprint fed in
// pieces, so that the state after an attribute's name can be reused for
// each attribute of that name.
type rabinState struct {
	bs  [17]byte
	pos int
}

// fingerprinted counts the bytes fed to fingerprints, for the tests that
// bound a decoder's work.
var fingerprinted atomic.Int64

func (s *rabinState) write(data []byte) {
	const n = len(rabin128)
	fingerprinted.Add(int64(len(data)))
	cache := rabinTable()
	for _, b := range data {
		s.bs[s.pos] = b
		s.pos = (s.pos + 1) % n
		msb := int(s.bs[s.pos])
		for i := 0; i < n; i++ {
			s.bs[(s.pos+i)%n] ^= cache[msb*n+i]
		}
	}
}

func (s *rabinState) sum() [16]byte {
	var out [16]byte
	for i := range out {
		out[i] = s.bs[(s.pos+i+1)%len(s.bs)]
	}
	return out
}
