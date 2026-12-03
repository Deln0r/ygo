// Package delta is the part of lib0's delta (lib0 0.2.119, delta/delta.js)
// that yjs 14 renders documents into: a tree-shaped change with a node
// name, attributes and children, each child an insert, retain, delete or
// modify with optional formatting and attribution. Package attribution
// renders into it; its JSON (MarshalJSON) is lib0's toJSON.
//
// # Experimental
//
// Like package attribution, this follows yjs 14.0.0-16 and lib0 0.2.119,
// pre-release formats, and may change in a minor release.
package delta

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"unicode/utf16"
)

// OpKind is the kind of a child op.
type OpKind uint8

const (
	// Text inserts a string (lib0's TextOp).
	Text OpKind = iota + 1
	// Insert inserts values (lib0's InsertOp).
	Insert
	// Delete deletes Len children (lib0's DeleteOp).
	Delete
	// Retain keeps Len children, optionally formatting them (RetainOp).
	Retain
	// Modify changes one child with a nested delta (ModifyOp).
	Modify
)

// Op is one child op. Format and Attribution are nil when absent.
type Op struct {
	Kind        OpKind
	Text        string // Text
	Values      []any  // Insert
	Len         uint64 // Delete, Retain
	Value       *Delta // Modify
	Format      map[string]any
	Attribution map[string]any
}

// AttrKind is the kind of an attribute op.
type AttrKind uint8

const (
	// Set sets an attribute (lib0's AttrInsertOp).
	Set AttrKind = iota + 1
	// Unset deletes an attribute (AttrDeleteOp).
	Unset
	// Update changes an attribute holding a delta (AttrModifyOp).
	Update
)

// AttrOp is one attribute op. PrevValue is written only when HasPrev.
type AttrOp struct {
	Kind        AttrKind
	Key         string
	Value       any
	PrevValue   any
	HasPrev     bool
	Attribution map[string]any
}

// Delta is lib0's Delta, built through its builder methods.
type Delta struct {
	Name     string
	HasName  bool
	attrKeys []string
	attrs    map[string]*AttrOp
	Children []Op
	done     bool

	// UsedAttributes and UsedAttribution are merged into every insert,
	// retain and modify (and the attribution into set and unset), as
	// lib0's builder's usedAttributes and usedAttribution. The renderer
	// assigns them directly, as yjs does.
	UsedAttributes  map[string]any
	UsedAttribution map[string]any
}

// New returns an empty delta, named when name is not nil.
func New(name *string) *Delta {
	d := &Delta{attrs: map[string]*AttrOp{}}
	if name != nil {
		d.Name, d.HasName = *name, true
	}
	return d
}

// Attrs returns the attribute ops in the order a JavaScript object
// enumerates their keys (array-index keys ascending, then the others in
// the order first set).
func (d *Delta) Attrs() []*AttrOp {
	out := make([]*AttrOp, 0, len(d.attrKeys))
	for _, k := range jsOrder(d.attrKeys) {
		out = append(out, d.attrs[k])
	}
	return out
}

// IsEmpty is lib0's isEmpty: no attributes and no children.
func (d *Delta) IsEmpty() bool { return len(d.attrs) == 0 && len(d.Children) == 0 }

