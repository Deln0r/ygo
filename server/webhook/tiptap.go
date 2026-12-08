package webhook

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"unicode/utf8"

	ygo "github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/encoding"
)

// Schema is the part of a ProseMirror schema ProseMirrorToYdoc needs: the
// node and mark types in rank order, each with its attributes in the order
// the spec declares them. StarterKitSchema is Tiptap's default.
type Schema struct {
	Nodes []NodeSpec
	Marks []MarkSpec
}

// NodeSpec is a node type: its name and attributes.
type NodeSpec struct {
	Name  string
	Attrs []AttrSpec
}

// MarkSpec is a mark type: its name, attributes, and whether a mark of the
// type can sit beside another of the same type (its spec's excludes leaves
// the type out), which y-prosemirror writes under a hashed name.
type MarkSpec struct {
	Name        string
	Attrs       []AttrSpec
	Overlapping bool
}

// AttrSpec is an attribute: its name and default. Required means it has no
// default, so a node or mark given an attributes object without it is an
// error.
type AttrSpec struct {
	Name     string
	Default  any // nil, string, bool, int64 or float64
	Required bool
}

// StarterKitSchema is the schema of Tiptap's StarterKit extension
// (@tiptap/starter-kit 3.35.2, getSchema([StarterKit])), the one
// Hocuspocus's TiptapTransformer uses by default.
func StarterKitSchema() *Schema {
	return &Schema{
		Nodes: []NodeSpec{
			{Name: "paragraph"},
			{Name: "blockquote"},
			{Name: "bulletList"},
			{Name: "codeBlock", Attrs: []AttrSpec{{Name: "language"}}},
			{Name: "doc"},
			{Name: "hardBreak"},
			{Name: "heading", Attrs: []AttrSpec{{Name: "level", Default: int64(1)}}},
			{Name: "horizontalRule"},
			{Name: "listItem"},
			{Name: "orderedList", Attrs: []AttrSpec{{Name: "start", Default: int64(1)}, {Name: "type"}}},
			{Name: "text"},
		},
		Marks: []MarkSpec{
			{Name: "link", Attrs: []AttrSpec{{Name: "href"}, {Name: "target", Default: "_blank"}, {Name: "rel", Default: "noopener noreferrer nofollow"}, {Name: "class"}, {Name: "title"}}},
			{Name: "bold"},
			{Name: "code"},
			{Name: "italic"},
			{Name: "strike"},
			{Name: "underline"},
		},
	}
}

// pmNode is a ProseMirror node as Node.fromJSON builds it: a text node's
// text, or an element's type, attributes and content; the marks of both.
type pmNode struct {
	text    *string // a text node: its text, as JavaScript holds it (WTF-8)
	typ     *NodeSpec
	attrs   []attrValue
	marks   []pmMark
	content []*pmNode
}

type attrValue struct {
	name  string
	value any // a JSON value as anyval.ParseJSON gives it
}

type pmMark struct {
	spec  *MarkSpec
	rank  int
	attrs []attrValue
}

// ProseMirrorToYdoc converts ProseMirror JSON into the V1 state of a
// document whose root field holds it as y-prosemirror writes it, as
// Hocuspocus's TiptapTransformer.toYdoc does (prosemirrorJSONToYDoc): the
// JSON read as prosemirror-model 1.25's Node.fromJSON reads it against
// schema (unknown node and mark types refused, attributes defaulted, extra
// ones dropped, marks put in rank order, adjacent texts with the same marks
// joined), then the root node's content written into the field's
// XmlFragment as y-prosemirror 1.3.7 writes it into an empty fragment.
// clientID is the document's client ID (y-prosemirror draws a random one),
// 1 to ygo.MaxClientID: a ygo document cannot be given ID 0, so it is
// refused. A nil schema is StarterKitSchema. The other errors are
// Node.fromJSON's.
func ProseMirrorToYdoc(schema *Schema, field string, raw []byte, clientID uint64) ([]byte, error) {
	v, err := anyval.ParseJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("webhook: ProseMirror JSON: %w", err)
	}
	return proseMirrorValueToYdoc(schema, field, v, clientID)
}

