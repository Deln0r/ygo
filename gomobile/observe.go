package gomobile

import (
	"encoding/json"

	"github.com/Deln0r/ygo"
)

// TextChangeListener receives text change deltas. Implement it in
// Swift / Kotlin and pass to Text.ObserveChanges. deltaJSON is a
// Quill-style delta array, the same shape Quill / ProseMirror / a JS
// Yjs binding consumes, so a native editor can apply it directly:
//
//	[{"retain":3},{"insert":"hi","attributes":{"bold":true}},{"delete":2}]
//
// An embed is {"insert": value}; a null or undefined embed and a shared
// type a peer embedded are {"insert":null}, which keeps the item's place
// (Length counts it) but cannot be applied back with ApplyDelta.
//
// Called from a background goroutine while the document lock is held;
// dispatch to the main thread before touching UI and do not call back
// into the document synchronously.
type TextChangeListener interface {
	OnTextChange(deltaJSON []byte)
}

// MapChangeListener receives map change summaries. keysJSON maps each
// changed key to {"action":"add|update|delete","oldValue":...}:
//
//	{"title":{"action":"update","oldValue":"draft"}}
//
// oldValue is there for update and delete: null for a stored null and for
// a shared type or subdocument, left out for an undefined value, as
// JSON.stringify leaves it out.
type MapChangeListener interface {
	OnMapChange(keysJSON []byte)
}

// ArrayChangeListener receives array change deltas. deltaJSON is a
// Quill-style delta whose inserts are arrays of values, the shape a
// collaborative list view applies directly:
//
//	[{"retain":2},{"insert":[42,true]},{"delete":1}]
//
// A shared type, an XML node or a subdocument in an insert is null, as
// GetJSON reads it.
type ArrayChangeListener interface {
	OnArrayChange(deltaJSON []byte)
}

// DeepChangeListener receives the changes of a Text, Map or Array and of
// every shared type nested in it, one array per transaction, in the
// core's order (yjs observeDeep):
//
//	[{"path":[],"kind":"map","keys":{"title":{"action":"add","value":"a"}}},
//	 {"path":["list",2],"kind":"array","delta":[{"retain":1},{"insert":["x"]}]},
//	 {"path":["body"],"kind":"text","delta":[{"insert":"hi"}],"keys":{}}]
//
// path leads from the observed type to the changed one: a map key, an
// array index, or a text's UTF-16 index of a type embedded in it. kind is
// text (delta as TextChangeListener gives it, and keys for the text's
// attributes), map (keys, with value, the value after the transaction, for
// add and update), array (delta; an XML element or XmlText inserted into an
// array comes as a snapshot of its subtree, as XmlDeepChangeListener gives
// it, and an XML fragment as null) or xml (the fields of
// XmlChangeListener's event). A shared type or subdocument in a value is
// null: read a nested type through GetMap / GetArray / GetText after the
// callback has returned.
//
// Called while the document lock is held, as the other listeners: copy or
// decode the bytes and return; a read of the document from inside the
// call deadlocks.
type DeepChangeListener interface {
	OnDeepChange(eventsJSON []byte)
}

// ObserveChanges registers a listener that fires after every
// transaction changing this text, delivering the change as a Quill
// delta. This is the fine-grained signal a native editor needs to
// update only what changed, instead of re-rendering the whole
// document. Replaces the listener this handle registered before; nil
// detaches.
func (t *Text) ObserveChanges(l TextChangeListener) {
	var register func() func()
	if l != nil {
		register = func() func() {
			// Read as a yjs binding reads event.delta (ReadDelta), so the
			// document ends where a yjs editor's would.
			return t.inner.Observe(func(e *ygo.TextEvent) {
				l.OnTextChange(marshalTextDelta(e.ReadDelta()))
			})
		}
	}
	t.obs.setShallow(register)
}

