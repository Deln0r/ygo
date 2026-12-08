package jsview

import (
	"errors"
	"sort"
	"strings"

	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/block"
)

// ListValues is yjs's typeListToArray: the elements of the visible
// countable items of a branch's list, in order.
func ListValues(br *block.Branch) ([]Value, error) {
	var out []Value
	for it := br.Start; it != nil; it = it.Right {
		if it.IsDeleted() || !it.IsCountable() {
			continue
		}
		out = append(out, contentValues(it)...)
	}
	return out, nil
}

// contentValues is an item's content.getContent(): one value per
// element.
func contentValues(it *block.Item) []Value {
	c := it.Content
	switch c.Kind {
	case block.KindType:
		return []Value{c.Branch}
	case block.KindString:
		return StringUnits(c.Str)
	case block.KindAny, block.KindEmbed:
		out := make([]Value, len(c.Anys))
		for i, v := range c.Anys {
			out[i] = anyValue{v: v, o: c.Orders.Of(i)}
		}
		return out
	case block.KindJSON:
		out := make([]Value, len(c.JSONStrs))
		for i, s := range c.JSONStrs {
			v, err := anyval.ParseJSON([]byte(s))
			if err != nil {
				out[i] = undefinedValue{}
				continue
			}
			out[i] = anyValue{v: v}
		}
		return out
	case block.KindBinary:
		return []Value{anyValue{v: c.Bytes}}
	case block.KindDoc:
		// A subdocument: its Doc object, whose toJSON in yjs is an
		// object of its roots, none loaded here.
		return []Value{Object{Vals: map[string]Value{}}}
	}
	return nil
}

// lastValue is the value a map entry holds: the last element of its
// item's content (yjs: content.getContent()[length - 1]).
func lastValue(it *block.Item) Value {
	vals := contentValues(it)
	if len(vals) == 0 {
		return undefinedValue{}
	}
	return vals[len(vals)-1]
}

// attributes is YXmlElement.getAttributes(): the visible entries of the
// branch's map, in the order yjs's _map holds them.
func Attributes(br *block.Branch) Object {
	var keys []string
	vals := map[string]Value{}
	for _, k := range br.MapKeys() {
		it := br.Map[k]
		if it == nil || it.IsDeleted() {
			continue
		}
		keys = append(keys, k)
		vals[k] = lastValue(it)
	}
	return NewObject(keys, vals)
}

// DeltaOp is one op of YText.ToDelta: an insert and the attributes in
// effect (nil when none were).
type DeltaOp struct {
	Insert Value
	Attrs  *Object
}

// ToDelta is yjs 13.6.33's YText.ToDelta without snapshots: strings
// joined until the next format marker or embed, attributes in the order
// the markers set them, a null value removing the key.
func ToDelta(br *block.Branch) ([]DeltaOp, error) {
	var ops []DeltaOp
	var curKeys []string
	cur := map[string]Value{}
	var str strings.Builder
	current := func() *Object {
		if len(curKeys) == 0 {
			return nil
		}
		vals := make(map[string]Value, len(cur))
		for k, v := range cur {
			vals[k] = v
		}
		o := NewObject(curKeys, vals)
		return &o
	}
	packStr := func() {
		if str.Len() > 0 {
			ops = append(ops, DeltaOp{Insert: str.String(), Attrs: current()})
			str.Reset()
		}
	}
	remove := func(key string) {
		delete(cur, key)
		for i, k := range curKeys {
			if k == key {
				curKeys = append(curKeys[:i:i], curKeys[i+1:]...)
				break
			}
		}
	}
	for it := br.Start; it != nil; it = it.Right {
		if it.IsDeleted() {
			continue
		}
		c := it.Content
		switch c.Kind {
		case block.KindString:
			// yjs clears a ychange attribute (snapshot rendering's own)
			// before a string, when no snapshot is given.
			if v, ok := cur["ychange"]; ok && !IsUndefined(v) {
				packStr()
				remove("ychange")
			}
			str.WriteString(c.Str)
		case block.KindType, block.KindEmbed:
			packStr()
			ops = append(ops, DeltaOp{Insert: contentValues(it)[0], Attrs: current()})
		case block.KindFormat:
			packStr()
			var v any
			if len(c.Anys) > 0 {
				v = c.Anys[0]
			}
			if v == nil {
				if _, ok := cur[c.FormatKey]; ok {
					remove(c.FormatKey)
				}
				continue
			}
			if _, ok := cur[c.FormatKey]; !ok {
				curKeys = append(curKeys, c.FormatKey)
			}
			cur[c.FormatKey] = anyValue{v: v, o: c.Orders.Of(0)}
		}
	}
	packStr()
	return ops, nil
}

