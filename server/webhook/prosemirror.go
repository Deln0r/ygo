package webhook

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	ygo "github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/doc"
)

// ProseMirrorJSON is the document Hocuspocus's webhook sends by default
// (TiptapTransformer.fromYdoc): an object with, for each root of d,
// y-prosemirror's yDocToProsemirrorJSON of that root, as JSON.stringify
// writes it. Each root is read as an XmlFragment, as getXmlFragment
// reads a root no one typed: elements become {type, attrs, content},
// texts become text nodes with marks. Where y-prosemirror throws, it
// returns an error: a root that holds anything but XML elements and
// texts (Text or Array content), an XmlHook, a value JSON.stringify
// refuses (a BigInt), or a root typed as Text or XmlText by server code
// (getXmlFragment throws on a root of another type; a root typed as Map
// or Array is not told from one no one typed, and reads as a fragment).
//
// The roots are written in name order (Hocuspocus: the order the
// document first saw them), array-index names first as JavaScript does.
func ProseMirrorJSON(d *ygo.Doc) (json.RawMessage, error) {
	t := d.ReadTxn()
	defer t.Close()
	return proseMirror(t)
}

// proseMirror is ProseMirrorJSON under a read transaction already open.
func proseMirror(t *doc.Transaction) (json.RawMessage, error) {
	roots := t.RootBranches()
	names := make([]string, 0, len(roots))
	for name := range roots {
		names = append(names, name)
	}
	sort.Strings(names)
	names = anyval.JSOrder(names)
	b := []byte{'{'}
	for _, name := range names {
		r := roots[name]
		switch r.TypeRef {
		case block.TypeRefMap, block.TypeRefText, block.TypeRefXmlText, block.TypeRefXmlHook, block.TypeRefXmlElement:
			return nil, fmt.Errorf(`webhook: getXmlFragment throws "Type with the name %s has already been defined with a different constructor"`, name)
		}
		if name == "__proto__" {
			// data[field] = ... sets the object's prototype: the root is
			// converted (y-prosemirror can throw) but not written, so
			// JSON.stringify never sees it.
			if _, err := fragmentValue(r); err != nil {
				return nil, err
			}
			continue
		}
		one, err := appendFragment(nil, r)
		if err != nil {
			return nil, err
		}
		if len(b) > 1 {
			b = append(b, ',')
		}
		b = anyval.AppendStringify(b, name)
		b = append(b, ':')
		b = append(b, one...)
	}
	return append(b, '}'), nil
}

// appendFragment writes yXmlFragmentToProsemirrorJSON of f.
func appendFragment(b []byte, f *block.Branch) ([]byte, error) {
	v, err := fragmentValue(f)
	if err != nil {
		return b, err
	}
	return appendJSON(b, v)
}

// fragmentValue is yXmlFragmentToProsemirrorJSON of f, before
// JSON.stringify.
func fragmentValue(f *block.Branch) (jsValue, error) {
	children, err := listValues(f)
	if err != nil {
		return nil, err
	}
	content := make([]jsValue, 0, len(children))
	for _, c := range children {
		v, err := serialize(c)
		if err != nil {
			return nil, err
		}
		content = append(content, v) // not flattened at the top
	}
	return newObject([]string{"type", "content"}, map[string]jsValue{"type": "doc", "content": content}), nil
}

// serialize is y-prosemirror's serialize: an XmlText as its text nodes
// (an array), an XmlElement as a node, anything else an error.
func serialize(v jsValue) (jsValue, error) {
	br, ok := v.(*block.Branch)
	if !ok {
		return nil, errUnexpected
	}
	switch br.TypeRef {
	case block.TypeRefXmlText:
		ops, err := toDelta(br)
		if err != nil {
			return nil, err
		}
		nodes := make([]jsValue, 0, len(ops))
		for _, op := range ops {
			keys := []string{"type", "text"}
			vals := map[string]jsValue{"type": "text", "text": op.insert}
			if op.attrs != nil {
				marks := make([]jsValue, 0, len(op.attrs.keys))
				for _, k := range op.attrs.keys {
					if isUndefined(op.attrs.vals[k]) {
						// Object.keys(undefined) in y-prosemirror.
						return nil, errNotObject
					}
					marks = append(marks, newObject([]string{"type", "attrs"}, map[string]jsValue{
						"type":  markName(k),
						"attrs": op.attrs.vals[k],
					}))
				}
				keys = append(keys, "marks")
				vals["marks"] = marks
			}
			nodes = append(nodes, newObject(keys, vals))
		}
		return nodes, nil
	case block.TypeRefXmlElement:
		keys := []string{"type"}
		vals := map[string]jsValue{"type": br.Name}
		attrs := attributes(br)
		if len(attrs.keys) > 0 {
			keys = append(keys, "attrs")
			vals["attrs"] = attrs
		}
		children, err := listValues(br)
		if err != nil {
			return nil, err
		}
		if len(children) > 0 {
			content := make([]jsValue, 0, len(children))
			for _, c := range children {
				s, err := serialize(c)
				if err != nil {
					return nil, err
				}
				if nodes, ok := s.([]jsValue); ok { // .flat()
					content = append(content, nodes...)
				} else {
					content = append(content, s)
				}
			}
			keys = append(keys, "content")
			vals["content"] = content
		}
		return newObject(keys, vals), nil
	}
	return nil, errUnexpected
}

