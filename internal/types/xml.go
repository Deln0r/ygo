package types

import (
	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/jsview"
	"github.com/Deln0r/ygo/internal/utf16"
)

// XmlFragment is a root container of XmlElement and XmlText
// children. Mirrors Y.XmlFragment — the top-level entry for
// collaborative XML/DOM documents (ProseMirror, Tiptap, BlockNote
// all use this shape). Children are accessed positionally.
//
// Per docs/yrs-port-notes/nested-types.md §1, the underlying
// Branch carries TypeRef = TypeRefXmlFragment; NewXmlFragment sets
// it on wrap so cross-client receivers that wrap the same root by
// name end up with consistent state.
type XmlFragment struct {
	branch *block.Branch
}

// NewXmlFragment wraps the given branch as an XmlFragment. Sets
// Branch.TypeRef = TypeRefXmlFragment.
func NewXmlFragment(branch *block.Branch) *XmlFragment {
	branch.TypeRef = block.TypeRefXmlFragment
	return &XmlFragment{branch: branch}
}

// Branch returns the underlying *block.Branch.
func (f *XmlFragment) Branch() *block.Branch { return f.branch }

// Length returns the number of live children.
func (f *XmlFragment) Length() uint64 { return f.branch.BlockLen }

// InsertXmlElement inserts a new XmlElement child with the given
// nodeName at position idx. Returns the wrapper bound to the new
// child branch.
func (f *XmlFragment) InsertXmlElement(txn *doc.TransactionMut, idx uint64, nodeName string) *XmlElement {
	inner := &block.Branch{
		TypeRef: block.TypeRefXmlElement,
		Name:    utf16.ValidString(nodeName),
		Map:     map[string]*block.Item{},
	}
	insertXmlChild(txn, f.branch, idx, inner)
	return &XmlElement{branch: inner}
}

// InsertXmlText inserts a new XmlText child at position idx. Use
// the returned wrapper to populate the text content.
func (f *XmlFragment) InsertXmlText(txn *doc.TransactionMut, idx uint64) *XmlText {
	inner := &block.Branch{TypeRef: block.TypeRefXmlText}
	insertXmlChild(txn, f.branch, idx, inner)
	return &XmlText{Text: Text{branch: inner}}
}

// Get returns the child at idx as *XmlElement, *XmlText, or nil if
// idx is out of range or the underlying item is of an unsupported
// kind.
func (f *XmlFragment) Get(idx uint64) any {
	return getXmlChildAt(f.branch, idx)
}

// Delete removes length children starting at idx.
func (f *XmlFragment) Delete(txn *doc.TransactionMut, idx, length uint64) {
	asArray(f.branch).Delete(txn, idx, length)
}

// Range iterates over children in document order. fn receives the
// index and the wrapped child; return false to stop early.
func (f *XmlFragment) Range(fn func(idx uint64, child any) bool) {
	rangeXmlChildren(f.branch, fn)
}

// ToString is yjs's YXmlFragment.toString: each child's toString,
// joined (an element as XmlElement.ToString writes it, a text as
// XmlText.ToXMLString). Where yjs throws (a null child, an object value
// with its own toString key) it writes what String() gives a null or a
// plain object and goes on.
func (f *XmlFragment) ToString() string { return jsview.ToString(f.branch) }

// XmlElement is an XML element — a tag name (NodeName), an
// attribute map (Map-like), and a list of children (Array-like) —
// all backed by the same Branch.
//
// Attributes are stored as map-keyed Items, as yjs typeMapSet stores
// them: a string (SetAttribute) or any value SetAttributeAny takes. Children are stored as positional Items. The two
// surfaces (map and positional) coexist on the same Branch because
// they use disjoint fields (branch.Map vs branch.Start).
type XmlElement struct {
	branch *block.Branch
}

// NewXmlElement wraps the given branch as an XmlElement. Sets
// TypeRef = TypeRefXmlElement if not already set; the caller is
// responsible for setting Branch.Name (which is the nodeName) if
// the branch is freshly constructed at the root level. For nested
// elements, use the InsertXmlElement family which sets Name
// automatically.
func NewXmlElement(branch *block.Branch) *XmlElement {
	if branch.TypeRef != block.TypeRefXmlElement {
		branch.TypeRef = block.TypeRefXmlElement
	}
	if branch.Map == nil {
		branch.Map = map[string]*block.Item{}
	}
	return &XmlElement{branch: branch}
}

// Branch returns the underlying *block.Branch.
func (e *XmlElement) Branch() *block.Branch { return e.branch }

// NodeName returns the element's tag name (the JS Yjs nodeName).
func (e *XmlElement) NodeName() string { return e.branch.Name }

// Length returns the number of live children.
func (e *XmlElement) Length() uint64 { return e.branch.BlockLen }

