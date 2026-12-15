package gomobile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/Deln0r/ygo"
)

// Subdocuments, as yjs keeps them: a document nested in a Map or an Array
// as a reference (its GUID and options); its content syncs as a document of
// its own (a Client of its own, ObserveUpdates on it). Every reference has
// its own handle; any Doc a method of this package returns for it shares
// its listeners with every other Doc of the same handle (IsSameDocument).

// NewDocWithOptionsJSON returns a new document made with yjs's Doc
// options, given as a JSON object with yjs's names, every key optional:
//
//	{"guid":"notes-1","autoLoad":true,"meta":{"title":"a"},
//	 "collectionid":"c","shouldLoad":false,"gc":false}
//
// guid and collectionid, when given, are non-empty strings; autoLoad,
// shouldLoad and gc are booleans; meta is any JSON value (null is none),
// its object keys written in ascending order. An unknown key, a key of the
// wrong type, or text that is not one JSON object is an error. Insert the
// document with Map.SetSubdoc or Array.InsertSubdoc; the reference carries
// gc:false, autoLoad and meta, not shouldLoad or collectionid (as in yjs).
func NewDocWithOptionsJSON(optionsJSON []byte) (*Doc, error) {
	var raw map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(optionsJSON))
	if err := dec.Decode(&raw); err != nil || raw == nil {
		return nil, fmt.Errorf("gomobile: options: want one JSON object: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("gomobile: options: trailing data after the JSON object")
	}
	opts := ygo.Options{}
	str := func(k string) (string, error) {
		var s string
		if err := json.Unmarshal(raw[k], &s); err != nil || s == "" {
			return "", fmt.Errorf("gomobile: options: %s must be a non-empty string", k)
		}
		return s, nil
	}
	boolean := func(k string) (bool, error) {
		switch string(bytes.TrimSpace(raw[k])) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
		return false, fmt.Errorf("gomobile: options: %s must be true or false", k)
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var err error
	for _, k := range keys {
		switch k {
		case "guid":
			opts.GUID, err = str(k)
		case "collectionid":
			opts.CollectionID, err = str(k)
		case "autoLoad":
			opts.AutoLoad, err = boolean(k)
		case "shouldLoad":
			var b bool
			b, err = boolean(k)
			opts.DeferLoad = !b
		case "gc":
			var b bool
			b, err = boolean(k)
			opts.DisableGC = !b
		case "meta":
			var v any
			if v, err = jsonToValue(raw[k]); err == nil {
				opts.Meta = v
			}
		default:
			err = fmt.Errorf("gomobile: options: unknown key %q (guid, autoLoad, meta, collectionid, shouldLoad, gc)", k)
		}
		if err != nil {
			return nil, err
		}
	}
	return wrap(ygo.NewDocWithOptions(opts)), nil
}

// GUID returns the document's GUID, the identity a subdocument reference
// carries.
func (d *Doc) GUID() string { return d.inner.GUID() }

// ShouldLoad reports whether the document is marked to load (yjs
// shouldLoad): from the start unless made with shouldLoad false; for a
// subdocument a peer added, when its reference asks for autoLoad or after
// Load.
func (d *Doc) ShouldLoad() bool { return d.inner.ShouldLoad() }

// AutoLoad reports the autoLoad option, the document's own or the one its
// reference carried.
func (d *Doc) AutoLoad() bool { return d.inner.AutoLoad() }

// MetaJSON returns the meta option as JSON, "null" when there is none.
func (d *Doc) MetaJSON() []byte { return valueToJSON(d.inner.Meta()) }

// CollectionID returns the collection ID, "" when there is none
// (HasCollectionID).
func (d *Doc) CollectionID() string {
	id, _ := d.inner.CollectionID()
	return id
}

// HasCollectionID reports whether the document has a collection ID: its
// own, or its parent's, taken when its reference was added.
func (d *Doc) HasCollectionID() bool {
	_, ok := d.inner.CollectionID()
	return ok
}

// CollectionIDJSON returns the collection ID as JSON, of any type a peer
// wrote it with (CollectionID reads another type as ""), and "null" when
// there is none.
func (d *Doc) CollectionIDJSON() []byte {
	v, _ := d.inner.CollectionIDValue()
	return valueToJSON(v)
}

// IsDestroyed reports whether the document was a subdocument whose
// reference was removed. Its listeners were dropped then (yjs destroy);
// setting one again works.
func (d *Doc) IsDestroyed() bool { return d.inner.IsDestroyed() }

// Load marks a subdocument to load, and its parent reports it loaded
// (yjs load()). It never blocks, and is safe inside a listener.
func (d *Doc) Load() { d.inner.Load() }

// IsSameDocument reports whether d and other are handles of one document
// (the Doc objects this package returns are not unique per document).
func (d *Doc) IsSameDocument(other *Doc) bool {
	return other != nil && d.inner == other.inner
}

// SubdocGUIDsJSON returns the GUIDs of the referenced subdocuments as a
// JSON array, each once, in the order their references were added.
func (d *Doc) SubdocGUIDsJSON() []byte {
	b, err := json.Marshal(d.inner.Subdocs())
	if err != nil || bytes.Equal(b, []byte("null")) {
		return []byte("[]")
	}
	return b
}

// SetSubdoc sets key to a reference to sub, which becomes a subdocument of
// this map's document (yjs map.set(key, doc)): the transaction reports it
// added, and loaded unless sub was made with shouldLoad false. An error,
// changing nothing, when sub is nil, is already a reference (here or in
// another document), was one, or is this document.
func (m *Map) SetSubdoc(key string, sub *Doc) error {
	if sub == nil {
		return errors.New("gomobile: SetSubdoc: nil document")
	}
	txn := m.d.writeTxn()
	defer txn.Commit()
	return m.inner.SetSubdoc(txn, key, sub.inner)
}

// GetSubdoc returns the subdocument referenced under key, or nil when key
// holds no live reference.
func (m *Map) GetSubdoc(key string) *Doc {
	rtxn := m.d.inner.ReadTxn()
	defer rtxn.Close()
	h, ok := m.inner.GetDoc(m.d.inner, key)
	if !ok {
		return nil
	}
	return wrap(h)
}

// InsertSubdoc inserts a reference to sub at index (past the end it goes
// last), as Map.SetSubdoc does for a key.
func (a *Array) InsertSubdoc(index int, sub *Doc) error {
	if sub == nil {
		return errors.New("gomobile: InsertSubdoc: nil document")
	}
	if index < 0 {
		return fmt.Errorf("gomobile: InsertSubdoc: negative index %d", index)
	}
	txn := a.d.writeTxn()
	defer txn.Commit()
	return a.inner.InsertSubdoc(txn, uint64(index), sub.inner)
}

// GetSubdoc returns the subdocument referenced at index, or nil when the
// element there is not one.
func (a *Array) GetSubdoc(index int) *Doc {
	if index < 0 {
		return nil
	}
	rtxn := a.d.inner.ReadTxn()
	defer rtxn.Close()
	h, ok := a.inner.GetDoc(a.d.inner, uint64(index))
	if !ok {
		return nil
	}
	return wrap(h)
}

// SubdocsListener receives a document's subdocument changes. Implement it
// in Swift / Kotlin and pass it to ObserveSubdocs. Called while the
// document lock is held: read the event, hand it off and return; Load on
// a subdocument is safe here, other calls into the document are not.
type SubdocsListener interface {
	OnSubdocs(e *SubdocsEvent)
}

// SubdocsEvent is one transaction's subdocument changes (yjs 'subdocs'):
// the references added, removed and loaded, one entry per reference. A
// removed reference is reported twice, as in yjs: by the transaction that
// removed it and by its destroy right after.
type SubdocsEvent struct {
	added, removed, loaded []*Doc
	json                   []byte
}

// AddedCount returns the number of added references.
func (e *SubdocsEvent) AddedCount() int { return len(e.added) }

// Added returns the i-th added subdocument, nil when i is out of range.
func (e *SubdocsEvent) Added(i int) *Doc { return at(e.added, i) }

// RemovedCount returns the number of removed references.
func (e *SubdocsEvent) RemovedCount() int { return len(e.removed) }

// Removed returns the i-th removed subdocument, nil when out of range.
func (e *SubdocsEvent) Removed(i int) *Doc { return at(e.removed, i) }

// LoadedCount returns the number of subdocuments reported loaded.
func (e *SubdocsEvent) LoadedCount() int { return len(e.loaded) }

// Loaded returns the i-th loaded subdocument, nil when out of range.
func (e *SubdocsEvent) Loaded(i int) *Doc { return at(e.loaded, i) }

// JSON returns the event's GUIDs: {"added":[...],"removed":[...],"loaded":[...]}.
func (e *SubdocsEvent) JSON() []byte { return e.json }

func at(list []*Doc, i int) *Doc {
	if i < 0 || i >= len(list) {
		return nil
	}
	return list[i]
}

func newSubdocsEvent(ev ygo.SubdocsEvent) *SubdocsEvent {
	wrapAll := func(list []*ygo.Doc) []*Doc {
		out := make([]*Doc, len(list))
		for i, h := range list {
			out[i] = wrap(h)
		}
		return out
	}
	guids := func(list []string) []string {
		if list == nil {
			return []string{}
		}
		return list
	}
	b, _ := json.Marshal(map[string][]string{"added": guids(ev.Added), "removed": guids(ev.Removed), "loaded": guids(ev.Loaded)})
	return &SubdocsEvent{added: wrapAll(ev.AddedDocs), removed: wrapAll(ev.RemovedDocs), loaded: wrapAll(ev.LoadedDocs), json: b}
}

// ObserveSubdocs registers the document's subdocument listener: one per
// document, shared by its WithOrigin handles; this replaces the one set
// before, and nil detaches.
func (d *Doc) ObserveSubdocs(l SubdocsListener) {
	sh := d.shared
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.subdocsListener = l
	if l == nil {
		return
	}
	// As ObserveUpdates: registered again only after a destroy dropped
	// the document's handlers.
	drops := d.inner.ListenerDrops()
	if sh.subdocsObserved && sh.subdocsDrops == drops {
		return
	}
	if sh.subdocsUnsub != nil {
		sh.subdocsUnsub()
	}
	sh.subdocsObserved, sh.subdocsDrops = true, drops
	sh.subdocsUnsub = d.inner.OnSubdocs(func(ev ygo.SubdocsEvent) {
		sh.mu.Lock()
		cur := sh.subdocsListener
		sh.mu.Unlock()
		if cur != nil {
			cur.OnSubdocs(newSubdocsEvent(ev))
		}
	})
}