// proseMirrorValueToYdoc is ProseMirrorToYdoc of JSON already parsed (as
// anyval.ParseJSON gives it): a create answer's field goes in as
// Hocuspocus hands it to the transformer, -0 and an Infinity included,
// which a JSON text would not carry.
func proseMirrorValueToYdoc(schema *Schema, field string, v any, clientID uint64) ([]byte, error) {
	if clientID == 0 || clientID > ygo.MaxClientID {
		return nil, fmt.Errorf("webhook: client ID %d is not between 1 and %d", clientID, uint64(ygo.MaxClientID))
	}
	if schema == nil {
		schema = StarterKitSchema()
	}
	root, err := nodeFromJSON(schema, v)
	if err != nil {
		return nil, err
	}
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: clientID})
	txn := d.WriteTxn()
	frag := ygo.XmlFragmentIn(txn, field)
	err = writeChildren(txn, root, func(i uint64, el bool, name string) (any, error) {
		if el {
			return frag.InsertXmlElement(txn, i, name), nil
		}
		return frag.InsertXmlText(txn, i), nil
	})
	txn.Commit()
	if err != nil {
		return nil, err
	}
	return ygo.EncodeStateAsUpdate(d), nil
}

// jsField is json[name] for a JavaScript value that may be an object.
func jsField(v any, name string) (any, bool) {
	if o, ok := v.(*anyval.Object); ok {
		x, ok := o.Vals[name]
		return x, ok
	}
	return nil, false
}

// truthy is JavaScript's truthiness of a parsed JSON value.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0 && !math.IsNaN(x)
	case string:
		return x != ""
	}
	return true
}

// jsString is String(v) for the parsed values a type name can be.
func jsString(v any, present bool) string {
	if !present {
		return "undefined"
	}
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return string(anyval.AppendStringify(nil, x))
	case []any:
		return "array"
	}
	return "[object Object]"
}

// nodeFromJSON is prosemirror-model's Node.fromJSON, its checks in its
// order: marks, then a text node's text, then the content, then the type.
func nodeFromJSON(s *Schema, v any) (*pmNode, error) {
	if !truthy(v) {
		return nil, errors.New("webhook: Invalid input for Node.fromJSON")
	}
	var marks []pmMark
	if mv, ok := jsField(v, "marks"); ok && truthy(mv) {
		list, ok := mv.([]any)
		if !ok {
			return nil, errors.New("webhook: Invalid mark data for Node.fromJSON")
		}
		for _, m := range list {
			mark, err := markFromJSON(s, m)
			if err != nil {
				return nil, err
			}
			marks = append(marks, mark)
		}
	}
	tv, tok := jsField(v, "type")
	if ts, ok := tv.(string); ok && ts == "text" {
		text, ok := jsField(v, "text")
		str, isStr := text.(string)
		if !ok || !isStr {
			return nil, errors.New("webhook: Invalid text node in JSON")
		}
		if str == "" {
			return nil, errors.New("webhook: Empty text nodes are not allowed")
		}
		return &pmNode{text: &str, marks: setFrom(marks)}, nil
	}
	cv, _ := jsField(v, "content")
	content, err := fragmentFromJSON(s, cv)
	if err != nil {
		return nil, err
	}
	var spec *NodeSpec
	if ts, ok := tv.(string); ok {
		for i := range s.Nodes {
			if s.Nodes[i].Name == ts && ts != "text" {
				spec = &s.Nodes[i]
				break
			}
		}
	}
	if spec == nil {
		return nil, fmt.Errorf("webhook: Unknown node type: %s", jsString(tv, tok))
	}
	av, _ := jsField(v, "attrs")
	attrs, err := computeAttrs(spec.Attrs, av)
	if err != nil {
		return nil, err
	}
	return &pmNode{typ: spec, attrs: attrs, marks: setFrom(marks), content: content}, nil
}

// markFromJSON is Mark.fromJSON.
func markFromJSON(s *Schema, v any) (pmMark, error) {
	if !truthy(v) {
		return pmMark{}, errors.New("webhook: Invalid input for Mark.fromJSON")
	}
	tv, tok := jsField(v, "type")
	if ts, ok := tv.(string); ok {
		for i := range s.Marks {
			if s.Marks[i].Name == ts {
				av, _ := jsField(v, "attrs")
				attrs, err := computeAttrs(s.Marks[i].Attrs, av)
				if err != nil {
					return pmMark{}, err
				}
				return pmMark{spec: &s.Marks[i], rank: i, attrs: attrs}, nil
			}
		}
	}
	return pmMark{}, fmt.Errorf("webhook: There is no mark type %s in this schema", jsString(tv, tok))
}

