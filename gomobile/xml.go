package gomobile

import (
	"encoding/json"

	"github.com/Deln0r/ygo"
)

// XmlFragment is the bindable root of an XML document tree — the shape
// a ProseMirror / Tiptap model maps onto. It holds an ordered list of
// XmlElement and XmlText children.
type XmlFragment struct {
	d     *Doc
	inner *ygo.XmlFragment
	obs   xmlObservers
}

// XmlElement is a named node with string attributes and ordered
// children (elements or text).
type XmlElement struct {
	d     *Doc
	inner *ygo.XmlElement
	obs   xmlObservers
}

// XmlText is a rich-text leaf in an XML tree. Use Text() for the full
// formatting surface (ApplyDelta / Format / InsertAt).
type XmlText struct {
	d     *Doc
	inner *ygo.XmlText
}

// XmlFragment returns the shared XML fragment registered under name,
// creating the root type on first access.
func (d *Doc) XmlFragment(name string) *XmlFragment {
	return &XmlFragment{d: d, inner: rootXmlFragment(d, name)}
}

// Length returns the number of children.
func (f *XmlFragment) Length() int {
	rtxn := f.d.inner.ReadTxn()
	defer rtxn.Close()
	return int(f.inner.Length())
}

// InsertElement inserts a new <nodeName> element at index and returns it.
func (f *XmlFragment) InsertElement(index int, nodeName string) *XmlElement {
	txn := f.d.writeTxn()
	defer txn.Commit()
	return &XmlElement{d: f.d, inner: f.inner.InsertXmlElement(txn, uint64(index), nodeName)}
}

// InsertText inserts a new text node at index and returns it.
func (f *XmlFragment) InsertText(index int) *XmlText {
	txn := f.d.writeTxn()
	defer txn.Commit()
	return &XmlText{d: f.d, inner: f.inner.InsertXmlText(txn, uint64(index))}
}

// GetElement returns the child element at index, or nil if it is not
// an element.
func (f *XmlFragment) GetElement(index int) *XmlElement {
	if index < 0 {
		return nil
	}
	rtxn := f.d.inner.ReadTxn()
	defer rtxn.Close()
	if e, ok := f.inner.Get(uint64(index)).(*ygo.XmlElement); ok {
		return &XmlElement{d: f.d, inner: e}
	}
	return nil
}

// GetText returns the child text node at index, or nil if not text.
func (f *XmlFragment) GetText(index int) *XmlText {
	if index < 0 {
		return nil
	}
	rtxn := f.d.inner.ReadTxn()
	defer rtxn.Close()
	if x, ok := f.inner.Get(uint64(index)).(*ygo.XmlText); ok {
		return &XmlText{d: f.d, inner: x}
	}
	return nil
}

// DeleteAt removes length children starting at index.
func (f *XmlFragment) DeleteAt(index, length int) {
	if index < 0 || length < 0 {
		return
	}
	txn := f.d.writeTxn()
	defer txn.Commit()
	f.inner.Delete(txn, uint64(index), uint64(length))
}

// String renders the fragment and its subtree as HTML-like markup
// (Swift string(), Kotlin and Java toString()). It was ToString before
// v1.32.0: gobind turned that into a second toString() in Java, and the
// Android binding did not compile.
func (f *XmlFragment) String() string {
	rtxn := f.d.inner.ReadTxn()
	defer rtxn.Close()
	return f.inner.ToString()
}

// NodeName returns the element's tag name.
func (e *XmlElement) NodeName() string { return e.inner.NodeName() }

// SetAttribute sets a string attribute.
func (e *XmlElement) SetAttribute(name, value string) {
	txn := e.d.writeTxn()
	defer txn.Commit()
	e.inner.SetAttribute(txn, name, value)
}

// GetAttribute returns the attribute value, or "" when absent (use
// HasAttribute to distinguish an empty value from an absent one).
func (e *XmlElement) GetAttribute(name string) string {
	rtxn := e.d.inner.ReadTxn()
	defer rtxn.Close()
	v, _ := e.inner.GetAttribute(name)
	return v
}

// HasAttribute reports whether name is set, whatever its type (before
// 1.64.1 only a string attribute counted).
func (e *XmlElement) HasAttribute(name string) bool {
	rtxn := e.d.inner.ReadTxn()
	defer rtxn.Close()
	return e.inner.HasAttribute(name)
}

// SetAttributeJSON sets a typed attribute from one JSON value (a number,
// a boolean, null, a string, an array or an object), as yjs setAttribute
// stores it: BlockNote keeps level, checked, start and colwidth this way.
// The JSON is read as Map.SetJSON reads it.
func (e *XmlElement) SetAttributeJSON(name string, valueJSON []byte) error {
	v, err := jsonToValue(valueJSON)
	if err != nil {
		return err
	}
	txn := e.d.writeTxn()
	defer txn.Commit()
	return setValue(func() { e.inner.SetAttributeAny(txn, name, v) })
}

// GetAttributeJSON returns the attribute's value as JSON, whatever its
// type, rendered as Map.GetJSON renders a value; nil when it is not set.
func (e *XmlElement) GetAttributeJSON(name string) []byte {
	rtxn := e.d.inner.ReadTxn()
	defer rtxn.Close()
	v, ok := e.inner.GetAttributeAny(name)
	if !ok {
		return nil
	}
	return valueToJSON(v)
}

