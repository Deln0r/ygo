package gomobile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/Deln0r/ygo"
)

// jsonToValue decodes one JSON value into the value the CRDT stores, as
// JSON.parse reads the text and lib0 writes what it read: string, number,
// bool, null, or a plain array / object. A number that is whole and within
// ±(2^31-1) is stored as an int64, so it is written as lib0 writes a
// JavaScript integer (a varint), whatever its literal (1, 1.0, 1e0); -0 and
// every other number stay float64, written as lib0 writes them; a literal
// past the float64 range is an infinity, as in JavaScript. A lone surrogate
// escape becomes one U+FFFD (encoding/json), as lib0's TextEncoder writes
// it. A key given twice keeps its last value; object keys are written in
// ascending order (README, key order of objects built in Go). Only the
// core's public API is used (tools/check-modules.sh).
func jsonToValue(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("gomobile: parse value: %w", err)
	}
	if dec.More() {
		return nil, errors.New("gomobile: parse value: trailing data after the JSON value")
	}
	return fromParsed(v)
}

// fromParsed turns json.Number into int64 or float64 (jsonToValue).
func fromParsed(v any) (any, error) {
	switch x := v.(type) {
	case json.Number:
		f, err := strconv.ParseFloat(x.String(), 64)
		if err != nil && !math.IsInf(f, 0) {
			return nil, fmt.Errorf("gomobile: parse value: number %s: %w", x, err)
		}
		if f == math.Trunc(f) && math.Abs(f) <= 0x7FFFFFFF && !(f == 0 && math.Signbit(f)) {
			return int64(f), nil
		}
		return f, nil
	case map[string]any:
		for k, el := range x {
			out, err := fromParsed(el)
			if err != nil {
				return nil, err
			}
			x[k] = out
		}
	case []any:
		for i, el := range x {
			out, err := fromParsed(el)
			if err != nil {
				return nil, err
			}
			x[i] = out
		}
	}
	return v, nil
}

// setValue runs a core setter with a value from jsonToValue. The core
// panics, before the document changes, on a value it cannot write
// (ygo.ErrUnsupportedValue); a JSON value never is one, but should that
// change, the app gets an error rather than a crash.
func setValue(set func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(error)
			if !ok || !errors.Is(e, ygo.ErrUnsupportedValue) {
				panic(r)
			}
			err = fmt.Errorf("gomobile: %w", e)
		}
	}()
	set()
	return nil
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

// nestedValue reports whether v is a shared type or a subdocument, which
// the JSON accessors render as null.
func nestedValue(v any) bool {
	switch v.(type) {
	case *ygo.Map, *ygo.Array, *ygo.Text, *ygo.XmlElement, *ygo.XmlFragment, *ygo.XmlText, ygo.SubdocRef, *ygo.Doc:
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
