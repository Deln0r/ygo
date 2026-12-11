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
type MapChangeListener interface {
	OnMapChange(keysJSON []byte)
}

// ArrayChangeListener receives array change deltas. deltaJSON is a
// Quill-style delta whose inserts are arrays of values, the shape a
// collaborative list view applies directly:
//
//	[{"retain":2},{"insert":[42,true]},{"delete":1}]
type ArrayChangeListener interface {
	OnArrayChange(deltaJSON []byte)
}

// ObserveChanges registers a listener that fires after every
// transaction changing this text, delivering the change as a Quill
// delta. This is the fine-grained signal a native editor needs to
// update only what changed, instead of re-rendering the whole
// document. Replaces any previously registered listener on this text.
func (t *Text) ObserveChanges(l TextChangeListener) {
	// One replace at a time: two concurrent calls could otherwise both
	// register and keep only one removal, leaving a listener nobody can
	// remove.
	t.observeMu.Lock()
	defer t.observeMu.Unlock()
	if t.unobserve != nil {
		t.unobserve()
		t.unobserve = nil
	}
	if l == nil {
		return
	}
	// Read as a yjs binding reads event.delta (ReadDelta), so the
	// document ends where a yjs editor's would.
	t.unobserve = t.inner.Observe(func(e *ygo.TextEvent) {
		l.OnTextChange(marshalTextDelta(e.ReadDelta()))
	})
}

// ObserveChanges registers a listener that fires after every
// transaction changing this map, delivering the changed keys.
// Replaces any previously registered listener on this map.
func (m *Map) ObserveChanges(l MapChangeListener) {
	// One replace at a time: two concurrent calls could otherwise both
	// register and keep only one removal, leaving a listener nobody can
	// remove.
	m.observeMu.Lock()
	defer m.observeMu.Unlock()
	if m.unobserve != nil {
		m.unobserve()
		m.unobserve = nil
	}
	if l == nil {
		return
	}
	m.unobserve = m.inner.Observe(func(e *ygo.MapEvent) {
		l.OnMapChange(marshalMapKeys(e.Keys))
	})
}

// ObserveChanges registers a listener that fires after every
// transaction changing this array, delivering the change as a delta.
// Replaces any previously registered listener on this array.
func (a *Array) ObserveChanges(l ArrayChangeListener) {
	// One replace at a time: two concurrent calls could otherwise both
	// register and keep only one removal, leaving a listener nobody can
	// remove.
	a.observeMu.Lock()
	defer a.observeMu.Unlock()
	if a.unobserve != nil {
		a.unobserve()
		a.unobserve = nil
	}
	if l == nil {
		return
	}
	a.unobserve = a.inner.Observe(func(e *ygo.ArrayEvent) {
		l.OnArrayChange(marshalArrayDelta(e.Delta))
	})
}

// marshalArrayDelta renders an array delta as Quill-style JSON, with
// each insert op carrying a run of values.
func marshalArrayDelta(delta []ygo.ArrayDeltaOp) []byte {
	ops := make([]any, 0, len(delta))
	for _, op := range delta {
		m := map[string]any{}
		switch {
		case len(op.Insert) > 0:
			m["insert"] = xmlAsNull(op.Insert)
		case op.Delete > 0:
			m["delete"] = op.Delete
		case op.Retain > 0:
			m["retain"] = op.Retain
		}
		ops = append(ops, m)
	}
	b, _ := json.Marshal(finite(ygo.JSONValue(ops)))
	return b
}

// marshalTextDelta renders a text delta in the standard Quill JSON
// shape.
func marshalTextDelta(delta []ygo.DeltaOp) []byte {
	ops := make([]any, 0, len(delta))
	for _, op := range delta {
		m := map[string]any{}
		switch {
		case op.Insert != "":
			m["insert"] = op.Insert
		case op.Retain > 0:
			m["retain"] = op.Retain
		case op.Delete > 0:
			m["delete"] = op.Delete
		default:
			// An embed: a null one too (the core's op then has nothing
			// set), which yjs gives as {"insert":null}; it wrote {}.
			m["insert"] = op.Embed
		}
		if len(op.Attributes) > 0 {
			m["attributes"] = op.Attributes
		}
		ops = append(ops, m)
	}
	b, _ := json.Marshal(finite(ygo.JSONValue(ops)))
	return b
}

// marshalMapKeys renders a map event's changed keys as JSON.
func marshalMapKeys(keys map[string]ygo.KeyChange) []byte {
	out := make(map[string]any, len(keys))
	for k, c := range keys {
		entry := map[string]any{"action": c.Action}
		if c.OldValue != nil {
			entry["oldValue"] = xmlAsNull([]any{c.OldValue})[0]
		}
		out[k] = entry
	}
	// ForJSON drops an undefined oldValue, as JSON.stringify does.
	b, _ := json.Marshal(finite(ygo.JSONValue(out)))
	return b
}

// xmlAsNull returns values with each XML type a peer stored (an element, a
// fragment, a text) and each subdocument handle as nil, so it renders as
// null in an event, as GetJSON renders it, and as it did before the core
// read such values as their wrappers (1.64.0) and handles (1.70.0). Other
// values are kept; the caller's slice is not changed.
func xmlAsNull(values []any) []any {
	var out []any
	for i, v := range values {
		switch v.(type) {
		case *ygo.XmlElement, *ygo.XmlFragment, *ygo.XmlText, *ygo.Doc:
			if out == nil {
				out = append([]any(nil), values...)
			}
			out[i] = nil
		}
	}
	if out == nil {
		return values
	}
	return out
}
