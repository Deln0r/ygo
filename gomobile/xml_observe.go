package gomobile

import (
	"encoding/json"
	"slices"
	"sort"
	"sync"

	"github.com/Deln0r/ygo"
)

// XmlChangeListener receives an XML node's changes (yjs YXmlEvent).
// Implement it in Swift / Kotlin and pass it to ObserveChanges. eventJSON:
//
//		{"delta":[{"retain":1},{"insert":[{"nodeName":"p","attributes":{},"children":[]}]},{"delete":1}],
//		 "keys":{"class":{"action":"update","oldValue":"a","value":"b"}},
//		 "childListChanged":true,"attributesChanged":["class"]}
//
//	  - delta: the child list change. An inserted child is a snapshot taken
//	    in the same transaction: an element is {"nodeName", "attributes",
//	    "children"} with its subtree, an XmlText {"nodeName":"#text",
//	    "attributes", "delta": its content as a Quill delta}; a subdocument
//	    and any other shared type is null. Descendants of an inserted node
//	    come in its snapshot and get no events of their own, as in yjs.
//	  - keys: the attributes whose value changed: action add, update or
//	    delete; oldValue for update and delete (null for a stored null);
//	    value, the value after the transaction, for add and update (an
//	    extension of yjs's keys).
//	  - childListChanged and attributesChanged: yjs's raw flags; an attribute
//	    set and removed in one transaction is in attributesChanged, not in
//	    keys.
//
// Called while the document lock is held, as the other listeners: hand the
// JSON off and return, do not call back into the document.
type XmlChangeListener interface {
	OnXmlChange(eventJSON []byte)
}

// XmlDeepChangeListener receives the changes of an XML node and of every
// node under it, one array per transaction, in the core's order:
//
//	[{"path":[0],"kind":"xml",...the fields of XmlChangeListener's event},
//	 {"path":[0,1],"kind":"text","delta":[Quill ops],"keys":{...}}]
//
// kind is xml for elements and fragments, text for an XmlText (its delta
// read as a yjs binding reads it, and keys for its attributes), map or
// array for a shared type a peer put in an attribute. A path segment is a
// child index, or an attribute name.
type XmlDeepChangeListener interface {
	OnXmlDeepChange(eventsJSON []byte)
}

// ObserveChanges registers the fragment's listener, replacing the one this
// handle set before; nil detaches.
func (f *XmlFragment) ObserveChanges(l XmlChangeListener) {
	f.obs.setShallow(xmlRegister(l, f.inner.Observe))
}

// ObserveDeepChanges registers the fragment's deep listener, replacing the
// one this handle set before; nil detaches. It is apart from
// ObserveChanges: a handle can hold one of each.
func (f *XmlFragment) ObserveDeepChanges(l XmlDeepChangeListener) {
	var deliver func([]byte)
	if l != nil {
		deliver = l.OnXmlDeepChange
	}
	f.obs.setDeep(deliver, f.inner.ObserveDeep)
}

// ObserveChanges registers the element's listener (see
// XmlFragment.ObserveChanges).
func (e *XmlElement) ObserveChanges(l XmlChangeListener) {
	e.obs.setShallow(xmlRegister(l, e.inner.Observe))
}

// ObserveDeepChanges registers the element's deep listener (see
// XmlFragment.ObserveDeepChanges).
func (e *XmlElement) ObserveDeepChanges(l XmlDeepChangeListener) {
	var deliver func([]byte)
	if l != nil {
		deliver = l.OnXmlDeepChange
	}
	e.obs.setDeep(deliver, e.inner.ObserveDeep)
}

// xmlRegister is the registration of l on an XML node, nil for a nil l.
func xmlRegister(l XmlChangeListener, observe func(func(*ygo.XmlEvent)) func()) func() func() {
	if l == nil {
		return nil
	}
	return func() func() {
		return observe(func(e *ygo.XmlEvent) {
			b, _ := json.Marshal(xmlEventValue(e))
			l.OnXmlChange(b)
		})
	}
}

// observers holds a handle's two listener slots, shallow (ObserveChanges)
// and deep (ObserveDeepChanges). The mutex is held only while a slot is
// replaced, never while a listener runs, so a listener may replace either
// slot of its own handle. The core's registration lock is a leaf, taken
// inside it. Removing a listener does not stop a delivery that has
// already started, as in the core.
type observers struct {
	mu            sync.Mutex // serializes the replace steps
	unobserve     func()
	unobserveDeep func()
}

// replace removes the slot's listener and, when register is not nil,
// registers the new one.
func (o *observers) replace(slot *func(), register func() func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if *slot != nil {
		(*slot)()
		*slot = nil
	}
	if register != nil {
		*slot = register()
	}
}

func (o *observers) setShallow(register func() func()) { o.replace(&o.unobserve, register) }

// setDeep registers deliver as the deep slot's listener (nil detaches):
// each transaction's events as one JSON array.
func (o *observers) setDeep(deliver func([]byte), observeDeep func(func([]any)) func()) {
	var register func() func()
	if deliver != nil {
		register = func() func() {
			return observeDeep(func(evs []any) { deliver(deepEventsJSON(evs)) })
		}
	}
	o.replace(&o.unobserveDeep, register)
}