// TypeToJSON is a shared type's toJSON in yjs 13.6.33: the XML types'
// toString, a Text's string, a Map's entries and an Array's elements
// with their nested types converted the same way.
func TypeToJSON(br *block.Branch) (Value, error) {
	switch br.TypeRef {
	case block.TypeRefXmlElement, block.TypeRefXmlFragment, block.TypeRefXmlText:
		return TypeToString(br)
	case block.TypeRefText:
		return textString(br), nil
	case block.TypeRefMap, block.TypeRefXmlHook:
		var keys []string
		vals := map[string]Value{}
		for _, k := range br.MapKeys() {
			it := br.Map[k]
			if it == nil || it.IsDeleted() {
				continue
			}
			v := lastValue(it)
			if nb, ok := v.(*block.Branch); ok {
				j, err := TypeToJSON(nb)
				if err != nil {
					return nil, err
				}
				v = j
			}
			keys = append(keys, k)
			vals[k] = v
		}
		return NewObject(keys, vals), nil
	}
	// An Array.
	vals, _ := ListValues(br)
	out := make([]Value, len(vals))
	for i, v := range vals {
		if nb, ok := v.(*block.Branch); ok {
			j, err := TypeToJSON(nb)
			if err != nil {
				return nil, err
			}
			v = j
		}
		out[i] = v
	}
	return out, nil
}

// textString is YText.toString: the visible strings.
func textString(br *block.Branch) string {
	var s strings.Builder
	for it := br.Start; it != nil; it = it.Right {
		if !it.IsDeleted() && it.IsCountable() && it.Content.Kind == block.KindString {
			s.WriteString(it.Content.Str)
		}
	}
	return s.String()
}

// TypeToString is a shared type's toString in yjs 13.6.33. It fails where
// yjs throws.
func TypeToString(br *block.Branch) (string, error) { return conv{}.typeStr(br) }

// ToString is TypeToString for ygo's own toString methods, which cannot
// fail: where yjs throws (a null child in a fragment, an object value with
// its own toString key) it writes what String gives a null, an undefined
// or a plain object, and goes on.
func ToString(br *block.Branch) string {
	s, _ := conv{lenient: true}.typeStr(br)
	return s
}

func (c conv) typeStr(br *block.Branch) (string, error) {
	switch br.TypeRef {
	case block.TypeRefXmlElement:
		// for...in over getAttributes(): its own keys and, where an
		// attribute is named __proto__, its prototype's.
		var raw []string
		rawVals := map[string]Value{}
		for _, k := range br.MapKeys() {
			it := br.Map[k]
			if it == nil || it.IsDeleted() {
				continue
			}
			raw = append(raw, k)
			rawVals[k] = lastValue(it)
		}
		keys, vals := forIn(raw, rawVals, 0)
		keys = append([]string(nil), keys...)
		sort.SliceStable(keys, func(i, j int) bool { return Less(keys[i], keys[j]) })
		var b strings.Builder
		b.WriteString("<")
		b.WriteString(Lower(br.Name))
		for _, k := range keys {
			v, err := c.str(vals[k])
			if err != nil {
				return "", err
			}
			b.WriteString(" ")
			b.WriteString(k)
			b.WriteString(`="`)
			b.WriteString(v)
			b.WriteString(`"`)
		}
		inner, err := c.listStr(br)
		if err != nil {
			return "", err
		}
		b.WriteString(">")
		b.WriteString(inner)
		b.WriteString("</")
		b.WriteString(Lower(br.Name))
		b.WriteString(">")
		return b.String(), nil
	case block.TypeRefXmlFragment:
		return c.listStr(br)
	case block.TypeRefXmlText:
		return c.xmlTextStr(br)
	case block.TypeRefText:
		return textString(br), nil
	}
	// Map, Array, XmlHook: Object.prototype.toString.
	return "[object Object]", nil
}