// mergeAttrs is lib0's mergeAttrs: nil when both are empty, a itself when
// b is empty, b itself when a is, else a new map with b over a.
func mergeAttrs(a, b map[string]any) map[string]any {
	if len(a) == 0 {
		if len(b) == 0 {
			return nil
		}
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := make(map[string]any, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func emptyToNil(m map[string]any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	return m
}

// Equal is lib0's fun.equalityDeep for the values a delta holds: the
// same object is equal to itself (so a map holding NaN equals itself),
// maps by keys and values, slices element by element, the rest by ==.
func Equal(a, b any) bool {
	if sameObject(a, b) {
		return true
	}
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return x == nil && b == nil
		}
		for k, v := range x {
			w, ok := y[k]
			if !ok || !Equal(v, w) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !Equal(x[i], y[i]) {
				return false
			}
		}
		return true
	case *Delta:
		y, ok := b.(*Delta)
		return ok && x == y
	}
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if !reflect.TypeOf(a).Comparable() || !reflect.TypeOf(b).Comparable() {
		return reflect.DeepEqual(a, b)
	}
	return a == b
}

// attrsEqual compares format or attribution maps, a nil map equal to a
// nil one only (lib0 compares null and an object as different).
func attrsEqual(a, b map[string]any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return Equal(a, b)
}

// sameObject is JavaScript's === for objects and arrays: the same map or
// the same slice (backing array and length).
func sameObject(a, b any) bool {
	switch a.(type) {
	case map[string]any, []any:
	default:
		return false
	}
	if reflect.TypeOf(a) != reflect.TypeOf(b) {
		return false
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.IsNil() || vb.IsNil() {
		return false
	}
	return va.Pointer() == vb.Pointer() && va.Len() == vb.Len()
}

// mod is lib0's modDeltaCheck: a delta marked done is read-only.
func (d *Delta) mod() {
	if d.done {
		panic("delta: a delta marked done cannot be modified")
	}
}

// InsertText is lib0's insert of a string: it extends the last op when
// that is a text insert with equal format and attribution.
func (d *Delta) InsertText(s string, format, attribution map[string]any) {
	d.mod()
	f := mergeAttrs(d.UsedAttributes, format)
	a := mergeAttrs(d.UsedAttribution, attribution)
	if n := len(d.Children); n > 0 {
		end := &d.Children[n-1]
		if end.Kind == Text && attrsEqual(f, end.Format) && attrsEqual(a, end.Attribution) {
			end.Text += s
			return
		}
	}
	if s != "" {
		d.Children = append(d.Children, Op{Kind: Text, Text: s, Format: emptyToNil(f), Attribution: emptyToNil(a)})
	}
}

// InsertValues is lib0's insert of an array: it extends the last op when
// that is an array insert with equal format and attribution.
func (d *Delta) InsertValues(vs []any, format, attribution map[string]any) {
	d.mod()
	f := mergeAttrs(d.UsedAttributes, format)
	a := mergeAttrs(d.UsedAttribution, attribution)
	if n := len(d.Children); n > 0 {
		end := &d.Children[n-1]
		if end.Kind == Insert && attrsEqual(f, end.Format) && attrsEqual(a, end.Attribution) {
			end.Values = append(end.Values, vs...)
			return
		}
	}
	if len(vs) > 0 {
		d.Children = append(d.Children, Op{Kind: Insert, Values: slices.Clone(vs), Format: emptyToNil(f), Attribution: emptyToNil(a)})
	}
}

// ModifyChild is lib0's modify: always a new op.
func (d *Delta) ModifyChild(v *Delta, format, attribution map[string]any) {
	d.mod()
	f := mergeAttrs(d.UsedAttributes, format)
	a := mergeAttrs(d.UsedAttribution, attribution)
	d.Children = append(d.Children, Op{Kind: Modify, Value: v, Format: emptyToNil(f), Attribution: emptyToNil(a)})
}

// RetainChildren is lib0's retain: it extends the last op when that is a
// retain with deep-equal format and attribution.
func (d *Delta) RetainChildren(n uint64, format, attribution map[string]any) {
	d.mod()
	f := mergeAttrs(d.UsedAttributes, format)
	a := mergeAttrs(d.UsedAttribution, attribution)
	if k := len(d.Children); k > 0 {
		end := &d.Children[k-1]
		if end.Kind == Retain && attrsEqual(f, end.Format) && attrsEqual(a, end.Attribution) {
			end.Len += n
			return
		}
	}
	if n > 0 {
		d.Children = append(d.Children, Op{Kind: Retain, Len: n, Format: f, Attribution: a})
	}
}

// DeleteChildren is lib0's delete: it extends a last delete.
func (d *Delta) DeleteChildren(n uint64) {
	d.mod()
	if k := len(d.Children); k > 0 && d.Children[k-1].Kind == Delete {
		d.Children[k-1].Len += n
		return
	}
	if n > 0 {
		d.Children = append(d.Children, Op{Kind: Delete, Len: n})
	}
}

func (d *Delta) putAttr(op *AttrOp) {
	d.mod()
	if _, ok := d.attrs[op.Key]; !ok {
		d.attrKeys = append(d.attrKeys, op.Key)
	}
	d.attrs[op.Key] = op
}

// SetAttr is lib0's set: the attribute's value, its attribution merged
// with the used one, and its previous value when hasPrev.
func (d *Delta) SetAttr(key string, v any, attribution map[string]any, prev any, hasPrev bool) {
	d.putAttr(&AttrOp{Kind: Set, Key: key, Value: v, PrevValue: prev, HasPrev: hasPrev, Attribution: mergeAttrs(d.UsedAttribution, attribution)})
}

// UnsetAttr is lib0's unset.
func (d *Delta) UnsetAttr(key string, attribution map[string]any, prev any, hasPrev bool) {
	d.putAttr(&AttrOp{Kind: Unset, Key: key, PrevValue: prev, HasPrev: hasPrev, Attribution: mergeAttrs(d.UsedAttribution, attribution)})
}

// UpdateAttr is lib0's update: an attribute changed by a nested delta.
func (d *Delta) UpdateAttr(key string, v *Delta) {
	d.putAttr(&AttrOp{Kind: Update, Key: key, Value: v})
}

// Done is lib0's done: it drops trailing retains without format and
// attribution and marks the delta done; a done delta cannot be changed
// (its builder methods panic, as lib0's throw).
func (d *Delta) Done() *Delta {
	if !d.done {
		d.done = true
		for n := len(d.Children); n > 0; n = len(d.Children) {
			end := d.Children[n-1]
			if end.Kind != Retain || end.Format != nil || end.Attribution != nil {
				break
			}
			d.Children = d.Children[:n-1]
		}
	}
	return d
}

// MarshalJSON writes lib0's toJSON: {"type":"delta"}, the name, attrs
// when there are any, children when there are any.
func (d *Delta) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`{"type":"delta"`)
	if d.HasName {
		b.WriteString(`,"name":`)
		writeJSON(&b, d.Name)
	}
	if len(d.attrs) > 0 {
		b.WriteString(`,"attrs":{`)
		for i, op := range d.Attrs() {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJSON(&b, op.Key)
			b.WriteByte(':')
			op.write(&b)
		}
		b.WriteByte('}')
	}
	if len(d.Children) > 0 {
		b.WriteString(`,"children":[`)
		for i := range d.Children {
			if i > 0 {
				b.WriteByte(',')
			}
			d.Children[i].write(&b)
		}
		b.WriteByte(']')
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func (op *AttrOp) write(b *bytes.Buffer) {
	switch op.Kind {
	case Set:
		// JSON.stringify leaves out a member holding undefined.
		b.WriteString(`{"type":"insert"`)
		if !isUndefined(op.Value) {
			b.WriteString(`,"value":`)
			writeJSON(b, op.Value)
		}
	case Unset:
		b.WriteString(`{"type":"delete"`)
	case Update:
		b.WriteString(`{"type":"modify","value":`)
		writeJSON(b, op.Value)
		b.WriteByte('}')
		return
	}
	if op.Attribution != nil {
		b.WriteString(`,"attribution":`)
		writeJSON(b, op.Attribution)
	}
	if op.HasPrev && !isUndefined(op.PrevValue) {
		b.WriteString(`,"prevValue":`)
		writeJSON(b, op.PrevValue)
	}
	b.WriteByte('}')
}

func (op *Op) write(b *bytes.Buffer) {
	switch op.Kind {
	case Delete:
		b.WriteString(`{"delete":`)
		b.WriteString(strconv.FormatUint(op.Len, 10))
		b.WriteByte('}')
		return
	case Text:
		b.WriteString(`{"type":"insert","insert":`)
		writeJSON(b, op.Text)
	case Insert:
		b.WriteString(`{"type":"insert","insert":`)
		writeJSON(b, op.Values)
	case Retain:
		b.WriteString(`{"type":"retain","retain":`)
		b.WriteString(strconv.FormatUint(op.Len, 10))
	case Modify:
		b.WriteString(`{"type":"modify","value":`)
		writeJSON(b, op.Value)
	}
	if op.Format != nil {
		b.WriteString(`,"format":`)
		writeJSON(b, op.Format)
	}
	if op.Attribution != nil {
		b.WriteString(`,"attribution":`)
		writeJSON(b, op.Attribution)
	}
	b.WriteByte('}')
}

// JSONer is a value that writes its own JSON, as a JavaScript object with
// a toJSON method does under JSON.stringify (a shared type inserted
// without rendering it deeply).
type JSONer interface{ ToJSON() any }

// writeJSON writes v as JSON.stringify writes the JavaScript value: a
// Uint8Array as an object of its indexes, undefined and NaN as null in
// an array, object members holding undefined left out.
func writeJSON(b *bytes.Buffer, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case *Delta:
		raw, _ := x.MarshalJSON()
		b.Write(raw)
	case JSONer:
		writeJSON(b, x.ToJSON())
	case string:
		writeString(b, x)
	case []byte:
		b.WriteByte('{')
		for i, c := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`"` + strconv.Itoa(i) + `":` + strconv.Itoa(int(c)))
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, el := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if isUndefined(el) {
				b.WriteString("null")
				continue
			}
			writeJSON(b, el)
		}
		b.WriteByte(']')
	case map[string]any:
		b.WriteByte('{')
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		first := true
		for _, k := range jsSorted(keys) {
			if isUndefined(x[k]) {
				continue
			}
			if !first {
				b.WriteByte(',')
			}
			first = false
			writeString(b, k)
			b.WriteByte(':')
			writeJSON(b, x[k])
		}
		b.WriteByte('}')
	case float64:
		if x != x || x > 1.7976931348623157e308 || x < -1.7976931348623157e308 {
			b.WriteString("null")
			return
		}
		raw, _ := json.Marshal(x)
		b.Write(raw)
	default:
		if isUndefined(v) {
			b.WriteString("null")
			return
		}
		raw, err := json.Marshal(v)
		if err != nil {
			b.WriteString("null")
			return
		}
		b.Write(raw)
	}
}

