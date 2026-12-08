package gomobile

import (
	"encoding/json"
	"fmt"
	"math"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/utf16"
)

// jsonToValue decodes one JSON value as JSON.parse does (anyval.ParseJSON:
// a key given twice keeps its first place and its last value, a lone
// surrogate escape is kept for the writer to replace) into the value the
// CRDT stores: string, number, bool, null, or a plain array / object. A
// whole number within ±(2^31-1) is stored as an int64, so it is written as
// lib0 writes a JavaScript integer (a varint); other numbers stay float64,
// written as lib0 writes them. An object's keys are written in ascending
// order (README, key order of objects built in Go). A value the CRDT
// cannot store (nested past the decoders' limit) is an error, not a panic.
func jsonToValue(b []byte) (any, error) {
	v, err := anyval.ParseJSON(b)
	if err != nil {
		return nil, fmt.Errorf("gomobile: parse value: %w", err)
	}
	v = fromParsed(v)
	if err := anyval.CheckWritable(v); err != nil {
		return nil, fmt.Errorf("gomobile: %w", err)
	}
	return v, nil
}

// fromParsed turns what ParseJSON returns into stored values: objects into
// maps, whole numbers within ±(2^31-1) (not -0) into int64, and strings
// and keys made valid UTF-8 at every depth: a lone surrogate escape, which
// ParseJSON keeps, becomes one U+FFFD, as lib0's TextEncoder writes it (two
// keys that differ only there become one, as encoding/json made them).
func fromParsed(v any) any {
	switch x := v.(type) {
	case string:
		return jsString(x)
	case *anyval.Object:
		m := make(map[string]any, len(x.Keys))
		for _, k := range x.Keys {
			m[jsString(k)] = fromParsed(x.Vals[k])
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, el := range x {
			out[i] = fromParsed(el)
		}
		return out
	case float64:
		if x == math.Trunc(x) && math.Abs(x) <= 0x7FFFFFFF && !(x == 0 && math.Signbit(x)) {
			return int64(x)
		}
	}
	return v
}

// valueToJSON renders a stored scalar / plain value as JSON. Nested
// CRDT types (Map / Array / Text, and the XML types a peer can store) marshal
// to null — read those with the dedicated GetMap / GetArray / GetText
// accessors instead.
func valueToJSON(v any) []byte {
	if nestedValue(v) {
		return []byte("null")
	}
	b, err := json.Marshal(finite(ygo.JSONValue(v)))
	if err != nil {
		return []byte("null")
	}
	return b
}

// jsString is s as lib0 writes the JavaScript string JSON.parse made of
// it: each lone surrogate one U+FFFD, any other invalid byte U+FFFD too.
func jsString(s string) string {
	return utf16.ValidString(anyval.SanitizeJSString(s))
}

// nestedValue reports whether v is a shared type or a subdocument, which
// the JSON accessors render as null.
func nestedValue(v any) bool {
	switch v.(type) {
	case *ygo.Map, *ygo.Array, *ygo.Text, *ygo.XmlElement, *ygo.XmlFragment, *ygo.XmlText, ygo.SubdocRef:
		return true
	}
	return false
}

// finite returns v with each NaN and infinity null, as JSON.stringify
// writes them; encoding/json would refuse the whole value for one of them.
// Containers are copied (a nil one stays nil).
func finite(v any) any {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil
		}
	case float32:
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return nil
		}
	case []any:
		if x == nil {
			return x
		}
		out := make([]any, len(x))
		for i, el := range x {
			out[i] = finite(el)
		}
		return out
	case map[string]any:
		if x == nil {
			return x
		}
		out := make(map[string]any, len(x))
		for k, el := range x {
			out[k] = finite(el)
		}
		return out
	}
	return v
}
