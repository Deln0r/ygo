package doc

import (
	"errors"
	"slices"

	"github.com/Deln0r/ygo/internal/block"
)

// Subdocuments, as yjs keeps them: every reference (a ContentDoc item)
// has its own handle (yjs's ContentDoc.doc), made when the item
// integrates; a transaction collects the handles it added, removed and
// loaded as yjs's subdocsAdded / subdocsRemoved / subdocsLoaded Sets; the
// parent's registry (yjs doc.subdocs) and each added handle's client ID
// and collection ID change at the end of the commit, right before
// OnSubdocs; each removed handle is then destroyed, which reports it
// removed once more in a transaction of its own, as yjs's Doc.destroy.

// ErrSubdocInUse is returned when a document cannot become a subdocument
// reference: it already is one (here or in another document), it was a
// reference that has been removed, or it is the parent itself. yjs gives
// each reference its own Doc; make another handle with the same GUID for a
// second reference.
var ErrSubdocInUse = errors.New("ygo: the document is already a subdocument reference, was one, or is the parent")

// ShouldLoad reports whether the document is marked to load: yjs
// shouldLoad. True from the start for a document made by
// NewDocWithOptions without DeferLoad; for a subdocument a peer added,
// true when its reference asks for autoLoad, or after Load.
func (d *Doc) ShouldLoad() bool {
	d.subdocsMu.Lock()
	defer d.subdocsMu.Unlock()
	return d.shouldLoad
}

// AutoLoad reports the autoLoad option (yjs autoLoad): set by
// Options.AutoLoad, or read from the reference a peer wrote.
func (d *Doc) AutoLoad() bool {
	d.subdocsMu.Lock()
	defer d.subdocsMu.Unlock()
	return d.autoLoad
}

// Meta returns the meta option (yjs meta): Options.Meta, or the value a
// peer wrote in the reference; nil when there is none.
func (d *Doc) Meta() any {
	d.subdocsMu.Lock()
	defer d.subdocsMu.Unlock()
	return d.meta
}

// CollectionID returns the collection ID (yjs collectionid) and whether
// the document has one: from Options.CollectionID, from a reference that
// carried one, or, for a subdocument without one, its parent's, taken
// when the reference was added. A peer can write a value of another type;
// it reads as ("", true) here, and as written from CollectionIDValue.
func (d *Doc) CollectionID() (string, bool) {
	d.subdocsMu.Lock()
	defer d.subdocsMu.Unlock()
	s, _ := d.collection.(string)
	return s, d.hasCollection
}

// CollectionIDValue returns the collection ID as written, of any type a
// peer gave it (yjs keeps a reference's collectionid as it reads it), and
// whether the document has one.
func (d *Doc) CollectionIDValue() (any, bool) {
	d.subdocsMu.Lock()
	defer d.subdocsMu.Unlock()
	if !d.hasCollection {
		return nil, false
	}
	return d.collection, true
}

// ListenerDrops counts the times a destroy dropped the document's
// listeners (OnUpdate, OnUpdateV2, OnAfterTransaction, OnSubdocs): twice
// for a removed subdocument, by the removal and by its echo. Code that
// registered a listener and keeps the count it saw can tell it must
// register again.
func (d *Doc) ListenerDrops() uint64 { return d.listenerDrops.Load() }

// IsDestroyed reports whether the document was destroyed (yjs
// isDestroyed): by Destroy, or as a subdocument whose reference was
// removed. A destroyed handle no longer reports to its parent and cannot be
// inserted again.
func (d *Doc) IsDestroyed() bool {
	d.subdocsMu.Lock()
	defer d.subdocsMu.Unlock()
	return d.destroyed
}

// Subdoc returns the handle of the first subdocument referenced with the
// given GUID (in the order the references were added, yjs doc.subdocs).
// When no reference holds that GUID it returns a handle cached per GUID,
// made on first use with DeferLoad, which is not a subdocument: a reference
// that arrives later gets a handle of its own. Safe for concurrent use.
func (d *Doc) Subdoc(guid string) *Doc {
	d.subdocsMu.Lock()
	defer d.subdocsMu.Unlock()
	for _, s := range d.subdocList {
		if s.guid == guid {
			return s
		}
	}
	if c, ok := d.subdocCache[guid]; ok {
		return c
	}
	c := NewDocWithOptions(Options{GUID: guid, ClientIDBits: d.clientIDBits, DeferLoad: true})
	c.guid = guid
	if d.subdocCache == nil {
		d.subdocCache = map[string]*Doc{}
	}
	d.subdocCache[guid] = c
	return c
}

