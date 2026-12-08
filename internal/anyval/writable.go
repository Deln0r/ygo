package anyval

import (
	"errors"
	"fmt"
	"math"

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

// jsNaNBits are the bits of JavaScript's NaN as V8 writes it.
const jsNaNBits = 0x7ff8000000000000

// JSNaN returns v with every NaN made JavaScript's NaN: a float64 with the
// bits V8 gives NaN (7ff8000000000000), which lib0 writes as a float64.
// Go's math.NaN() has other bits (7ff8000000000001), and a float32 NaN
// would be written as a float32, which lib0 never writes for NaN. The
// setters of map, array and attribute values apply it, so a Go writer's
// NaN is written as a JavaScript writer's; a value without such a NaN is
// returned as it is. Format values are left alone: a reused object there
// is compared by identity, as yjs compares it.
func JSNaN(v any) any {
	if !hasGoNaN(v, 0) {
		return v
	}
	return toJSNaN(v, 0)
}

func hasGoNaN(v any, depth int) bool {
	if depth > MaxNesting {
		return false
	}
	switch x := v.(type) {
	case float64:
		return math.IsNaN(x) && math.Float64bits(x) != jsNaNBits
	case float32:
		return math.IsNaN(float64(x))
	case []any:
		for _, el := range x {
			if hasGoNaN(el, depth+1) {
				return true
			}
		}
	case map[string]any:
		for _, el := range x {
			if hasGoNaN(el, depth+1) {
				return true
			}
		}
	}
	return false
}

func toJSNaN(v any, depth int) any {
	if !hasGoNaN(v, depth) {
		return v
	}
	switch x := v.(type) {
	case float64, float32:
		return math.Float64frombits(jsNaNBits)
	case []any:
		out := make([]any, len(x))
		for i, el := range x {
			out[i] = toJSNaN(el, depth+1)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, el := range x {
			out[k] = toJSNaN(el, depth+1)
		}
		return out
	}
	return v
}