// computeAttrs is NodeType.computeAttrs / MarkType.create's: no attributes
// object (a falsy value) gives the defaults when every attribute has one;
// otherwise each attribute is the object's value (a falsy object gives
// itself, as `value && value[name]` does), or its default, or an error.
func computeAttrs(specs []AttrSpec, v any) ([]attrValue, error) {
	allDefaults := true
	for _, a := range specs {
		if a.Required {
			allDefaults = false
		}
	}
	out := make([]attrValue, 0, len(specs))
	for _, a := range specs {
		var given any
		present := false
		switch {
		case !truthy(v) && allDefaults:
		case !truthy(v):
			given, present = v, true
		default:
			given, present = jsField(v, a.Name)
		}
		if !present {
			if a.Required {
				return nil, fmt.Errorf("webhook: No value supplied for attribute %s", a.Name)
			}
			given = jsDefault(a.Default)
		}
		out = append(out, attrValue{name: a.Name, value: given})
	}
	return out, nil
}

// jsDefault is an attribute's default as JSON parses it: a Go integer is
// the JavaScript number it stands for, so a default and an equal value an
// answer gives compare equal (compareDeep) and write the same.
func jsDefault(v any) any {
	switch x := v.(type) {
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case int32:
		return float64(x)
	}
	return v
}

// setFrom is Mark.setFrom: the marks sorted by rank (a stable sort).
func setFrom(marks []pmMark) []pmMark {
	sort.SliceStable(marks, func(i, j int) bool { return marks[i].rank < marks[j].rank })
	return marks
}

// fragmentFromJSON is Fragment.fromJSON with Fragment.fromArray's joining
// of a text node to the one before it when their markup is the same.
func fragmentFromJSON(s *Schema, v any) ([]*pmNode, error) {
	if !truthy(v) {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, errors.New("webhook: Invalid input for Fragment.fromJSON")
	}
	nodes := make([]*pmNode, 0, len(list))
	for _, el := range list {
		n, err := nodeFromJSON(s, el)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	var out []*pmNode
	for i, n := range nodes {
		if i > 0 && n.text != nil && sameMarkup(nodes[i-1], n) {
			last := out[len(out)-1]
			joined := *last.text + *n.text
			out[len(out)-1] = &pmNode{text: &joined, marks: last.marks}
			continue
		}
		out = append(out, n)
	}
	return out, nil
}

// sameMarkup is Node.sameMarkup for two nodes: the same type, attributes
// and marks.
func sameMarkup(a, b *pmNode) bool {
	if (a.text != nil) != (b.text != nil) || a.typ != b.typ || len(a.marks) != len(b.marks) {
		return false
	}
	if !sameAttrs(a.attrs, b.attrs) {
		return false
	}
	for i := range a.marks {
		if a.marks[i].spec != b.marks[i].spec || !sameAttrs(a.marks[i].attrs, b.marks[i].attrs) {
			return false
		}
	}
	return true
}

func sameAttrs(a, b []attrValue) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].name != b[i].name || !compareDeep(a[i].value, b[i].value) {
			return false
		}
	}
	return true
}

// compareDeep is prosemirror-model's compareDeep for parsed JSON values.
func compareDeep(a, b any) bool {
	switch x := a.(type) {
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !compareDeep(x[i], y[i]) {
				return false
			}
		}
		return true
	case *anyval.Object:
		y, ok := b.(*anyval.Object)
		if !ok || len(x.Keys) != len(y.Keys) {
			return false
		}
		for _, k := range x.Keys {
			yv, ok := y.Vals[k]
			if !ok || !compareDeep(x.Vals[k], yv) {
				return false
			}
		}
		return true
	case float64:
		y, ok := b.(float64)
		return ok && x == y
	}
	return a == b
}