// writeString writes s as a JSON string; Go's encoder escapes <, > and &
// that JSON.stringify keeps, which a parsed comparison does not see.
func writeString(b *bytes.Buffer, s string) {
	raw, _ := json.Marshal(s)
	b.Write(raw)
}

// Undefined is set by package attribution to its undefined type's check.
var isUndefined = func(any) bool { return false }

// SetUndefined installs the check for JavaScript's undefined.
func SetUndefined(f func(any) bool) { isUndefined = f }

// jsOrder orders keys as a JavaScript object enumerates them: array-index
// keys ascending, then the rest in the order given.
func jsOrder(keys []string) []string {
	var idx, rest []string
	for _, k := range keys {
		if isIndex(k) {
			idx = append(idx, k)
		} else {
			rest = append(rest, k)
		}
	}
	slices.SortFunc(idx, func(a, b string) int {
		x, _ := strconv.ParseUint(a, 10, 32)
		y, _ := strconv.ParseUint(b, 10, 32)
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	})
	return append(idx, rest...)
}

// jsSorted is jsOrder for a Go map's keys, the rest sorted (a Go map has
// no insertion order).
func jsSorted(keys []string) []string {
	slices.Sort(keys)
	return jsOrder(keys)
}

func isIndex(k string) bool {
	if k == "" || (len(k) > 1 && k[0] == '0') {
		return false
	}
	n, err := strconv.ParseUint(k, 10, 32)
	return err == nil && n < 1<<32-1
}

// UTF16Len is the length of s in UTF-16 code units, the unit of a text
// insert's length.
func UTF16Len(s string) uint64 {
	n := uint64(0)
	for _, r := range s {
		n += uint64(utf16.RuneLen(r))
	}
	return n
}
