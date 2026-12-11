package types

import (
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/utf16"
)

// Attributes of a text as a whole, as yjs YText's getAttribute,
// setAttribute, removeAttribute and getAttributes: keyed entries on the
// text's own map, apart from its characters and their formatting. XmlText
// uses them for the node's attributes; a change to them reaches observers
// as TextEvent.Keys.

// GetAttribute returns the named attribute's value, read as
// XmlElement.GetAttributeAny reads one, and whether it is set (a stored
// null reads as (nil, true)). yjs getAttribute.
func (t *Text) GetAttribute(name string) (any, bool) {
	item, ok := t.branch.Map[utf16.ValidString(name)]
	if !ok || item.IsDeleted() {
		return nil, false
	}
	return attributeValue(item), true
}

// Attributes returns every set attribute with its value (yjs
// getAttributes). The map is a copy.
func (t *Text) Attributes() map[string]any {
	out := make(map[string]any, len(t.branch.Map))
	for k, item := range t.branch.Map {
		if item.IsDeleted() {
			continue
		}
		out[k] = attributeValue(item)
	}
	return out
}

// SetAttribute sets the named attribute to value, as yjs setAttribute:
// value is one of the values Map.Set takes, a []byte stored as binary
// content; any other value panics with an error wrapping
// ErrUnsupportedValue before the document changes.
func (t *Text) SetAttribute(txn *doc.TransactionMut, name string, value any) {
	mustWritable("Text.SetAttribute", value)
	asMap(t.branch).set(txn, name, valueContent(value))
}

// RemoveAttribute deletes the named attribute (yjs removeAttribute); a
// no-op when it is not set.
func (t *Text) RemoveAttribute(txn *doc.TransactionMut, name string) {
	asMap(t.branch).Delete(txn, name)
}
