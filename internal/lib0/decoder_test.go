package lib0

import "testing"

// TestReadLengthPastInt: a declared length is compared with the bytes left
// before it becomes an int. On a 32-bit target, 2^32+1 converted first was
// 1, and one byte after it read as the whole array or string.
func TestReadLengthPastInt(t *testing.T) {
	for _, buf := range [][]byte{
		{0x81, 0x80, 0x80, 0x80, 0x10, 'x'},                         // 2^32 + 1
		{0x80, 0x80, 0x80, 0x80, 0x10, 'x'},                         // 2^32
		{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f, 'x'}, // 2^63 - 1
	} {
		if b, _, err := ReadVarUint8Array(buf); err == nil {
			t.Errorf("% x: array % x, want an error", buf, b)
		}
		if s, _, err := ReadVarString(buf); err == nil {
			t.Errorf("% x: string %q, want an error", buf, s)
		}
		if s, _, err := ReadVarStringAsStored(buf); err == nil {
			t.Errorf("% x: stored string %q, want an error", buf, s)
		}
	}
}
