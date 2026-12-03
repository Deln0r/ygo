package encoding

import (
	"math"

	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/block"
)

// What package attribution needs from the codecs: reading an update's ID
// ranges as yjs 14's readUpdateIdRanges does, and Any values with
// JavaScript's number rules and their objects' key order.

// UpdateIdRangesBytes reads update as yjs 14's readUpdateIdRangesV2 does,
// without a document. insert gets each run of structs in wire order: Skips
// are left out (the lazy reader filters them), GC structs and items count,
// and a struct that starts where the run of the same client ends extends
// it. del then gets, for each client of the delete set in the order first
// read, the ranges of the last section read for it (yjs 14's readIdSet
// sets a client's ranges per section, so a later section replaces an
// earlier one; a section without ranges is skipped), zero-length ranges
// kept. A V2 update is read within max(its length, floor) structs.
func UpdateIdRangesBytes(update []byte, v2 bool, floor int, insert func(client, clock, length uint64), del func(client uint64, ranges []Range)) error {
	var (
		started             bool
		client, clock, size uint64
	)
	raw := &rawUpdate{visit: func(b *Block) {
		if b.Kind == WireBlockSkip {
			return
		}
		c, start, l := blockClient(b), blockStartClock(*b), blockLen(*b)
		if started && c == client && clock+size == start {
			size += l
			return
		}
		if started {
			insert(client, clock, size)
		}
		started, client, clock, size = true, c, start, l
	}}
	var err error
	if v2 {
		_, err = decodeUpdateV2Into(update, len(update), max(len(update), floor), raw)
	} else {
		_, _, err = decodeUpdateInto(update, strictStrings, raw)
	}
	if err != nil {
		return err
	}
	if started {
		insert(client, clock, size)
	}
	for _, c := range raw.ds.clients {
		del(c, raw.ds.lastSection(c))
	}
	return nil
}

// EncodeAnyJS appends v as lib0's writeAny writes the JavaScript value v
// stands for. Numbers follow JavaScript's rules: a float64 or float32
// that is an integer within 31 bits is written as an integer (EncodeAny
// keeps it a float, to decode it back as one), negative zero as lib0's
// -0. Objects go out in the key order o holds (DecodeAnyKeepOrder), else
// in JavaScript enumeration order.
func EncodeAnyJS(buf []byte, v any, o *block.KeyOrder) []byte {
	return encodeAnyOrdered(buf, jsNumbers(v), o)
}

// DecodeAnyKeepOrder is DecodeAny that also returns the key order of the
// objects inside the value, as a JavaScript reader of the same bytes holds
// it, for EncodeAnyJS to write them back in that order.
func DecodeAnyKeepOrder(buf []byte) (any, *block.KeyOrder, []byte, error) {
	var t orderTable
	return decodeAnyOrdered(buf, strictStrings, &t, 0)
}

// JSNumbers returns v with its numbers as JavaScript holds them, in the
// form a lib0 Any decoder gives them back: an integer within 31 bits
// (lib0's BITS31 test, -0 excepted) as an int64, any other number as a
// float64 (a float32 widened, an integer past 31 bits rounded to the
// nearest double). Only the containers on the way to a changed number are
// copied.
func JSNumbers(v any) any { return jsNumbers(v) }

func jsNumbers(v any) any {
	n, _ := jsNumbersChanged(v)
	return n
}

func jsNumbersChanged(v any) (any, bool) {
	switch x := v.(type) {
	case float64:
		return jsNumber(x)
	case float32:
		return jsNumber(float64(x))
	case int:
		return jsInt(int64(x))
	case int32:
		return jsInt(int64(x))
	case int64:
		return jsInt(x)
	case []any:
		var out []any
		for i, el := range x {
			n, changed := jsNumbersChanged(el)
			if changed && out == nil {
				out = append(make([]any, 0, len(x)), x[:i]...)
			}
			if out != nil {
				out = append(out, n)
			}
		}
		if out == nil {
			return x, false
		}
		return out, true
	case map[string]any:
		out, changed := jsNumbersMap(x)
		return out, changed
	case *anyval.Object:
		vals, changed := jsNumbersMap(x.Vals)
		if !changed {
			return x, false
		}
		return &anyval.Object{Keys: x.Keys, Vals: vals}, true
	}
	return v, false
}

func jsNumbersMap(m map[string]any) (map[string]any, bool) {
	var out map[string]any
	for k, el := range m {
		n, changed := jsNumbersChanged(el)
		if !changed {
			continue
		}
		if out == nil {
			out = make(map[string]any, len(m))
			for k2, el2 := range m {
				out[k2] = el2
			}
		}
		out[k] = n
	}
	if out == nil {
		return m, false
	}
	return out, true
}

// jsInt is x as JavaScript holds it: past 31 bits a double, rounded.
func jsInt(x int64) (any, bool) {
	if x >= -0x7FFFFFFF && x <= 0x7FFFFFFF {
		return x, true
	}
	return float64(x), true
}

// jsNumber is f as lib0 classifies the JavaScript number: an integer
// within 31 bits (Number.isInteger and |f| <= BITS31) becomes an int64,
// except -0, which encodeFloatAny already writes as lib0 does. A float32
// is widened, as JavaScript holds every number as a double.
func jsNumber(f float64) (any, bool) {
	if f == math.Trunc(f) && math.Abs(f) <= 0x7FFFFFFF && !(f == 0 && math.Signbit(f)) {
		return int64(f), true
	}
	return f, true
}