// ObserveDeepChanges registers a listener for this text and the shared
// types a peer embedded in it (yjs ytext.observeDeep), replacing the one
// this handle registered before; nil detaches. It is apart from
// ObserveChanges: a handle can hold one of each.
func (t *Text) ObserveDeepChanges(l DeepChangeListener) {
	var deliver func([]byte)
	if l != nil {
		deliver = l.OnDeepChange
	}
	t.obs.setDeep(deliver, t.inner.ObserveDeep)
}

// ObserveChanges registers a listener that fires after every
// transaction changing this map, delivering the changed keys.
// Replaces the listener this handle registered before; nil detaches.
func (m *Map) ObserveChanges(l MapChangeListener) {
	var register func() func()
	if l != nil {
		register = func() func() {
			return m.inner.Observe(func(e *ygo.MapEvent) {
				l.OnMapChange(marshalMapKeys(e.Keys))
			})
		}
	}
	m.obs.setShallow(register)
}

// ObserveDeepChanges registers a listener for this map and every shared
// type nested in it (yjs ymap.observeDeep); see Text.ObserveDeepChanges.
func (m *Map) ObserveDeepChanges(l DeepChangeListener) {
	var deliver func([]byte)
	if l != nil {
		deliver = l.OnDeepChange
	}
	m.obs.setDeep(deliver, m.inner.ObserveDeep)
}

// ObserveChanges registers a listener that fires after every
// transaction changing this array, delivering the change as a delta.
// Replaces the listener this handle registered before; nil detaches.
func (a *Array) ObserveChanges(l ArrayChangeListener) {
	var register func() func()
	if l != nil {
		register = func() func() {
			return a.inner.Observe(func(e *ygo.ArrayEvent) {
				l.OnArrayChange(marshalArrayDelta(e.Delta))
			})
		}
	}
	a.obs.setShallow(register)
}

// ObserveDeepChanges registers a listener for this array and every shared
// type nested in it (yjs yarray.observeDeep); see Text.ObserveDeepChanges.
func (a *Array) ObserveDeepChanges(l DeepChangeListener) {
	var deliver func([]byte)
	if l != nil {
		deliver = l.OnDeepChange
	}
	a.obs.setDeep(deliver, a.inner.ObserveDeep)
}

// marshalArrayDelta renders an array delta as Quill-style JSON, with
// each insert op carrying a run of values, each as GetJSON renders it.
// (The deep listener's array event gives an inserted XML node as a
// snapshot instead: childDeltaValue.)
func marshalArrayDelta(delta []ygo.ArrayDeltaOp) []byte {
	ops := make([]any, 0, len(delta))
	for _, op := range delta {
		m := map[string]any{}
		switch {
		case len(op.Insert) > 0:
			ins := make([]any, len(op.Insert))
			for i, v := range op.Insert {
				ins[i] = jsonValue(v)
			}
			m["insert"] = ins
		case op.Delete > 0:
			m["delete"] = op.Delete
		case op.Retain > 0:
			m["retain"] = op.Retain
		}
		ops = append(ops, m)
	}
	b, _ := json.Marshal(ops)
	return b
}

// marshalTextDelta renders a text delta in the standard Quill JSON
// shape, as the deep listener's text events render it.
func marshalTextDelta(delta []ygo.DeltaOp) []byte {
	b, _ := json.Marshal(textDeltaValue(delta))
	return b
}

// marshalMapKeys renders a map event's changed keys as JSON.
func marshalMapKeys(keys map[string]ygo.KeyChange) []byte {
	out := make(map[string]any, len(keys))
	for k, c := range keys {
		entry := map[string]any{"action": c.Action}
		if v, ok := oldValue(c); ok {
			entry["oldValue"] = v
		}
		out[k] = entry
	}
	b, _ := json.Marshal(out)
	return b
}

// oldValue is a key change's old value as an event renders it, and whether
// the event has one: an update or a delete of a value that was not
// undefined (JSON.stringify leaves an undefined value's key out; a stored
// null is null).
func oldValue(c ygo.KeyChange) (any, bool) {
	if c.Action == "add" {
		return nil, false
	}
	if _, undefined := c.OldValue.(ygo.Undefined); undefined {
		return nil, false
	}
	return jsonValue(c.OldValue), true
}