// deepEventsJSON is a deep listener's array: one entry per event.
func deepEventsJSON(evs []any) []byte {
	out := make([]any, 0, len(evs))
	for _, ev := range evs {
		if v := deepEventValue(ev); v != nil {
			out = append(out, v)
		}
	}
	b, _ := json.Marshal(out)
	return b
}

// jsonValue is v as the JSON accessors render it, as a value to marshal:
// a shared type or a subdocument is nil, the rest as GetJSON writes it.
func jsonValue(v any) any {
	if nestedValue(v) {
		return nil
	}
	return finite(ygo.JSONValue(v))
}

// nodeSnapshot is a child as XML events give it: an element or XmlText
// with its attributes and content, read with the core's lock-free reads
// (the listener runs under the document lock).
func nodeSnapshot(v any) any {
	switch x := v.(type) {
	case *ygo.XmlElement:
		children := []any{}
		x.Range(func(_ uint64, c any) bool {
			children = append(children, nodeSnapshot(c))
			return true
		})
		return map[string]any{"nodeName": x.NodeName(), "attributes": attrsValue(x.AttributesAny()), "children": children}
	case *ygo.XmlText:
		return map[string]any{"nodeName": "#text", "attributes": attrsValue(x.Attributes()), "delta": textDeltaValue(x.ToDelta())}
	}
	return jsonValue(v)
}

func attrsValue(attrs map[string]any) map[string]any {
	out := make(map[string]any, len(attrs))
	for k, v := range attrs {
		if _, ok := v.(ygo.Undefined); ok {
			continue // JSON.stringify leaves an undefined value's key out
		}
		out[k] = jsonValue(v)
	}
	return out
}

// textDeltaValue is a Quill delta as a value to marshal, an embedded
// shared type as null.
func textDeltaValue(delta []ygo.DeltaOp) []any {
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
			// set), which yjs gives as {"insert":null}.
			m["insert"] = jsonValue(op.Embed)
		}
		if len(op.Attributes) > 0 {
			m["attributes"] = jsonValue(map[string]any(op.Attributes))
		}
		ops = append(ops, m)
	}
	return ops
}

// childDeltaValue is a child-list delta with each inserted child
// snapshotted.
func childDeltaValue(delta []ygo.ArrayDeltaOp) []any {
	ops := make([]any, 0, len(delta))
	for _, op := range delta {
		switch {
		case op.Insert != nil:
			ins := make([]any, len(op.Insert))
			for i, v := range op.Insert {
				ins[i] = nodeSnapshot(v)
			}
			ops = append(ops, map[string]any{"insert": ins})
		case op.Delete > 0:
			ops = append(ops, map[string]any{"delete": op.Delete})
		default:
			ops = append(ops, map[string]any{"retain": op.Retain})
		}
	}
	return ops
}

// keysValue is an event's keys with the value after the transaction, read
// by current (nil for a key that is not set).
func keysValue(keys map[string]ygo.KeyChange, current func(string) (any, bool)) map[string]any {
	out := make(map[string]any, len(keys))
	for k, c := range keys {
		entry := map[string]any{"action": c.Action}
		// An undefined old or new value leaves its key out, as
		// JSON.stringify does with yjs's event; a stored null is null.
		if v, ok := oldValue(c); ok {
			entry["oldValue"] = v
		}
		if c.Action != "delete" {
			if v, ok := current(k); ok {
				if _, undef := v.(ygo.Undefined); !undef {
					entry["value"] = jsonValue(v)
				}
			}
		}
		out[k] = entry
	}
	return out
}

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func xmlEventValue(e *ygo.XmlEvent) map[string]any {
	current := func(string) (any, bool) { return nil, false }
	if el, ok := e.Target.(*ygo.XmlElement); ok {
		current = el.GetAttributeAny
	}
	return map[string]any{
		"delta":             childDeltaValue(e.Delta),
		"keys":              keysValue(e.Keys, current),
		"childListChanged":  e.ChildListChanged,
		"attributesChanged": sortedKeys(e.AttributesChanged),
	}
}

func pathValue(p []any) []any {
	if p == nil {
		return []any{}
	}
	return slices.Clone(p)
}

// deepEventValue is one event of a deep listener's array.
func deepEventValue(ev any) map[string]any {
	switch e := ev.(type) {
	case *ygo.XmlEvent:
		v := xmlEventValue(e)
		v["path"], v["kind"] = pathValue(e.Path), "xml"
		return v
	case *ygo.TextEvent:
		keys := map[string]any{}
		if len(e.Keys) > 0 {
			keys = keysValue(e.Keys, e.Target.GetAttribute)
		}
		return map[string]any{"path": pathValue(e.Path), "kind": "text", "delta": textDeltaValue(e.ReadDelta()), "keys": keys}
	case *ygo.MapEvent:
		get := func(k string) (any, bool) {
			if !e.Target.Has(k) {
				return nil, false
			}
			return e.Target.Get(k), true
		}
		return map[string]any{"path": pathValue(e.Path), "kind": "map", "keys": keysValue(e.Keys, get)}
	case *ygo.ArrayEvent:
		return map[string]any{"path": pathValue(e.Path), "kind": "array", "delta": childDeltaValue(e.Delta)}
	}
	return nil
}