// GetAttribute returns the value of the named attribute when it is a
// string. The second return reports whether a string is set: a typed
// attribute (a number, a boolean, ...) reads as ("", false); read it with
// GetAttributeAny.
func (e *XmlElement) GetAttribute(name string) (string, bool) {
	item, ok := e.branch.Map[utf16.ValidString(name)]
	if !ok || item.IsDeleted() {
		return "", false
	}
	if item.Content.Kind != block.KindAny || len(item.Content.Anys) == 0 {
		return "", false
	}
	// The last value, as yjs typeMapGet reads it (see extractValue).
	s, ok := item.Content.Anys[len(item.Content.Anys)-1].(string)
	if !ok {
		return "", false
	}
	return s, true
}

// SetAttribute sets the named attribute to value, replacing any
// prior value. Reuses the Map.Set machinery — attributes are
// map-keyed entries on the same Branch.
func (e *XmlElement) SetAttribute(txn *doc.TransactionMut, name, value string) {
	asMap(e.branch).Set(txn, name, value)
}

// RemoveAttribute tombstones the named attribute. Calling on an
// unset attribute is a no-op.
func (e *XmlElement) RemoveAttribute(txn *doc.TransactionMut, name string) {
	asMap(e.branch).Delete(txn, name)
}

// Attributes returns a snapshot of the live attributes that hold a
// string. Returned map is a copy; mutate freely. AttributesAny returns
// every attribute.
func (e *XmlElement) Attributes() map[string]string {
	out := make(map[string]string, len(e.branch.Map))
	for k, v := range e.branch.Map {
		if v.IsDeleted() {
			continue
		}
		if v.Content.Kind != block.KindAny || len(v.Content.Anys) == 0 {
			continue
		}
		s, ok := v.Content.Anys[len(v.Content.Anys)-1].(string)
		if !ok {
			continue
		}
		out[k] = s
	}
	return out
}

// GetAttributeAny returns the named attribute's value whatever its type,
// as yjs getAttribute reads it: a string, float64, int64, bool, nil (a
// stored null), Undefined, BigInt, []any, map[string]any, []byte (binary
// content), or the wrapper of a nested shared type (*XmlElement,
// *XmlText, *XmlFragment, *Map, *Array, *Text). A subdocument reads as a
// SubdocRef. The second return reports whether the attribute is set, so a
// stored null reads as (nil, true).
func (e *XmlElement) GetAttributeAny(name string) (any, bool) {
	item, ok := e.branch.Map[utf16.ValidString(name)]
	if !ok || item.IsDeleted() {
		return nil, false
	}
	return attributeValue(item), true
}

// SetAttributeAny sets the named attribute to value, as yjs setAttribute
// does: value is one of the values Map.Set takes, a []byte stored as
// binary content. Any other value (a nested shared type or a subdocument
// included, which yjs accepts) panics with an error wrapping
// ErrUnsupportedValue before the document changes.
func (e *XmlElement) SetAttributeAny(txn *doc.TransactionMut, name string, value any) {
	mustWritable("XmlElement.SetAttributeAny", value)
	asMap(e.branch).set(txn, name, valueContent(value))
}

// HasAttribute reports whether the named attribute is set, whatever its
// type (yjs hasAttribute).
func (e *XmlElement) HasAttribute(name string) bool {
	item, ok := e.branch.Map[utf16.ValidString(name)]
	return ok && !item.IsDeleted()
}

// AttributesAny returns every live attribute with its value as
// GetAttributeAny reads it (yjs getAttributes). Returned map is a copy.
func (e *XmlElement) AttributesAny() map[string]any {
	out := make(map[string]any, len(e.branch.Map))
	for k, item := range e.branch.Map {
		if item.IsDeleted() {
			continue
		}
		out[k] = attributeValue(item)
	}
	return out
}

// SubdocRef is the value GetAttributeAny and AttributesAny give for an
// attribute that holds a subdocument: its GUID and the reference's handle
// (Doc; nil for a reference that has not integrated).
type SubdocRef struct {
	GUID string
	Doc  *doc.Doc
}

// attributeValue is the value an attribute item holds (yjs typeMapGet).
func attributeValue(item *block.Item) any {
	if item.Content.Kind == block.KindDoc {
		sub, _ := item.Content.DocHandle.(*doc.Doc)
		return SubdocRef{GUID: item.Content.DocGuid, Doc: sub}
	}
	return extractValue(item.Content)
}

// InsertXmlElement inserts a new XmlElement child with nodeName at
// position idx. Returns the wrapper.
func (e *XmlElement) InsertXmlElement(txn *doc.TransactionMut, idx uint64, nodeName string) *XmlElement {
	inner := &block.Branch{
		TypeRef: block.TypeRefXmlElement,
		Name:    utf16.ValidString(nodeName),
		Map:     map[string]*block.Item{},
	}
	insertXmlChild(txn, e.branch, idx, inner)
	return &XmlElement{branch: inner}
}

// InsertXmlText inserts a new XmlText child at position idx.
func (e *XmlElement) InsertXmlText(txn *doc.TransactionMut, idx uint64) *XmlText {
	inner := &block.Branch{TypeRef: block.TypeRefXmlText}
	insertXmlChild(txn, e.branch, idx, inner)
	return &XmlText{Text: Text{branch: inner}}
}

// Get returns the child at idx, wrapped as *XmlElement or *XmlText.
func (e *XmlElement) Get(idx uint64) any {
	return getXmlChildAt(e.branch, idx)
}