// LookupSubdoc is Subdoc without making a handle: the first referenced
// subdocument with that GUID, else a handle Subdoc or PutSubdoc cached.
func (d *Doc) LookupSubdoc(guid string) (*Doc, bool) {
	d.subdocsMu.Lock()
	defer d.subdocsMu.Unlock()
	for _, s := range d.subdocList {
		if s.guid == guid {
			return s, true
		}
	}
	c, ok := d.subdocCache[guid]
	return c, ok
}

// PutSubdoc caches sub under its GUID for Subdoc and LookupSubdoc when no
// reference holds that GUID; a no-op when one is cached already. It does
// not make sub a subdocument (Map.SetSubdoc does).
func (d *Doc) PutSubdoc(sub *Doc) {
	d.subdocsMu.Lock()
	defer d.subdocsMu.Unlock()
	if d.subdocCache == nil {
		d.subdocCache = map[string]*Doc{}
	}
	if _, ok := d.subdocCache[sub.guid]; !ok {
		d.subdocCache[sub.guid] = sub
	}
}

// RemoveSubdoc drops the handle cached for guid (Subdoc, PutSubdoc). It
// does not touch referenced subdocuments, which leave when their
// reference is removed.
func (d *Doc) RemoveSubdoc(guid string) {
	d.subdocsMu.Lock()
	defer d.subdocsMu.Unlock()
	delete(d.subdocCache, guid)
}

// Subdocs returns the GUIDs of the referenced subdocuments, each once, in
// the order their references were added (yjs getSubdocGuids).
func (d *Doc) Subdocs() []string {
	d.subdocsMu.Lock()
	defer d.subdocsMu.Unlock()
	out := make([]string, 0, len(d.subdocList))
	seen := map[string]bool{}
	for _, s := range d.subdocList {
		if !seen[s.guid] {
			seen[s.guid] = true
			out = append(out, s.guid)
		}
	}
	return out
}

// GetSubdocs returns the handles of the referenced subdocuments, one per
// reference, in the order the references were added (yjs getSubdocs).
func (d *Doc) GetSubdocs() []*Doc {
	d.subdocsMu.Lock()
	defer d.subdocsMu.Unlock()
	return append([]*Doc(nil), d.subdocList...)
}

// SubdocContent is the content of a reference to sub, as yjs ContentDoc
// writes it: the GUID, then gc:false when sub has GC off, autoLoad:true,
// and meta when it has one, in that order; the handle goes with it.
func SubdocContent(sub *Doc) block.Content {
	sub.subdocsMu.Lock()
	defer sub.subdocsMu.Unlock()
	opts := map[string]any{}
	if !sub.gc {
		opts["gc"] = false
	}
	if sub.autoLoad {
		opts["autoLoad"] = true
	}
	if sub.meta != nil {
		opts["meta"] = sub.meta
	}
	return block.Content{Kind: block.KindDoc, DocGuid: sub.guid, DocOpts: opts, DocMetaOrder: sub.metaOrder, DocHandle: sub}
}

// ClaimSubdoc makes sub the handle of a reference d is about to
// integrate, or reports ErrSubdocInUse. Call it before changing anything:
// the reference's integration attaches it.
func (d *Doc) ClaimSubdoc(sub *Doc) error {
	if sub == nil || sub == d {
		return ErrSubdocInUse
	}
	sub.subdocsMu.Lock()
	defer sub.subdocsMu.Unlock()
	if sub.owner != nil || sub.destroyed {
		return ErrSubdocInUse
	}
	sub.owner = d
	return nil
}

// UnclaimSubdoc gives back a claim whose reference never integrated.
func (d *Doc) UnclaimSubdoc(sub *Doc) {
	sub.subdocsMu.Lock()
	defer sub.subdocsMu.Unlock()
	if sub.owner == d && sub.item == nil {
		sub.owner = nil
	}
}