// writeChildren writes n's content as y-prosemirror's updateYFragment
// writes it into an empty fragment: consecutive text nodes as one XmlText
// (normalizePNodeContent), each child inserted at its index by insert,
// which returns the new *ygo.XmlElement or *ygo.XmlText.
func writeChildren(txn *ygo.TransactionMut, n *pmNode, insert func(i uint64, el bool, name string) (any, error)) error {
	var i uint64
	for c := 0; c < len(n.content); i++ {
		child := n.content[c]
		if child.text != nil {
			j := c
			for j < len(n.content) && n.content[j].text != nil {
				j++
			}
			x, err := insert(i, false, "")
			if err != nil {
				return err
			}
			if err := writeText(txn, x.(*ygo.XmlText), n.content[c:j]); err != nil {
				return err
			}
			c = j
			continue
		}
		x, err := insert(i, true, child.typ.Name)
		if err != nil {
			return err
		}
		if err := writeElement(txn, x.(*ygo.XmlElement), child); err != nil {
			return err
		}
		c++
	}
	return nil
}

// writeElement fills an element as y-prosemirror's createTypeFromElementNode
// and yjs's prelim integration do: the children first (YXmlFragment's
// _integrate), then each attribute in spec order whose value is not null,
// except ychange (YXmlElement's _integrate after it).
func writeElement(txn *ygo.TransactionMut, el *ygo.XmlElement, n *pmNode) error {
	err := writeChildren(txn, n, func(i uint64, isEl bool, name string) (any, error) {
		if isEl {
			return el.InsertXmlElement(txn, i, name), nil
		}
		return el.InsertXmlText(txn, i), nil
	})
	if err != nil {
		return err
	}
	for _, a := range n.attrs {
		if a.value == nil || a.name == "ychange" {
			continue
		}
		el.SetAttributeAny(txn, a.name, storedValue(a.value))
	}
	return nil
}

// writeText is createTypeFromTextNodes: one delta insert per text node,
// with its marks as attributes in rank order (marksToAttributes). After
// an insert with attributes yjs writes a format ending each (its
// negation), so the next insert starts after formats even when its
// attributes are equal; only inserts in a row without attributes (texts
// whose marks were all ychange) put nothing between them, and their items
// merge into one string before it is encoded. Those are joined here
// while still WTF-8, so surrogate halves split over two such text nodes
// become their character, as they do in yjs.
func writeText(txn *ygo.TransactionMut, x *ygo.XmlText, nodes []*pmNode) error {
	ops := make([]ygo.DeltaOp, 0, len(nodes))
	var texts []string
	for _, n := range nodes {
		attrs, keys := marksToAttributes(n.marks)
		if k := len(ops) - 1; k >= 0 && len(keys) == 0 && len(ops[k].AttributeKeys) == 0 {
			texts[k] += *n.text
			continue
		}
		ops = append(ops, ygo.DeltaOp{Attributes: attrs, AttributeKeys: keys})
		texts = append(texts, *n.text)
	}
	for i := range ops {
		ops[i].Insert = wtf8ToUTF8(texts[i])
	}
	return x.ApplyDelta(txn, ops)
}

// marksToAttributes is y-prosemirror's marksToAttributes: each mark but a
// ychange under its type's name, or name--hash for a type whose marks can
// overlap, with the mark's attributes (in spec order) as the value. A key
// given twice keeps its first place and its last value.
func marksToAttributes(marks []pmMark) (attrs ygo.Attrs, keys []string) {
	attrs = ygo.Attrs{}
	for _, m := range marks {
		if m.spec.Name == "ychange" {
			continue
		}
		key := m.spec.Name
		if m.spec.Overlapping {
			key += "--" + markHash(m)
		}
		if _, ok := attrs[key]; !ok {
			keys = append(keys, key)
		}
		attrs[key] = json.RawMessage(anyval.AppendStringify(nil, attrsObject(m.attrs)))
	}
	return attrs, keys
}

// attrsObject is a mark's or node's attributes as a JavaScript object.
func attrsObject(attrs []attrValue) *anyval.Object {
	o := &anyval.Object{Keys: make([]string, 0, len(attrs)), Vals: make(map[string]any, len(attrs))}
	for _, a := range attrs {
		o.Keys = append(o.Keys, a.name)
		o.Vals[a.name] = jsNumbers(a.value)
	}
	return o
}