// AttributesAnyJSON returns every attribute as a JSON object, as
// JSON.stringify writes yjs's getAttributes(): an undefined value leaves
// its key out, the rest as Map.GetJSON renders a value. A nested type or
// subdocument is null, as everywhere in this package (JSON.stringify would
// write its toJSON: an XML type's markup, a map's entries); read it with
// the typed accessors. AttributesJSON holds only the string attributes.
func (e *XmlElement) AttributesAnyJSON() []byte {
	rtxn := e.d.inner.ReadTxn()
	defer rtxn.Close()
	attrs := e.inner.AttributesAny()
	for k, v := range attrs {
		if nestedValue(v) {
			attrs[k] = nil
		}
	}
	return valueToJSON(attrs)
}

// RemoveAttribute deletes the attribute.
func (e *XmlElement) RemoveAttribute(name string) {
	txn := e.d.writeTxn()
	defer txn.Commit()
	e.inner.RemoveAttribute(txn, name)
}

// AttributesJSON returns the string attributes as a JSON object of
// strings; AttributesAnyJSON returns every attribute.
func (e *XmlElement) AttributesJSON() []byte {
	rtxn := e.d.inner.ReadTxn()
	defer rtxn.Close()
	b, err := json.Marshal(e.inner.Attributes())
	if err != nil {
		return []byte("{}")
	}
	return b
}

// Length returns the number of children.
func (e *XmlElement) Length() int {
	rtxn := e.d.inner.ReadTxn()
	defer rtxn.Close()
	return int(e.inner.Length())
}

// InsertElement inserts a child <nodeName> element at index.
func (e *XmlElement) InsertElement(index int, nodeName string) *XmlElement {
	txn := e.d.writeTxn()
	defer txn.Commit()
	return &XmlElement{d: e.d, inner: e.inner.InsertXmlElement(txn, uint64(index), nodeName)}
}

// InsertText inserts a child text node at index.
func (e *XmlElement) InsertText(index int) *XmlText {
	txn := e.d.writeTxn()
	defer txn.Commit()
	return &XmlText{d: e.d, inner: e.inner.InsertXmlText(txn, uint64(index))}
}

// GetElement returns the child element at index, or nil if not an element.
func (e *XmlElement) GetElement(index int) *XmlElement {
	if index < 0 {
		return nil
	}
	rtxn := e.d.inner.ReadTxn()
	defer rtxn.Close()
	if c, ok := e.inner.Get(uint64(index)).(*ygo.XmlElement); ok {
		return &XmlElement{d: e.d, inner: c}
	}
	return nil
}

// GetText returns the child text node at index, or nil if not text.
func (e *XmlElement) GetText(index int) *XmlText {
	if index < 0 {
		return nil
	}
	rtxn := e.d.inner.ReadTxn()
	defer rtxn.Close()
	if x, ok := e.inner.Get(uint64(index)).(*ygo.XmlText); ok {
		return &XmlText{d: e.d, inner: x}
	}
	return nil
}

// DeleteAt removes length children starting at index.
func (e *XmlElement) DeleteAt(index, length int) {
	if index < 0 || length < 0 {
		return
	}
	txn := e.d.writeTxn()
	defer txn.Commit()
	e.inner.Delete(txn, uint64(index), uint64(length))
}

// String renders the element and its subtree as HTML-like markup
// (Swift string(), Kotlin and Java toString()). It was ToString before
// v1.32.0, for the reason given on XmlFragment.String.
func (e *XmlElement) String() string {
	rtxn := e.d.inner.ReadTxn()
	defer rtxn.Close()
	return e.inner.ToString()
}

// String returns the text content.
func (x *XmlText) String() string {
	rtxn := x.d.inner.ReadTxn()
	defer rtxn.Close()
	return x.inner.ToString()
}

// Text returns the text node as a Text handle, exposing the full
// rich-text surface (ApplyDelta / Format / InsertAt / ObserveChanges).
func (x *XmlText) Text() *Text {
	return &Text{d: x.d, inner: &x.inner.Text}
}

// SetAttributeJSON sets one of the text node's attributes (yjs
// setAttribute on a YXmlText) to a JSON value, as XmlElement's.
func (x *XmlText) SetAttributeJSON(name string, valueJSON []byte) error {
	v, err := jsonToValue(valueJSON)
	if err != nil {
		return err
	}
	txn := x.d.writeTxn()
	defer txn.Commit()
	return setValue(func() { x.inner.SetAttribute(txn, name, v) })
}

// GetAttributeJSON returns the attribute's value as JSON, nil when it is
// not set.
func (x *XmlText) GetAttributeJSON(name string) []byte {
	rtxn := x.d.inner.ReadTxn()
	defer rtxn.Close()
	v, ok := x.inner.GetAttribute(name)
	if !ok {
		return nil
	}
	return valueToJSON(v)
}

// AttributesJSON returns every attribute as a JSON object, as
// XmlElement.AttributesAnyJSON.
func (x *XmlText) AttributesJSON() []byte {
	rtxn := x.d.inner.ReadTxn()
	defer rtxn.Close()
	attrs := x.inner.Attributes()
	for k, v := range attrs {
		if nestedValue(v) {
			attrs[k] = nil
		}
	}
	return valueToJSON(attrs)
}

// RemoveAttribute deletes the attribute.
func (x *XmlText) RemoveAttribute(name string) {
	txn := x.d.writeTxn()
	defer txn.Commit()
	x.inner.RemoveAttribute(txn, name)
}