// newRefHandle makes the handle of a reference read from content, as yjs
// createDocFromOpts: GC off only with gc:false, autoLoad and meta from the
// written options, shouldLoad from a shouldLoad or autoLoad option (unless
// deferred: a destroyed reference's replacement), and the collection ID
// the reference carried.
func (d *Doc) newRefHandle(c block.Content, deferLoad bool) *Doc {
	gcOff := c.DocOpts["gc"] == false
	auto := c.DocOpts["autoLoad"] == true
	sub := NewDocWithOptions(Options{GUID: c.DocGuid, DisableGC: gcOff, ClientIDBits: d.clientIDBits, DeferLoad: true})
	// The reference's GUID as written, "" included (yjs allows it; the
	// option's zero value would draw a random one).
	sub.guid = c.DocGuid
	sub.autoLoad = auto
	sub.meta = c.DocOpts["meta"]
	sub.metaOrder = c.DocMetaOrder
	sub.shouldLoad = !deferLoad && (c.DocShouldLoad || auto)
	sub.collection, sub.hasCollection = c.DocCollection, c.DocHasCollection
	return sub
}

// replacementHandle makes the handle a destroyed reference's item gets, as
// yjs new Doc({ guid, ...content.opts, shouldLoad: false }): from the
// written options only, so a collectionid or shouldLoad read from the
// update is not carried over (the handle inherits its parent's collection
// ID when it is added), and not marked to load.
func (d *Doc) replacementHandle(c block.Content) *Doc {
	c.DropDecodedDocOptions()
	return d.newRefHandle(c, true)
}

// AddedSubdoc implements block.IntegrateContext: item, a subdocument
// reference, just integrated (yjs ContentDoc.integrate). Its handle is
// attached to it (one is made for a reference read from an update), and
// goes into the transaction's Added, and into its Loaded when it is
// marked to load at this moment.
func (t *TransactionMut) AddedSubdoc(item *block.Item) {
	d := t.doc
	sub, _ := item.Content.DocHandle.(*Doc)
	if sub == nil {
		sub = d.newRefHandle(item.Content, false)
		item.Content.DocHandle = sub
	}
	// The destroyed check and the attachment in one critical section: a
	// Destroy marks the handle under the same lock.
	for {
		sub.subdocsMu.Lock()
		if !sub.destroyed {
			break
		}
		if sub.owner == d && sub.item == nil {
			sub.owner = nil // its claim, given up
		}
		sub.subdocsMu.Unlock()
		// Destroyed between its claim and this integration: the reference
		// gets a fresh handle, as yjs's destroy gives one.
		sub = d.replacementHandle(item.Content)
		item.Content.DocHandle = sub
	}
	sub.owner, sub.item, sub.ref = d, item, item
	load := sub.shouldLoad
	sub.subdocsMu.Unlock()
	d.followMu.Lock()
	t.subAdded = addDoc(t.subAdded, sub)
	if load {
		t.subLoaded = addDoc(t.subLoaded, sub)
	}
	d.followMu.Unlock()
}

// subdocDeleted is yjs ContentDoc.delete for item, a reference this
// transaction deletes: a handle added in this transaction leaves Added
// (it stays in Loaded), any other goes into Removed.
func (t *TransactionMut) subdocDeleted(item *block.Item) {
	sub, _ := item.Content.DocHandle.(*Doc)
	if sub == nil {
		return
	}
	d := t.doc
	d.followMu.Lock()
	defer d.followMu.Unlock()
	for i, s := range t.subAdded {
		if s == sub {
			t.subAdded = append(t.subAdded[:i:i], t.subAdded[i+1:]...)
			return
		}
	}
	t.subRemoved = addDoc(t.subRemoved, sub)
}

// addDoc appends sub unless the list has it: a JS Set's add.
func addDoc(list []*Doc, sub *Doc) []*Doc {
	for _, s := range list {
		if s == sub {
			return list
		}
	}
	return append(list, sub)
}

func guidsOf(list []*Doc) []string {
	if len(list) == 0 {
		return nil
	}
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = s.guid
	}
	return out
}

// SubdocsEvent carries the subdocument changes of one transaction, as
// yjs's 'subdocs' event: the references added, removed and loaded, as
// GUIDs and as handles (one entry per reference, in the order yjs's Sets
// hold them).
type SubdocsEvent struct {
	Added   []string
	Removed []string
	Loaded  []string

	AddedDocs   []*Doc
	RemovedDocs []*Doc
	LoadedDocs  []*Doc
}

// registeredSubdocs gives each OnSubdocs registration a stable identity
// for unsubscribe.
type registeredSubdocs struct {
	fn func(SubdocsEvent)
}

