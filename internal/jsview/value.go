// Package jsview gives the JavaScript views yjs 13.6.33 takes of a
// document's values: String() of a stored value, JSON.stringify of the
// values y-prosemirror builds, and the toString / toJSON of the shared
// types. The XML types' ToString and the webhook's ProseMirror documents
// are written with it.
package jsview

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/block"
)

// ErrBigInt is the TypeError JSON.stringify throws for a BigInt.
var ErrBigInt = errors.New(`JSON.stringify throws "Do not know how to serialize a BigInt"`)

// ErrUnexpected is lib0's error.unexpectedCase, which y-prosemirror
// throws for content that is neither an XmlElement nor an XmlText.
var ErrUnexpected = errors.New(`y-prosemirror throws "Unexpected case": content that is neither an XML element nor an XML text`)

// ErrNotObject is the TypeError of Object.Keys(undefined).
var ErrNotObject = errors.New(`y-prosemirror throws "Cannot convert undefined or null to object": a mark whose value is undefined`)

// ErrPrimitive is the TypeError String(obj) throws for an object whose own
// toString is not a function (a value stored from JSON can hold one).
var ErrPrimitive = errors.New(`String() throws "Cannot convert object to primitive value": an object with its own toString`)

// Value is a JavaScript value the writer below serializes: a stored
// value (anyValue), a shared type (*block.Branch: its toJSON), or one of
// the values built here (Object, []Value, string).
type Value any

// anyValue is a value as stored in an item, with the key order its
// objects were written in.
type anyValue struct {
	v any
	o *block.KeyOrder
}

// Object is a JavaScript object: own keys in the order JavaScript
// enumerates them.
type Object struct {
	Keys []string
	Vals map[string]Value
}

// NewObject builds the object JavaScript gets from assigning each key in
// turn (obj[key] = value): a key assigned twice keeps its first place,
// array-index keys come first, and __proto__, which an assignment turns
// into the prototype, is not an own key.
func NewObject(keys []string, vals map[string]Value) Object {
	seen := make(map[string]bool, len(keys))
	own := make([]string, 0, len(keys))
	for _, k := range keys {
		if k == "__proto__" || seen[k] {
			continue
		}
		seen[k] = true
		own = append(own, k)
	}
	return Object{Keys: anyval.JSOrder(own), Vals: vals}
}

// undefined is JavaScript's undefined among the values built here.
type undefinedValue struct{}

func isAnyValue(v Value) bool {
	_, ok := v.(anyValue)
	return ok
}

func IsUndefined(v Value) bool {
	switch x := v.(type) {
	case undefinedValue:
		return true
	case anyValue:
		_, ok := x.v.(block.Undefined)
		return ok
	}
	return false
}

