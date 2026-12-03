package attribution

import (
	"fmt"
	"sync"

	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/encoding"
	"github.com/Deln0r/ygo/internal/lib0"
	"github.com/Deln0r/ygo/internal/utf16"
)

// Attribute is one fact about the items of a range, yjs 14's
// AttributionItem: a name (yjs's attribution projection reads "insert",
// "delete", "insertedAt", "deletedAt" and hides names starting with "_")
// and a value of the lib0 Any domain.
//
// An Attribute is compared by pointer, as yjs compares attribution
// objects: an IdMap keeps one Attribute for each distinct name and value
// it registered (by yjs's fingerprint of the two) and hands out that one.
// Do not change an Attribute or its value after building it.
type Attribute struct {
	Name  string
	Value any

	// order is the key order of the objects in Value as decoded, so that
	// the value is written back as it was read; nil for a value a caller
	// built (its maps go out in JavaScript enumeration order).
	order *block.KeyOrder

	once sync.Once
	fp   [16]byte
}

// NewAttribute returns an Attribute with the given name and value. The
// value must be of the lib0 Any domain: nil, bool, int, int32, int64,
// float32, float64, string, []byte, []any, map[string]any, ygo.Undefined
// or ygo.BigInt, nested. Strings and keys that are not valid UTF-8 are
// fixed as the rest of ygo fixes them.
//
// The value is held as JavaScript holds it, so that it reads the same
// before and after it is encoded: a number that is an integer within 31
// bits as an int64, any other number as a float64 (a float32 widened, an
// integer past 31 bits rounded as JavaScript rounds it): 3.0 and 3 are the
// same value. A value nested
// deeper than 1000 levels is refused: below that depth strings could not
// be fixed.
func NewAttribute(name string, value any) (*Attribute, error) {
	if err := checkValue(value, 0); err != nil {
		return nil, fmt.Errorf("attribution: attribute %q: %w", name, err)
	}
	return &Attribute{Name: utf16.ValidString(name), Value: encoding.JSNumbers(anyval.Valid(value))}, nil
}

// MustAttribute is NewAttribute that panics on a value outside the Any
// domain.
func MustAttribute(name string, value any) *Attribute {
	a, err := NewAttribute(name, value)
	if err != nil {
		panic(err)
	}
	return a
}

func checkValue(v any, depth int) error {
	if depth > anyval.MaxTreeDepth {
		return fmt.Errorf("value nested deeper than %d levels", anyval.MaxTreeDepth)
	}
	switch x := v.(type) {
	case nil, bool, int, int32, int64, float32, float64, string, []byte, block.Undefined, block.BigInt:
		return nil
	case []any:
		for _, el := range x {
			if err := checkValue(el, depth+1); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		for _, el := range x {
			if err := checkValue(el, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("value of type %T is not of the lib0 Any domain", v)
}

// appendValue writes the attribute's value as lib0's writeAny writes the
// JavaScript value.
func (a *Attribute) appendValue(buf []byte) []byte {
	return encoding.EncodeAnyJS(buf, a.Value, a.order)
}

// Fingerprint is yjs 14's AttributionItem.hash before its base64: the
// 128-bit Rabin fingerprint (lib0's StandardIrreducible128) of the name as
// a lib0 string followed by the value as lib0 Any. Attributes with the
// same fingerprint are the same fact to an IdMap.
func (a *Attribute) Fingerprint() [16]byte {
	a.once.Do(func() {
		var s rabinState
		s.write(lib0.WriteVarString(nil, a.Name))
		s.write(a.appendValue(nil))
		a.fp = s.sum()
	})
	return a.fp
}

// fingerprintFrom sets the fingerprint from the state after the name,
// which a decoder keeps for each name it read: the name is fed once, not
// once for every attribute that refers to it.
func (a *Attribute) fingerprintFrom(name rabinState) {
	a.once.Do(func() {
		name.write(a.appendValue(nil))
		a.fp = name.sum()
	})
}
