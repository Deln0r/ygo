package webhook

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/block"
)

// The documents a Hocuspocus webhook sends are JavaScript values written
// by JSON.stringify: y-prosemirror builds them from the document, and
// yjs's toString and toJSON give the nested types' values. This file
// holds the JavaScript conversions they go through.

// errBigInt is the TypeError JSON.stringify throws for a BigInt.
var errBigInt = errors.New(`webhook: JSON.stringify throws "Do not know how to serialize a BigInt"`)

// errUnexpected is lib0's error.unexpectedCase, which y-prosemirror
// throws for content that is neither an XmlElement nor an XmlText.
var errUnexpected = errors.New(`webhook: y-prosemirror throws "Unexpected case": content that is neither an XML element nor an XML text`)

// errNotObject is the TypeError of Object.keys(undefined).
var errNotObject = errors.New(`webhook: y-prosemirror throws "Cannot convert undefined or null to object": a mark whose value is undefined`)

// errPrimitive is the TypeError String(obj) throws for an object whose own
// toString is not a function (a value stored from JSON can hold one).
var errPrimitive = errors.New(`webhook: String() throws "Cannot convert object to primitive value": an object with its own toString`)

// jsValue is a JavaScript value the writer below serializes: a stored
// value (anyValue), a shared type (*block.Branch: its toJSON), or one of
// the values built here (jsObject, []jsValue, string).
type jsValue any

// anyValue is a value as stored in an item, with the key order its
// objects were written in.
type anyValue struct {
	v any
	o *block.KeyOrder
}

// jsObject is a JavaScript object: own keys in the order JavaScript
// enumerates them.
type jsObject struct {
	keys []string
	vals map[string]jsValue
}

// newObject builds the object JavaScript gets from assigning each key in
// turn (obj[key] = value): a key assigned twice keeps its first place,
// array-index keys come first, and __proto__, which an assignment turns
// into the prototype, is not an own key.
func newObject(keys []string, vals map[string]jsValue) jsObject {
	seen := make(map[string]bool, len(keys))
	own := make([]string, 0, len(keys))
	for _, k := range keys {
		if k == "__proto__" || seen[k] {
			continue
		}
		seen[k] = true
		own = append(own, k)
	}
	return jsObject{keys: anyval.JSOrder(own), vals: vals}
}

// undefined is JavaScript's undefined among the values built here.
type undefinedValue struct{}

func isAnyValue(v jsValue) bool {
	_, ok := v.(anyValue)
	return ok
}

func isUndefined(v jsValue) bool {
	switch x := v.(type) {
	case undefinedValue:
		return true
	case anyValue:
		_, ok := x.v.(block.Undefined)
		return ok
	}
	return false
}

// appendJSON writes v as JSON.stringify writes it. An object member
// holding undefined is left out; in an array it is null.
func appendJSON(b []byte, v jsValue) ([]byte, error) {
	switch x := v.(type) {
	case nil, undefinedValue:
		return append(b, "null"...), nil
	case string:
		return anyval.AppendStringify(b, x), nil
	case anyValue:
		if hasBigInt(x.v) {
			return b, errBigInt
		}
		return anyval.AppendStringifyOrdered(b, x.v, x.o), nil
	case jsObject:
		b = append(b, '{')
		first := true
		for _, k := range x.keys {
			el := x.vals[k]
			if isUndefined(el) {
				continue
			}
			if !first {
				b = append(b, ',')
			}
			first = false
			b = anyval.AppendStringify(b, k)
			b = append(b, ':')
			var err error
			if b, err = appendJSON(b, el); err != nil {
				return b, err
			}
		}
		return append(b, '}'), nil
	case []jsValue:
		b = append(b, '[')
		for i, el := range x {
			if i > 0 {
				b = append(b, ',')
			}
			var err error
			if b, err = appendJSON(b, el); err != nil {
				return b, err
			}
		}
		return append(b, ']'), nil
	case *block.Branch:
		j, err := typeToJSON(x)
		if err != nil {
			return b, err
		}
		return appendJSON(b, j)
	}
	return b, errors.New("webhook: a value of an unknown kind")
}

// hasBigInt reports whether v holds a BigInt, which JSON.stringify
// refuses.
func hasBigInt(v any) bool {
	switch x := v.(type) {
	case block.BigInt:
		return true
	case []any:
		for _, el := range x {
			if hasBigInt(el) {
				return true
			}
		}
	case map[string]any:
		for _, el := range x {
			if hasBigInt(el) {
				return true
			}
		}
	}
	return false
}

