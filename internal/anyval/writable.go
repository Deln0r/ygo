package anyval

import (
	"errors"
	"fmt"

	"github.com/Deln0r/ygo/internal/block"
)

// ErrUnsupported is wrapped by the error CheckWritable returns: a value the
// Any encoder cannot write. yjs throws "Unexpected content type" for such a
// value before it creates an item; ygo's setters panic with this error, at
// the same point, so the document never holds a value it cannot encode.
var ErrUnsupported = errors.New("unsupported value")

// CheckWritable reports whether v can be stored as an Any value: nil, bool,
// string, int, int32, int64, float32, float64, []byte, block.Undefined,
// block.BigInt, and []any / map[string]any of those, no container nested
// MaxNesting levels deep (the decoders refuse one there, so the update
// would not read back; a value that refers back to itself fails here
// too). The error names the first value that is not.
func CheckWritable(v any) error {
	bad, found, deep := firstUnwritable(v, 0)
	switch {
	case deep:
		return fmt.Errorf("%w: a container nested %d levels deep, or one referring back to itself", ErrUnsupported, MaxNesting)
	case found:
		return fmt.Errorf("%w: %T (supported: nil, Undefined, BigInt, bool, string, int, int32, int64, float32, float64, []byte, []any, map[string]any)", ErrUnsupported, bad)
	}
	return nil
}

// firstUnwritable returns the first value under v the Any encoder cannot
// write (found), or deep when the walk passes MaxNesting levels. It returns
// the value itself, not a pointer to its parameter: a pointer would move
// the parameter to the heap on every call, an allocation per checked
// value (6000 for one InsertRange of 6000 numbers).
func firstUnwritable(v any, depth int) (bad any, found, deep bool) {
	switch x := v.(type) {
	case nil, bool, string, []byte, int, int32, int64, float32, float64, block.Undefined, block.BigInt:
		return nil, false, false
	case []any:
		if depth >= MaxNesting {
			return nil, false, true
		}
		for _, el := range x {
			if bad, found, deep := firstUnwritable(el, depth+1); found || deep {
				return bad, found, deep
			}
		}
		return nil, false, false
	case map[string]any:
		if depth >= MaxNesting {
			return nil, false, true
		}
		for _, el := range x {
			if bad, found, deep := firstUnwritable(el, depth+1); found || deep {
				return bad, found, deep
			}
		}
		return nil, false, false
	}
	return v, true, false
}