// OnSubdocs registers fn to fire after any transaction that changed the
// document's subdocuments. Returns an unsubscribe function. A sync
// provider uses this to learn which nested documents to start or stop
// syncing. It fires at the end of the commit, after garbage collection
// and the update handlers, where yjs emits 'subdocs'; the write lock is
// still held. A removed reference is reported twice, as in yjs: in the
// transaction that removed it, and again by the transaction that destroys
// its handle right after.
func (d *Doc) OnSubdocs(fn func(SubdocsEvent)) func() {
	h := &registeredSubdocs{fn: fn}
	d.handlersMu.Lock()
	d.subdocsHandlers = append(d.subdocsHandlers, h)
	d.handlersMu.Unlock()
	return func() {
		d.handlersMu.Lock()
		defer d.handlersMu.Unlock()
		for i, r := range d.subdocsHandlers {
			if r == h {
				d.subdocsHandlers = append(d.subdocsHandlers[:i], d.subdocsHandlers[i+1:]...)
				return
			}
		}
	}
}

// fireSubdocs is the end of yjs cleanupTransactions for subdocuments: each
// added handle takes the parent's client ID and, without one, its
// collection ID, and joins the registry; each removed one leaves it; the
// OnSubdocs handlers run; then each removed handle is destroyed.
func (d *Doc) fireSubdocs(t *TransactionMut) {
	d.followMu.Lock()
	added := append([]*Doc(nil), t.subAdded...)
	removed := append([]*Doc(nil), t.subRemoved...)
	loaded := append([]*Doc(nil), t.subLoaded...)
	d.followMu.Unlock()
	if len(added) == 0 && len(removed) == 0 && len(loaded) == 0 {
		return
	}
	d.subdocsMu.Lock()
	col, hasCol := d.collection, d.hasCollection
	for _, s := range added {
		d.subdocList = addDoc(d.subdocList, s)
		if d.subdocCache[s.guid] == s {
			delete(d.subdocCache, s.guid)
		}
	}
	for _, s := range removed {
		if i := slices.Index(d.subdocList, s); i >= 0 {
			// slices.Delete clears the vacated slot, so the backing array
			// does not keep the removed handle (and its document) alive.
			d.subdocList = slices.Delete(d.subdocList, i, i+1)
		}
	}
	if len(d.subdocList) == 0 {
		d.subdocList = nil
	}
	d.subdocsMu.Unlock()
	id := d.clientID.Load()
	for _, s := range added {
		s.clientID.Store(id)
		s.subdocsMu.Lock()
		if !s.hasCollection && hasCol {
			s.collection, s.hasCollection = col, true
		}
		s.subdocsMu.Unlock()
	}
	d.handlersMu.Lock()
	handlers := append([]*registeredSubdocs(nil), d.subdocsHandlers...)
	d.handlersMu.Unlock()
	ev := SubdocsEvent{
		Added: guidsOf(added), Removed: guidsOf(removed), Loaded: guidsOf(loaded),
		AddedDocs: added, RemovedDocs: removed, LoadedDocs: loaded,
	}
	for _, h := range handlers {
		RunCallback(t, func() { h.fn(ev) })
	}
	for _, s := range removed {
		d.destroyRef(t, s)
	}
}

// SubdocsAdded returns the GUIDs of the references this transaction
// added (one per reference, in the order they integrated).
func (t *TransactionMut) SubdocsAdded() []string {
	t.doc.followMu.Lock()
	defer t.doc.followMu.Unlock()
	return guidsOf(t.subAdded)
}

// SubdocsRemoved returns the GUIDs of the references this transaction
// removed.
func (t *TransactionMut) SubdocsRemoved() []string {
	t.doc.followMu.Lock()
	defer t.doc.followMu.Unlock()
	return guidsOf(t.subRemoved)
}

// SubdocsLoaded returns the GUIDs of the subdocuments this transaction
// reports loaded.
func (t *TransactionMut) SubdocsLoaded() []string {
	t.doc.followMu.Lock()
	defer t.doc.followMu.Unlock()
	return guidsOf(t.subLoaded)
}