// Delete removes length children starting at idx.
func (e *XmlElement) Delete(txn *doc.TransactionMut, idx, length uint64) {
	asArray(e.branch).Delete(txn, idx, length)
}

// Range iterates over children. fn returns false to stop early.
func (e *XmlElement) Range(fn func(idx uint64, child any) bool) {
	rangeXmlChildren(e.branch, fn)
}

// ToString is yjs's YXmlElement.toString: the tag lower-cased, the
// attributes in UTF-16 order of their names, each written name="value"
// with the value as JavaScript's String() gives it (2, true, null,
// undefined, 1,2 for an array, [object Object] for an object) and not
// escaped, then the children as XmlFragment.ToString writes them, and a
// closing tag even when empty. An attribute named __proto__ holding an
// object adds that object's keys, as the prototype it becomes in yjs.
func (e *XmlElement) ToString() string { return jsview.ToString(e.branch) }

// XmlText is rich-text content within an XML tree. Embeds the
// regular Text wrapper, so every Insert / InsertWithAttributes /
// Format / InsertEmbed / Range / ToDelta method is available
// directly. The Branch's TypeRef is set to TypeRefXmlText so wire
// round-trips identify the child as text rather than a generic
// Y.Text.
type XmlText struct {
	Text
}

// NewXmlText wraps the given branch as an XmlText, setting
// TypeRef = TypeRefXmlText.
func NewXmlText(branch *block.Branch) *XmlText {
	branch.TypeRef = block.TypeRefXmlText
	return &XmlText{Text: Text{branch: branch}}
}

// ToString returns the plain text, as Text.String does. ToXMLString
// gives yjs's YXmlText.toString, with the formats as tags.
func (x *XmlText) ToString() string { return x.String() }

// ToXMLString is yjs's YXmlText.toString: each run of the delta wrapped
// in a tag per format (<bold>, <link href="...">), tags and their
// attributes in UTF-16 order. XmlElement and XmlFragment ToString write
// their text children this way.
func (x *XmlText) ToXMLString() string { return jsview.ToString(x.branch) }

// asArray and asMap are tiny adapters that let XML wrappers reuse
// the Array and Map machinery on their own Branch. The XML
// surfaces are subsets of those types; rather than duplicate
// findInsertPosition, SplitBlock, LWW chaining etc., the XML calls
// route through the shared implementations.
func asArray(b *block.Branch) *Array { return &Array{branch: b} }
func asMap(b *block.Branch) *Map     { return &Map{branch: b} }

// insertXmlChild builds a KindType Item whose Content.Branch is
// the supplied inner branch, integrates at position idx of parent.
func insertXmlChild(txn *doc.TransactionMut, parent *block.Branch, idx uint64, inner *block.Branch) {
	asArray(parent).insertNested(txn, idx, inner)
}

// getXmlChildAt returns the child at idx, converting Array's
// returned wrappers into the correct XML wrapper based on the
// inner Branch's TypeRef. extractValueAt already dispatches Map /
// Array / Text wrappers; for XML we re-wrap below.
func getXmlChildAt(branch *block.Branch, idx uint64) any {
	// Walk branch.Start to find the live countable item at idx,
	// then wrap based on its Content.Branch.TypeRef directly.
	// We bypass extractValueAt because the existing dispatch
	// returns *Map / *Array / *Text and we need the XML wrappers.
	var counted uint64
	for cur := branch.Start; cur != nil; cur = cur.Right {
		if cur.IsDeleted() || !cur.IsCountable() {
			continue
		}
		if counted+cur.Len > idx {
			return wrapXmlContent(cur.Content)
		}
		counted += cur.Len
	}
	return nil
}

// rangeXmlChildren walks branch.Start, emitting one (idx, wrapped)
// pair per live countable item. Stops when fn returns false.
func rangeXmlChildren(branch *block.Branch, fn func(idx uint64, child any) bool) {
	var idx uint64
	for cur := branch.Start; cur != nil; cur = cur.Right {
		if cur.IsDeleted() || !cur.IsCountable() {
			continue
		}
		// For multi-element items (rare in XML — InsertXmlElement
		// emits Len=1), expand into per-element iterations.
		for off := uint64(0); off < cur.Len; off++ {
			if !fn(idx, wrapXmlContent(cur.Content)) {
				return
			}
			idx++
		}
	}
}

// wrapXmlContent converts a Content into the appropriate XML
// wrapper based on Branch.TypeRef. Falls back to extractValueAt's
// dispatch for non-XML content kinds (e.g. a plain string embedded
// directly).
func wrapXmlContent(c block.Content) any {
	if c.Kind != block.KindType || c.Branch == nil {
		return extractValueAt(c, 0)
	}
	switch c.Branch.TypeRef {
	case block.TypeRefXmlElement:
		return &XmlElement{branch: c.Branch}
	case block.TypeRefXmlFragment:
		return &XmlFragment{branch: c.Branch}
	case block.TypeRefXmlText:
		return &XmlText{Text: Text{branch: c.Branch}}
	}
	return extractValueAt(c, 0)
}
