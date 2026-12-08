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
// block.BigInt, and []any / map[string]any of those, at most MaxNesting
// levels deep (the deepest value the decoders read back; a value that
// refers back to itself fails here too). The error names the first value
// that is not.
func CheckWritable(v any) error {
	bad, deep := firstUnwritable(v, 0)
	switch {
	case deep:
		return fmt.Errorf("%w: nested deeper than %d levels or referring back to itself", ErrUnsupported, MaxNesting)
	case bad != nil:
		return fmt.Errorf("%w: %T (supported: nil, Undefined, BigInt, bool, string, int, int32, int64, float32, float64, []byte, []any, map[string]any)", ErrUnsupported, *bad)
	}
	return nil
}

// firstUnwritable returns the first value under v the Any encoder cannot
// write, or deep when the walk passes MaxNesting levels.
func firstUnwritable(v any, depth int) (bad *any, deep bool) {
	if depth > MaxNesting {
		return nil, true
	}
	switch x := v.(type) {
	case nil, bool, string, []byte, int, int32, int64, float32, float64, block.Undefined, block.BigInt:
		return nil, false
	case []any:
		for _, el := range x {
			if bad, deep := firstUnwritable(el, depth+1); bad != nil || deep {
				return bad, deep
			}
		}
		return nil, false
	case map[string]any:
		for _, el := range x {
			if bad, deep := firstUnwritable(el, depth+1); bad != nil || deep {
				return bad, deep
			}
		}
		return nil, false
	}
	return &v, false
}