// Load marks the document to load (yjs load()). On a subdocument whose
// reference is live and which was not marked yet, its parent reports it
// in OnSubdocs' Loaded, in a transaction of its own:
//   - called while a write transaction of the parent is open (its body),
//     in that transaction, as yjs's load() joins an open transaction;
//   - called while the parent's commit is delivering (from one of its
//     observers or handlers, or from another goroutine), in a transaction
//     that commit runs after the follow-ups queued before the call and
//     before those queued after it, as yjs's load() opens its transaction
//     at the call: a Load from an observer, or an after-transaction,
//     update or OnSubdocs handler, is reported before the destroy echo of
//     a reference that commit removed;
//   - otherwise at once, when the parent is free, or by whoever releases
//     the parent's lock next (a read transaction's Close, the end of a
//     commit).
//
// In the first two cases ShouldLoad is true when Load returns; in the
// last, once the parent's transaction committed without a callback
// panicking (yjs sets shouldLoad after its transaction, so an OnSubdocs
// handler of that transaction still sees false, and a Load from a
// callback of that transaction reports the subdocument again, in a
// transaction of its own, and marks it). Concurrent Loads from other
// goroutines report it once. Load never blocks and is safe anywhere,
// inside the parent's transactions and callbacks included. A callback's
// panic in the transaction Load runs is raised by Load (or by the call
// that released the lock), and the subdocument is then not marked, so a
// later Load reports it again, unless a Load from a callback of that
// transaction marked it first (its second report is then made all the
// same).
func (d *Doc) Load() {
	d.subdocsMu.Lock()
	parent := d.owner
	if parent == nil || d.item == nil || d.shouldLoad {
		d.shouldLoad = true
		d.subdocsMu.Unlock()
		return
	}
	// The goroutine's ID only where it decides: a report of an outside Load
	// is being committed, and this may be a callback of it.
	needID := d.requested && d.reporter != 0
	d.subdocsMu.Unlock()
	var me uint64
	if needID {
		me = goid()
	}
	parent.reportLoad(d, me)
}

// endReport ends the report runLateLoad committed for d: d is marked when
// it was made, or left for a later Load to report again when a callback
// of its transaction panicked.
func (d *Doc) endReport(made bool) {
	d.subdocsMu.Lock()
	d.reporter = 0
	if made {
		d.shouldLoad = true
	} else {
		d.requested = false
	}
	d.subdocsMu.Unlock()
}

// reportLoad has d, the parent, report sub loaded (see Doc.Load). me is
// the calling goroutine's ID when Load read it (0 otherwise). The check
// and the queuing are one critical section (d's followMu, then sub's
// subdocsMu), so a Load that finds sub requested also finds its entry.
func (d *Doc) reportLoad(sub *Doc, me uint64) {
	d.followMu.Lock()
	sub.subdocsMu.Lock()
	if sub.owner != d || sub.item == nil || sub.shouldLoad {
		// Detached or marked since Load looked: as Load's first case.
		sub.shouldLoad = true
		sub.subdocsMu.Unlock()
		d.followMu.Unlock()
		return
	}
	if sub.requested {
		switch {
		case me != 0 && me == sub.reporter && d.delivering != nil:
			// A callback of the commit of sub's own report (an outside
			// Load's): yjs's shouldLoad is still false there, so its load()
			// reports again, in a transaction after the ones already queued.
		case d.delivering != nil && d.takeLateLoad(sub):
			// Queued for the lock by a Load that found it held with no
			// transaction open: reported here, at this call, instead.
		default:
			// A report is on its way: once, however many goroutines Load.
			sub.subdocsMu.Unlock()
			d.followMu.Unlock()
			return
		}
	}
	sub.requested = true
	if t := d.bodyTxn; t != nil {
		t.subLoaded = addDoc(t.subLoaded, sub)
		sub.shouldLoad = true
		sub.subdocsMu.Unlock()
		d.followMu.Unlock()
		return
	}
	if d.delivering != nil {
		d.followUps = append(d.followUps, followUp{load: sub})
		sub.shouldLoad = true
		sub.subdocsMu.Unlock()
		d.followMu.Unlock()
		return
	}
	d.lateLoads = append(d.lateLoads, lateEntry{sub: sub, kind: lateLoad})
	sub.subdocsMu.Unlock()
	d.followMu.Unlock()
	if v, ok := d.drainLateLoads(); ok {
		panic(v)
	}
}

// takeLateLoad removes sub's Load from d's late queue and reports whether
// it was there. Called with followMu held.
func (d *Doc) takeLateLoad(sub *Doc) bool {
	for i, e := range d.lateLoads {
		if e.kind == lateLoad && e.sub == sub {
			d.lateLoads = slices.Delete(d.lateLoads, i, i+1)
			return true
		}
	}
	return false
}