// jsString is String(v): the text JavaScript makes of a value in a
// template literal or a string concatenation.
func jsString(v jsValue) (string, error) {
	switch x := v.(type) {
	case nil:
		return "null", nil
	case undefinedValue:
		return "undefined", nil
	case string:
		return x, nil
	case jsObject:
		if _, own := x.vals["toString"]; own {
			return "", errPrimitive
		}
		return "[object Object]", nil
	case []jsValue:
		parts := make([]string, len(x))
		for i, el := range x {
			if el == nil || isUndefined(el) {
				continue
			}
			s, err := jsString(el)
			if err != nil {
				return "", err
			}
			parts[i] = s
		}
		return strings.Join(parts, ","), nil
	case anyValue:
		if ownToString(x.v) {
			return "", errPrimitive
		}
		return anyString(x.v), nil
	case *block.Branch:
		return typeToString(x)
	}
	return "", errors.New("webhook: a value of an unknown kind")
}

// ownToString reports whether String(v) meets an object with its own
// toString key: v itself, or an element of an array String joins.
func ownToString(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		_, own := x["toString"]
		return own
	case []any:
		for _, el := range x {
			if ownToString(el) {
				return true
			}
		}
	}
	return false
}

// anyString is String(v) for a stored value.
func anyString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case block.Undefined:
		return "undefined"
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case block.BigInt:
		return strconv.FormatInt(int64(x), 10)
	case float64:
		return jsNumber(x)
	case float32:
		return jsNumber(float64(x))
	case int:
		return jsNumber(float64(x))
	case int64:
		return jsNumber(float64(x))
	case int32:
		return jsNumber(float64(x))
	case uint64:
		return jsNumber(float64(x))
	case []byte:
		parts := make([]string, len(x))
		for i, c := range x {
			parts[i] = strconv.Itoa(int(c))
		}
		return strings.Join(parts, ",")
	case []any:
		parts := make([]string, len(x))
		for i, el := range x {
			switch el.(type) {
			case nil, block.Undefined:
				continue
			}
			parts[i] = anyString(el)
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

// jsNumber is Number.prototype.toString.
func jsNumber(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return string(anyval.AppendStringify(nil, f))
}

// jsLess orders strings as JavaScript's < and Array.prototype.sort do:
// by UTF-16 code units.
func jsLess(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

// jsLower is toLocaleLowerCase for the node names yjs's toString writes.
func jsLower(s string) string { return strings.ToLower(s) }

// forInKeys are the keys a for...in loop visits on v, as yjs's
// YXmlText.toString walks a format value: an object's keys, a string's
// and an array's indexes, none for other values.
func forInKeys(v jsValue) ([]string, map[string]jsValue) {
	switch x := v.(type) {
	case jsObject:
		return x.keys, x.vals
	case []jsValue:
		keys := make([]string, len(x))
		vals := make(map[string]jsValue, len(x))
		for i, el := range x {
			keys[i] = strconv.Itoa(i)
			vals[keys[i]] = el
		}
		return keys, vals
	case string:
		units := utf16.Encode([]rune(x))
		keys := make([]string, len(units))
		vals := make(map[string]jsValue, len(units))
		for i, u := range units {
			keys[i] = strconv.Itoa(i)
			vals[keys[i]] = string(utf16.Decode([]uint16{u}))
		}
		return keys, vals
	case anyValue:
		// A number, boolean, null: no keys. Objects, arrays and strings
		// become the values above.
		if v := fromAny(x.v, x.o); !isAnyValue(v) {
			return forInKeys(v)
		}
	}
	return nil, nil
}

// fromAny turns a stored value into the values built here, so its
// objects and arrays can be walked.
func fromAny(v any, o *block.KeyOrder) jsValue {
	switch x := v.(type) {
	case map[string]any:
		keys, subs := anyval.ObjectKeys(x, o)
		vals := make(map[string]jsValue, len(x))
		for i, k := range keys {
			var so *block.KeyOrder
			if i < len(subs) {
				so = subs[i]
			}
			vals[k] = fromAny(x[k], so)
		}
		return jsObject{keys: keys, vals: vals}
	case []any:
		out := make([]jsValue, len(x))
		for i, el := range x {
			out[i] = fromAny(el, anyval.SubOrder(o, i))
		}
		return out
	case string:
		return x
	}
	return anyValue{v: v, o: o}
}