// listStr is YXmlFragment.toString: each child's toString, joined.
func (c conv) listStr(br *block.Branch) (string, error) {
	vals, _ := ListValues(br)
	var b strings.Builder
	for _, v := range vals {
		if !c.lenient && nullish(v) {
			// null.toString() throws.
			return "", ErrNullToString
		}
		part, err := c.str(v)
		if err != nil {
			return "", err
		}
		b.WriteString(part)
	}
	return b.String(), nil
}

// nullish reports whether v is null or undefined, as built or as stored.
func nullish(v Value) bool {
	if v == nil || IsUndefined(v) {
		return true
	}
	if a, ok := v.(anyValue); ok {
		switch a.v.(type) {
		case nil, block.Undefined:
			return true
		}
	}
	return false
}

// ErrNullToString is the TypeError of a null or undefined child's toString
// in YXmlFragment.toString.
var ErrNullToString = errors.New(`toString throws "Cannot read properties of null (reading 'toString')"`)

// XMLTextString is YXmlText.toString: each op of the delta wrapped in a
// tag per attribute, tags and their attributes in sorted order. It fails
// where yjs throws.
func XMLTextString(br *block.Branch) (string, error) { return conv{}.xmlTextStr(br) }

func (c conv) xmlTextStr(br *block.Branch) (string, error) {
	ops, err := ToDelta(br)
	if err != nil {
		return "", err
	}
	var s strings.Builder
	for _, op := range ops {
		type node struct {
			name  string
			attrs []string
		}
		var nodes []node
		if op.Attrs != nil {
			for _, name := range op.Attrs.Keys {
				keys, vals := ForInKeys(op.Attrs.Vals[name])
				keys = append([]string(nil), keys...)
				sort.SliceStable(keys, func(i, j int) bool { return Less(keys[i], keys[j]) })
				n := node{name: name}
				for _, k := range keys {
					v, err := c.str(vals[k])
					if err != nil {
						return "", err
					}
					n.attrs = append(n.attrs, " "+k+`="`+v+`"`)
				}
				nodes = append(nodes, n)
			}
		}
		sort.SliceStable(nodes, func(i, j int) bool { return Less(nodes[i].name, nodes[j].name) })
		for _, n := range nodes {
			s.WriteString("<" + n.name)
			for _, a := range n.attrs {
				s.WriteString(a)
			}
			s.WriteString(">")
		}
		ins, err := c.str(op.Insert)
		if err != nil {
			return "", err
		}
		s.WriteString(ins)
		for i := len(nodes) - 1; i >= 0; i-- {
			s.WriteString("</" + nodes[i].name + ">")
		}
	}
	return s.String(), nil
}

// StringUnits is a string's content as yjs's ContentString.getContent
// gives it, one element per UTF-16 unit. A character outside the Basic
// Multilingual Plane is its first unit's element, the second empty, so
// joining the elements gives the string back (nothing here reads one
// half alone).
func StringUnits(s string) []Value {
	var out []Value
	for _, r := range s {
		out = append(out, string(r))
		if r > 0xFFFF {
			out = append(out, "")
		}
	}
	return out
}