// drainLateLoads runs, in order, the work that found the lock taken (Loads
// and destroys to report, one transaction each, and a destroy's finish),
// while it can take the lock without waiting: the goroutine that holds it
// drains them when it releases it. It returns the panic of the last
// callback that panicked.
func (d *Doc) drainLateLoads() (v any, ok bool) {
	for {
		// One goroutine runs a document's queue at a time, an entry until
		// its callbacks returned; the others leave the queue to it. The
		// runner holds a token, so a cleanup clears only its own claim.
		d.followMu.Lock()
		if d.lateDrainTok != 0 || len(d.lateLoads) == 0 {
			d.followMu.Unlock()
			return v, ok
		}
		d.lateDrainSeq++
		tok := d.lateDrainSeq
		d.lateDrainTok = tok
		d.followMu.Unlock()
		release := func() {
			d.followMu.Lock()
			if d.lateDrainTok == tok {
				d.lateDrainTok = 0
			}
			d.followMu.Unlock()
		}
		blocked := false
		func() {
			defer release()
			for {
				d.followMu.Lock()
				n := len(d.lateLoads)
				d.followMu.Unlock()
				if n == 0 {
					return
				}
				if testDrainHook != nil {
					testDrainHook()
				}
				if !d.mu.TryLock() {
					blocked = true
					return
				}
				d.followMu.Lock()
				if len(d.lateLoads) == 0 {
					// A Load during a commit took the entry since the
					// length was read (reportLoad): look again.
					d.followMu.Unlock()
					d.mu.Unlock()
					return
				}
				e := d.lateLoads[0]
				d.lateLoads[0] = lateEntry{}
				d.lateLoads = d.lateLoads[1:]
				d.followMu.Unlock()
				var pv any
				var pok bool
				returned := false
				func() {
					defer func() {
						if returned {
							return
						}
						// A panic from ygo itself in this entry (or a
						// Goexit): the entries after it still run, then it
						// goes on.
						r := recover()
						release()
						d.drainLateLoads()
						if r != nil {
							panic(r)
						}
						// nil: a runtime.Goexit, which goes on by itself.
					}()
					switch e.kind {
					case lateLoad:
						pv, pok = d.runLateLoad(e.sub)
					case lateDestroy, lateReport:
						pv, pok = d.runLateDestroy(e)
					case lateFinish:
						d.mu.Unlock()
						acc := &callbackPanics{}
						e.sub.finish(acc.run)
						pv, pok = acc.v, acc.ok
					}
					returned = true
				}()
				if pok {
					v, ok = pv, true
				}
			}
		}()
		if !blocked {
			// An entry queued while this drain was finishing found it
			// running and left it: look again.
			continue
		}
		// The holder drains when it releases the lock, unless it released
		// it before the claim above was dropped and found the queue
		// claimed: try once more now that it is not.
		if !d.mu.TryLock() {
			return v, ok
		}
		d.mu.Unlock()
	}
}

// runLateLoad reports sub loaded in a transaction of d, whose write lock
// the caller holds, and returns the panic of a callback of it. A panic
// from ygo itself (work queued under the lock) leaves sub unmarked and
// unrequested, so a later Load reports it, runs the Loads still queued,
// and goes on.
func (d *Doc) runLateLoad(sub *Doc) (v any, ok bool) {
	// Read before the transaction opens (goid never panics; 0 when it
	// cannot read the ID, which leaves a callback's Load deduplicated).
	me := goid()
	t := d.openLocked(func() {
		d.followMu.Lock()
		d.lateLoads = append([]lateEntry{{sub: sub, kind: lateLoad}}, d.lateLoads...)
		d.followMu.Unlock()
	})
	done := false
	defer func() {
		if !done {
			sub.endReport(false)
			d.drainLateLoads()
		}
	}()
	d.followMu.Lock()
	t.subLoaded = addDoc(t.subLoaded, sub)
	d.followMu.Unlock()
	// A Load on this goroutine while the commit runs is from one of its
	// callbacks: it reports again, as yjs's does (Doc.Load).
	sub.subdocsMu.Lock()
	sub.reporter = me
	sub.subdocsMu.Unlock()
	v, ok = t.commitHeld(false)
	done = true
	sub.endReport(!ok)
	return v, ok
}

// testDrainHook, set by tests only, runs in drainLateLoads between
// reading the queue's length and taking the lock.
var testDrainHook func()

// releaseDrain drains the late Loads after a lock release and raises a
// callback panic of theirs; for the release sites that return nothing.
func (d *Doc) releaseDrain() {
	if v, ok := d.drainLateLoads(); ok {
		panic(v)
	}
}