// AppendJSON writes v as JSON.stringify writes it. An object member
// holding undefined is left out; in an array it is null.
func AppendJSON(b []byte, v Value) ([]byte, error) {
	switch x := v.(type) {
	case nil, undefinedValue:
		return append(b, "null"...), nil
	case string:
		return anyval.AppendStringify(b, x), nil
	case anyValue:
		if hasBigInt(x.v) {
			return b, ErrBigInt
		}
		return anyval.AppendStringifyOrdered(b, x.v, x.o), nil
	case Object:
		b = append(b, '{')
		first := true
		for _, k := range x.Keys {
			el := x.Vals[k]
			if IsUndefined(el) {
				continue
			}
			if !first {
				b = append(b, ',')
			}
			first = false
			b = anyval.AppendStringify(b, k)
			b = append(b, ':')
			var err error
			if b, err = AppendJSON(b, el); err != nil {
				return b, err
			}
		}
		return append(b, '}'), nil
	case []Value:
		b = append(b, '[')
		for i, el := range x {
			if i > 0 {
				b = append(b, ',')
			}
			var err error
			if b, err = AppendJSON(b, el); err != nil {
				return b, err
			}
		}
		return append(b, ']'), nil
	case *block.Branch:
		j, err := TypeToJSON(x)
		if err != nil {
			return b, err
		}
		return AppendJSON(b, j)
	}
	return b, errors.New("a value of an unknown kind")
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

// String is String(v): the text JavaScript makes of a value in a
// template literal or a string concatenation. It fails where JavaScript
// throws.
func String(v Value) (string, error) { return conv{}.str(v) }

// conv is one string conversion: strict fails where JavaScript throws,
// lenient (the toString of ygo's own types, which cannot fail) goes on
// with the text a plain object, a null or an undefined has.
type conv struct{ lenient bool }

func (c conv) str(v Value) (string, error) {
	switch x := v.(type) {
	case nil:
		return "null", nil
	case undefinedValue:
		return "undefined", nil
	case string:
		return x, nil
	case Object:
		if _, own := x.Vals["toString"]; own && !c.lenient {
			return "", ErrPrimitive
		}
		return "[object Object]", nil
	case []Value:
		parts := make([]string, len(x))
		for i, el := range x {
			if nullish(el) {
				continue // [null].join() is ""
			}
			s, err := c.str(el)
			if err != nil {
				return "", err
			}
			parts[i] = s
		}
		return strings.Join(parts, ","), nil
	case anyValue:
		if raw, ok := x.v.(json.RawMessage); ok {
			return c.str(fromAny(raw, nil))
		}
		if ownToString(x.v) && !c.lenient {
			return "", ErrPrimitive
		}
		return anyString(x.v), nil
	case *block.Branch:
		return c.typeStr(x)
	}
	if c.lenient {
		return "", nil
	}
	return "", errors.New("a value of an unknown kind")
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

// Less orders strings as JavaScript's < and Array.prototype.sort do:
// by UTF-16 code units.
func Less(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

// Lower is toLocaleLowerCase for the node names yjs's toString writes.
func Lower(s string) string { return strings.ToLower(s) }

// ForInKeys are the keys a for...in loop visits on v, as yjs's
// YXmlText.toString walks a format value: an object's own keys, a
// string's, an array's and a Uint8Array's indexes, none for other values.
// A "__proto__" key is an own key here, as JSON.parse makes it: V1 carries
// format values as JSON. (A V2 update carries them as lib0 Any, whose
// reader assigns the key and so sets the prototype; ygo reads both alike.)
func ForInKeys(v Value) ([]string, map[string]Value) {
	switch x := v.(type) {
	case Object:
		return x.Keys, x.Vals
	case []Value:
		keys := make([]string, len(x))
		vals := make(map[string]Value, len(x))
		for i, el := range x {
			keys[i] = strconv.Itoa(i)
			vals[keys[i]] = el
		}
		return keys, vals
	case string:
		units := utf16.Encode([]rune(x))
		keys := make([]string, len(units))
		vals := make(map[string]Value, len(units))
		for i, u := range units {
			keys[i] = strconv.Itoa(i)
			vals[keys[i]] = string(utf16.Decode([]uint16{u}))
		}
		return keys, vals
	case anyValue:
		if b, ok := x.v.([]byte); ok {
			keys := make([]string, len(b))
			vals := make(map[string]Value, len(b))
			for i, c := range b {
				keys[i] = strconv.Itoa(i)
				vals[keys[i]] = anyValue{v: int64(c)}
			}
			return keys, vals
		}
		// A number, boolean, null: no keys. Objects, arrays and strings
		// become the values above.
		if v := fromAny(x.v, x.o); !isAnyValue(v) {
			return ForInKeys(v)
		}
	}
	return nil, nil
}

// maxProtoChain bounds the prototype chain forIn follows: values nest at
// most anyval.MaxNesting levels, and so does a chain built from them.
const maxProtoChain = anyval.MaxNesting

// forIn is a for...in walk over the object JavaScript builds by assigning
// keys in turn (obj[key] = vals[key]), as yjs's getAttributes builds an
// element's attributes: its own keys, then the keys of the
// prototype a "__proto__" key set, those not already seen. Assigning an
// object, an array or a Uint8Array to __proto__ sets the prototype; any
// other value (a string, a number, null, undefined) leaves it unchanged or
// makes it null, and adds no keys. A shared type set as the prototype
// would add the enumerable fields of yjs's AbstractType; ygo adds none.
func forIn(keys []string, vals map[string]Value, depth int) ([]string, map[string]Value) {
	var proto Value
	hasProto := false
	out := make([]string, 0, len(keys))
	outVals := make(map[string]Value, len(keys))
	for _, k := range keys {
		if k == "__proto__" {
			proto, hasProto = vals[k], true
			continue
		}
		if _, seen := outVals[k]; !seen {
			out = append(out, k)
		}
		outVals[k] = vals[k]
	}
	if !hasProto || depth >= maxProtoChain || !protoObject(proto) {
		return out, outVals
	}
	// A stored object was read by lib0's readAny, which assigns its keys
	// too: its own "__proto__" key sets its prototype in turn.
	if a, ok := proto.(anyValue); ok {
		if v := fromAny(a.v, a.o); !isAnyValue(v) {
			proto = v
		}
	}
	var pk []string
	var pv map[string]Value
	if o, ok := proto.(Object); ok {
		pk, pv = forIn(o.Keys, o.Vals, depth+1)
	} else {
		pk, pv = ForInKeys(proto)
	}
	for _, k := range pk {
		if _, seen := outVals[k]; !seen {
			out = append(out, k)
			outVals[k] = pv[k]
		}
	}
	return out, outVals
}

// protoObject reports whether assigning v to __proto__ makes it the
// prototype: an object, an array or a Uint8Array.
func protoObject(v Value) bool {
	switch x := v.(type) {
	case Object, []Value:
		return true
	case anyValue:
		switch x.v.(type) {
		case map[string]any, []any, []byte:
			return true
		}
	}
	return false
}

// fromAny turns a stored value into the values built here, so its
// objects and arrays can be walked.
func fromAny(v any, o *block.KeyOrder) Value {
	switch x := v.(type) {
	case json.RawMessage:
		// JSON text an embed or format value is stored as (anyval.ValidJSON):
		// the value JSON.parse gives, its keys in their order.
		parsed, err := anyval.ParseJSON(x)
		if err != nil {
			return undefinedValue{}
		}
		return fromAny(parsed, nil)
	case *anyval.Object:
		vals := make(map[string]Value, len(x.Vals))
		for _, k := range x.Keys {
			vals[k] = fromAny(x.Vals[k], nil)
		}
		return Object{Keys: x.Keys, Vals: vals}
	case map[string]any:
		keys, subs := anyval.ObjectKeys(x, o)
		vals := make(map[string]Value, len(x))
		for i, k := range keys {
			var so *block.KeyOrder
			if i < len(subs) {
				so = subs[i]
			}
			vals[k] = fromAny(x[k], so)
		}
		return Object{Keys: keys, Vals: vals}
	case []any:
		out := make([]Value, len(x))
		for i, el := range x {
			out[i] = fromAny(el, anyval.SubOrder(o, i))
		}
		return out
	case string:
		return x
	}
	return anyValue{v: v, o: o}
}
