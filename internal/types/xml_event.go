package types

import (
	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/doc"
)

// XmlEvent is delivered to XmlFragment and XmlElement observers after a
// transaction that changed the node: its children, its attributes, or
// both, in one event. Mirrors yjs YXmlEvent. An XmlText gets a TextEvent
// (yjs YXmlText is a YText).
type XmlEvent struct {
	// Target is the node that changed: an *XmlFragment or an *XmlElement.
	Target any
	// Path locates Target relative to the type whose ObserveDeep callback
	// is firing; empty for a shallow Observe and for a deep observer on
	// Target itself.
	Path []any
	// Delta is the change of the child list, as ArrayEvent.Delta, with
	// children as *XmlElement and *XmlText values. Empty when only
	// attributes changed.
	Delta []ArrayDeltaOp
	// Keys maps each attribute whose value changed to how it changed, as
	// MapEvent.Keys (yjs event.keys): an attribute set and removed in the
	// same transaction is not in it.
	Keys map[string]KeyChange
	// ChildListChanged reports whether the transaction touched the child
	// list (yjs childListChanged).
	ChildListChanged bool
	// AttributesChanged holds every attribute the transaction touched, an
	// attribute set and removed in it included (yjs attributesChanged).
	AttributesChanged map[string]struct{}
}

// Observe registers fn to run after every transaction that changes this
// fragment's children. Returns an unsubscribe function. Mirrors yjs
// yxmlFragment.observe; the callback runs under the rules of Map.Observe.
func (f *XmlFragment) Observe(fn func(*XmlEvent)) func() {
	return observeXml(f.branch, fn)
}

// ObserveDeep registers fn to run after any transaction that changes this
// fragment or any node nested under it, with the list of events (each
// carrying its Path relative to this fragment): *XmlEvent for elements
// and fragments, *TextEvent for XmlText. Returns an unsubscribe function.
// Mirrors yjs yxmlFragment.observeDeep, which y-prosemirror uses.
func (f *XmlFragment) ObserveDeep(fn func([]any)) func() {
	return observeDeep(f.branch, fn)
}

// Observe registers fn to run after every transaction that changes this
// element's children or attributes. Returns an unsubscribe function.
// Mirrors yjs yxmlElement.observe; the callback runs under the rules of
// Map.Observe.
func (e *XmlElement) Observe(fn func(*XmlEvent)) func() {
	return observeXml(e.branch, fn)
}

// ObserveDeep is XmlFragment.ObserveDeep for an element.
func (e *XmlElement) ObserveDeep(fn func([]any)) func() {
	return observeDeep(e.branch, fn)
}

// ObserveDeep registers fn to run after any transaction that changes this
// text or a shared type embedded in it (a peer can embed one, yjs
// ytext.insertEmbed(i, new Y.Map())), with the list of events, each
// carrying its Path relative to this text (an embed's path segment is its
// UTF-16 index). Returns an unsubscribe function. Mirrors yjs
// ytext.observeDeep; XmlText has it too.
func (t *Text) ObserveDeep(fn func([]any)) func() {
	return observeDeep(t.branch, fn)
}

func observeXml(br *block.Branch, fn func(*XmlEvent)) func() {
	return br.AddObserver(func(ev any) {
		if e, ok := ev.(*XmlEvent); ok {
			fn(e)
		}
	})
}

// isXmlNodeBranch reports whether br is an XmlFragment or an XmlElement,
// whose changes yjs reports as a YXmlEvent.
func isXmlNodeBranch(br *block.Branch) bool {
	return br.TypeRef == block.TypeRefXmlFragment || br.TypeRef == block.TypeRefXmlElement
}

// newXmlEvent builds the XmlEvent for br in t: the child delta when the
// child list changed, the attribute changes when keys changed.
func newXmlEvent(t *doc.TransactionMut, br *block.Branch, keys map[string]struct{}, positional bool) *XmlEvent {
	e := &XmlEvent{ChildListChanged: positional, AttributesChanged: map[string]struct{}{}, Keys: map[string]KeyChange{}}
	if br.TypeRef == block.TypeRefXmlElement {
		e.Target = &XmlElement{branch: br}
	} else {
		e.Target = &XmlFragment{branch: br}
	}
	for k := range keys {
		e.AttributesChanged[k] = struct{}{}
	}
	if len(keys) > 0 {
		e.Keys = buildMapEvent(t, br, keys).Keys
	}
	if positional {
		e.Delta = buildPositionalDelta(t, br)
	}
	return e
}