// markHash is y-prosemirror's hashOfJSON(mark.toJSON()): lib0's encodeAny
// of {type, attrs} (attrs only when the type has any), sha256, the digest
// folded into 6 bytes (_convolute), base64.
func markHash(m pmMark) string {
	obj := &anyval.Object{Keys: []string{"type"}, Vals: map[string]any{"type": m.spec.Name}}
	if len(m.attrs) > 0 {
		obj.Keys = append(obj.Keys, "attrs")
		obj.Vals["attrs"] = attrsObject(m.attrs)
	}
	digest := sha256.Sum256(encoding.EncodeAny(nil, sanitized(obj)))
	const n = 6
	for i := n; i < len(digest); i++ {
		digest[i%n] ^= digest[i]
	}
	return base64.StdEncoding.EncodeToString(digest[:n])
}

// jsNumbers gives parsed JSON numbers the Go types lib0 writes them as: a
// whole number within ±(2^31-1) (not -0) an int64, others float64; objects
// keep their key order, strings their WTF-8 (JSON.stringify writes a lone
// surrogate as an escape, as the V1 format value carries it).
func jsNumbers(v any) any {
	switch x := v.(type) {
	case float64:
		if x == math.Trunc(x) && math.Abs(x) <= 0x7FFFFFFF && !(x == 0 && math.Signbit(x)) {
			return int64(x)
		}
		return x
	case []any:
		out := make([]any, len(x))
		for i, el := range x {
			out[i] = jsNumbers(el)
		}
		return out
	case *anyval.Object:
		o := &anyval.Object{Keys: x.Keys, Vals: make(map[string]any, len(x.Vals))}
		for k, el := range x.Vals {
			o.Vals[k] = jsNumbers(el)
		}
		return o
	}
	return v
}

// sanitized is v with each string value as lib0's TextEncoder writes it (a
// lone surrogate U+FFFD), for the bytes encodeAny hashes. Object keys are
// left as they are: EncodeAny writes each key so, and two keys that differ
// only in a lone surrogate stay two entries, as in yjs.
func sanitized(v any) any {
	switch x := v.(type) {
	case string:
		return anyval.SanitizeJSString(x)
	case []any:
		out := make([]any, len(x))
		for i, el := range x {
			out[i] = sanitized(el)
		}
		return out
	case *anyval.Object:
		o := &anyval.Object{Keys: x.Keys, Vals: make(map[string]any, len(x.Vals))}
		for _, k := range x.Keys {
			o.Vals[k] = sanitized(x.Vals[k])
		}
		return o
	}
	return v
}

// storedValue is a parsed attribute value as a Go value the setters take:
// numbers as jsNumbers gives them, strings valid, objects as maps (whose
// keys a Go writer writes in ascending order, README).
func storedValue(v any) any {
	switch x := jsNumbers(v).(type) {
	case string:
		return wtf8ToUTF8(x)
	case *anyval.Object:
		m := make(map[string]any, len(x.Keys))
		for _, k := range x.Keys {
			m[wtf8ToUTF8(k)] = storedValue(x.Vals[k])
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, el := range x {
			out[i] = storedValue(el)
		}
		return out
	default:
		return x
	}
}

// wtf8ToUTF8 is a JavaScript string held as WTF-8 (anyval.ParseJSON keeps a
// lone surrogate escape as its three-byte form) as lib0's TextEncoder
// writes it: a high and a low surrogate next to each other become their
// character (as they do once two text nodes are joined), a lone one
// U+FFFD; other bytes that are not valid UTF-8 become U+FFFD.
func wtf8ToUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b []byte
	for i := 0; i < len(s); {
		if hi, ok := surrogate(s, i); ok {
			if hi < 0xDC00 {
				if lo, ok := surrogate(s, i+3); ok && lo >= 0xDC00 {
					b = utf8.AppendRune(b, 0x10000+(hi-0xD800)<<10+(lo-0xDC00))
					i += 6
					continue
				}
			}
			b = utf8.AppendRune(b, utf8.RuneError)
			i += 3
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		b = utf8.AppendRune(b, r)
		i += n
	}
	return string(b)
}

// surrogate reads the three-byte WTF-8 form of a surrogate at s[i:].
func surrogate(s string, i int) (rune, bool) {
	if i+3 > len(s) || s[i] != 0xED || s[i+1] < 0xA0 || s[i+1] > 0xBF || s[i+2] < 0x80 || s[i+2] > 0xBF {
		return 0, false
	}
	return rune(s[i]&0x0F)<<12 | rune(s[i+1]&0x3F)<<6 | rune(s[i+2]&0x3F), true
}