// markName is y-prosemirror's yattr2markname: the name of a mark stored
// under a hashed key (name--XXXXXXXX, for marks that may overlap).
func markName(key string) string {
	const suffix = 10 // "--" and 8 characters
	if len(key) < suffix || key[len(key)-suffix:len(key)-suffix+2] != "--" {
		return key
	}
	for i := len(key) - 8; i < len(key); i++ {
		c := key[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '+' && c != '/' && c != '=' {
			return key
		}
	}
	return key[:len(key)-suffix]
}

// listValues is yjs's typeListToArray: the elements of the visible
// countable items of a branch's list, in order.
func listValues(br *block.Branch) ([]jsValue, error) {
	var out []jsValue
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
func contentValues(it *block.Item) []jsValue {
	c := it.Content
	switch c.Kind {
	case block.KindType:
		return []jsValue{c.Branch}
	case block.KindString:
		return stringUnits(c.Str)
	case block.KindAny, block.KindEmbed:
		out := make([]jsValue, len(c.Anys))
		for i, v := range c.Anys {
			out[i] = anyValue{v: v, o: c.Orders.Of(i)}
		}
		return out
	case block.KindJSON:
		out := make([]jsValue, len(c.JSONStrs))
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
		return []jsValue{anyValue{v: c.Bytes}}
	case block.KindDoc:
		// A subdocument: its Doc object, whose toJSON in yjs is an
		// object of its roots, none loaded here.
		return []jsValue{jsObject{vals: map[string]jsValue{}}}
	}
	return nil
}

// lastValue is the value a map entry holds: the last element of its
// item's content (yjs: content.getContent()[length - 1]).
func lastValue(it *block.Item) jsValue {
	vals := contentValues(it)
	if len(vals) == 0 {
		return undefinedValue{}
	}
	return vals[len(vals)-1]
}

// attributes is YXmlElement.getAttributes(): the visible entries of the
// branch's map, in the order yjs's _map holds them.
func attributes(br *block.Branch) jsObject {
	var keys []string
	vals := map[string]jsValue{}
	for _, k := range br.MapKeys() {
		it := br.Map[k]
		if it == nil || it.IsDeleted() {
			continue
		}
		keys = append(keys, k)
		vals[k] = lastValue(it)
	}
	return newObject(keys, vals)
}

// deltaOp is one op of YText.toDelta: an insert and the attributes in
// effect (nil when none were).
type deltaOp struct {
	insert jsValue
	attrs  *jsObject
}

// toDelta is yjs 13.6.33's YText.toDelta without snapshots: strings
// joined until the next format marker or embed, attributes in the order
// the markers set them, a null value removing the key.
func toDelta(br *block.Branch) ([]deltaOp, error) {
	var ops []deltaOp
	var curKeys []string
	cur := map[string]jsValue{}
	var str strings.Builder
	current := func() *jsObject {
		if len(curKeys) == 0 {
			return nil
		}
		vals := make(map[string]jsValue, len(cur))
		for k, v := range cur {
			vals[k] = v
		}
		o := newObject(curKeys, vals)
		return &o
	}
	packStr := func() {
		if str.Len() > 0 {
			ops = append(ops, deltaOp{insert: str.String(), attrs: current()})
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
			if v, ok := cur["ychange"]; ok && !isUndefined(v) {
				packStr()
				remove("ychange")
			}
			str.WriteString(c.Str)
		case block.KindType, block.KindEmbed:
			packStr()
			ops = append(ops, deltaOp{insert: contentValues(it)[0], attrs: current()})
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

// typeToJSON is a shared type's toJSON in yjs 13.6.33: the XML types'
// toString, a Text's string, a Map's entries and an Array's elements
// with their nested types converted the same way.
func typeToJSON(br *block.Branch) (jsValue, error) {
	switch br.TypeRef {
	case block.TypeRefXmlElement, block.TypeRefXmlFragment, block.TypeRefXmlText:
		return typeToString(br)
	case block.TypeRefText:
		return textString(br), nil
	case block.TypeRefMap, block.TypeRefXmlHook:
		var keys []string
		vals := map[string]jsValue{}
		for _, k := range br.MapKeys() {
			it := br.Map[k]
			if it == nil || it.IsDeleted() {
				continue
			}
			v := lastValue(it)
			if nb, ok := v.(*block.Branch); ok {
				j, err := typeToJSON(nb)
				if err != nil {
					return nil, err
				}
				v = j
			}
			keys = append(keys, k)
			vals[k] = v
		}
		return newObject(keys, vals), nil
	}
	// An Array.
	vals, _ := listValues(br)
	out := make([]jsValue, len(vals))
	for i, v := range vals {
		if nb, ok := v.(*block.Branch); ok {
			j, err := typeToJSON(nb)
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

// typeToString is a shared type's toString in yjs 13.6.33.
func typeToString(br *block.Branch) (string, error) {
	switch br.TypeRef {
	case block.TypeRefXmlElement:
		attrs := attributes(br)
		keys := append([]string(nil), attrs.keys...)
		sort.SliceStable(keys, func(i, j int) bool { return jsLess(keys[i], keys[j]) })
		s := "<" + jsLower(br.Name)
		for _, k := range keys {
			s += " "
			v, err := jsString(attrs.vals[k])
			if err != nil {
				return "", err
			}
			s += k + `="` + v + `"`
		}
		inner, err := listString(br)
		if err != nil {
			return "", err
		}
		return s + ">" + inner + "</" + jsLower(br.Name) + ">", nil
	case block.TypeRefXmlFragment:
		return listString(br)
	case block.TypeRefXmlText:
		return xmlTextString(br)
	case block.TypeRefText:
		return textString(br), nil
	}
	// Map, Array, XmlHook: Object.prototype.toString.
	return "[object Object]", nil
}

// listString is YXmlFragment.toString: each child's toString, joined.
func listString(br *block.Branch) (string, error) {
	vals, _ := listValues(br)
	s := ""
	for _, v := range vals {
		if v == nil || isUndefined(v) {
			// null.toString() throws.
			return "", errUnexpectedToString
		}
		part, err := jsString(v)
		if err != nil {
			return "", err
		}
		s += part
	}
	return s, nil
}

var errUnexpectedToString = errors.New(`webhook: toString throws "Cannot read properties of null (reading 'toString')"`)

// xmlTextString is YXmlText.toString: each op of the delta wrapped in a
// tag per attribute, tags and their attributes in sorted order.
func xmlTextString(br *block.Branch) (string, error) {
	ops, err := toDelta(br)
	if err != nil {
		return "", err
	}
	s := ""
	for _, op := range ops {
		type node struct {
			name  string
			attrs []string
		}
		var nodes []node
		if op.attrs != nil {
			for _, name := range op.attrs.keys {
				keys, vals := forInKeys(op.attrs.vals[name])
				keys = append([]string(nil), keys...)
				sort.SliceStable(keys, func(i, j int) bool { return jsLess(keys[i], keys[j]) })
				n := node{name: name}
				for _, k := range keys {
					v, err := jsString(vals[k])
					if err != nil {
						return "", err
					}
					n.attrs = append(n.attrs, " "+k+`="`+v+`"`)
				}
				nodes = append(nodes, n)
			}
		}
		sort.SliceStable(nodes, func(i, j int) bool { return jsLess(nodes[i].name, nodes[j].name) })
		for _, n := range nodes {
			s += "<" + n.name
			for _, a := range n.attrs {
				s += a
			}
			s += ">"
		}
		ins, err := jsString(op.insert)
		if err != nil {
			return "", err
		}
		s += ins
		for i := len(nodes) - 1; i >= 0; i-- {
			s += "</" + nodes[i].name + ">"
		}
	}
	return s, nil
}

// stringUnits is a string's content as yjs's ContentString.getContent
// gives it, one element per UTF-16 unit. A character outside the Basic
// Multilingual Plane is its first unit's element, the second empty, so
// joining the elements gives the string back (nothing here reads one
// half alone).
func stringUnits(s string) []jsValue {
	var out []jsValue
	for _, r := range s {
		out = append(out, string(r))
		if r > 0xFFFF {
			out = append(out, "")
		}
	}
	return out
}
