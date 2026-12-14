package types

import (
	"sort"
	"sync"

	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/store"
)

func init() {
	// Bridge the doc -> types direction without an import cycle: doc
	// invokes this hook at Commit to dispatch shared-type events.
	doc.TypeEventHook = dispatchEvents
}

// KeyChange describes one map key's change within a transaction: the
// kind of change and the value the key held before it. Mirrors yjs's
// YMapEvent change entry ({ action, oldValue }).
type KeyChange struct {
	// Action is "add", "update", or "delete".
	Action string
	// OldValue is the value the key held before this transaction; nil
	// for an "add".
	OldValue any
}

// MapEvent is delivered to Map observers after a transaction that
// changed the map. Mirrors yjs YMapEvent.
type MapEvent struct {
	// Target is the map that changed.
	Target *Map
	// Path is the location of Target relative to the type whose
	// ObserveDeep callback is firing; empty for a shallow Observe and
	// for a deep observer on Target itself.
	Path []any
	// Keys maps each changed key to how it changed. Only keys whose
	// observable value actually changed appear (a key added and
	// removed in the same transaction is omitted, matching yjs).
	Keys map[string]KeyChange
}

// KeysChanged returns the set of keys that changed, for callers that
// only need the names.
func (e *MapEvent) KeysChanged() []string {
	out := make([]string, 0, len(e.Keys))
	for k := range e.Keys {
		out = append(out, k)
	}
	return out
}

// Observe registers fn to run after every transaction that changes
// this map, with a MapEvent describing the changed keys. Returns an
// unsubscribe function. Observers fire on local edits and on remote
// updates applied via ApplyUpdate.
//
// Mirrors yjs ymap.observe. The callback runs while the doc write
// lock is held; it must not start a new transaction on the same doc,
// and must not edit through the transaction being committed: the
// commit's events are built when first given out, so a later one may
// show such an edit.
func (m *Map) Observe(fn func(*MapEvent)) func() {
	adapter := func(ev any) {
		if e, ok := ev.(*MapEvent); ok {
			fn(e)
		}
	}
	return m.branch.AddObserver(adapter)
}

// ObserveDeep registers fn to run after any transaction that changes
// this map OR any shared type nested under it, with the list of events
// (each carrying its Path relative to this map). Returns an
// unsubscribe function. Mirrors yjs ymap.observeDeep.
// The callback runs under the same rules as Observe.
func (m *Map) ObserveDeep(fn func([]any)) func() {
	return observeDeep(m.branch, fn)
}

// dispatchEvents is installed as doc.TypeEventHook. It fires observers the
// way yjs cleanupTransactions does: types in the order they were first
// changed, deleted types skipped, then every deep observer once per
// transaction with all the events under it.
//
// Routing is by which kind of change was recorded (keyed vs positional),
// which is reliable even for root branches whose TypeRef defaults to zero.
func dispatchEvents(t *doc.TransactionMut) {
	// Events per type, for the type itself and each of its ancestors, in
	// the order the types were first reached: yjs changedParentTypes. An
	// event is recorded here before its shallow observers run, as yjs
	// callTypeObservers does. An event is built the first time an
	// observer is given it, and not at all when nobody observes its type
	// or an ancestor deeply, as yjs computes an event's delta only when
	// it is read: building a text's delta walks the whole text. A
	// callback cannot open a write transaction while the commit holds the
	// lock, and editing through the committing transaction is not
	// supported (Observe), so an event built later is the event built
	// now.
	var parents []*block.Branch
	under := map[*block.Branch][]func() any{}

	for _, br := range t.ChangedTypes() {
		// A type deleted later in this transaction fires nothing.
		if br.Item != nil && br.Item.IsDeleted() {
			continue
		}
		// yjs AbstractType._callObserver empties the search markers of
		// each type a remote transaction changed, at its turn, before its
		// observers run, whether or not it has any; the items keep their
		// marker flags.
		if !t.Local {
			br.TextMarkers.Clear()
		}
		var build func() any
		if isXmlNodeBranch(br) {
			// An element or fragment gets one event for its children and
			// attributes, as yjs YXmlFragment._callObserver builds a
			// YXmlEvent from all the transaction's changed subs.
			keys, positional := t.ChangedKeys(br), t.PositionalChanged(br)
			if len(keys) > 0 || positional {
				build = func() any { return newXmlEvent(t, br, keys, positional) }
			}
		} else if keys := t.ChangedKeys(br); len(keys) > 0 {
			// A text with changed attributes gets a text event too, as
			// yjs YText._callObserver always builds a YTextEvent.
			if isTextBranch(br) {
				build = func() any { return newTextEvent(t, br, keys) }
			} else {
				build = func() any { return buildMapEvent(t, br, keys) }
			}
		} else if t.PositionalChanged(br) {
			// Positional change: Text (tagged TypeRefText by NewText) or
			// XmlText, whose Observe takes a TextEvent too, vs Array (the
			// default). Root branches otherwise share TypeRef
			// zero, so we cannot rely on it for arrays; the Text tag is the
			// one reliable discriminator.
			if isTextBranch(br) {
				build = func() any { return newTextEvent(t, br, nil) }
			} else {
				build = func() any { return &ArrayEvent{Target: &Array{branch: br}, Delta: buildPositionalDelta(t, br)} }
			}
		}
		if build == nil {
			if !t.Local && br.FormattedText {
				t.RequestFormatCleanup()
			}
			continue
		}
		var ev any
		get := func() any {
			if ev == nil {
				ev = build()
			}
			return ev
		}
		for anc := br; anc != nil; anc = ancestorBranch(anc) {
			if _, seen := under[anc]; !seen {
				parents = append(parents, anc)
			}
			under[anc] = append(under[anc], get)
		}
		// Every type's observers run even when another type's panicked,
		// as yjs calls each changed type's in its own callAll slot; a
		// formatted text asks for the cleanup only once its own observers
		// returned.
		returned := false
		doc.RunCallback(t, func() {
			br.CallObserversWith(get)
			returned = true
		})
		if returned && !t.Local && br.FormattedText {
			t.RequestFormatCleanup()
		}
	}

	// Deep observers run after every shallow one, each once, with the
	// events of its own type and everything under it: shallower paths
	// first, events of the same depth in the order they were recorded.
	// Each type gets its own copy of an event with the path relative to
	// that type, so a callback that keeps an event keeps the path it was
	// given (yjs shares one event object and moves its path, #768).
	// Which types get a deep call is settled before the first deep callback
	// runs, as yjs queues them: a type that had no deep observer at that
	// point gets no deep call in this transaction, even if a deep callback
	// registers one on it.
	var deepTargets []*block.Branch
	for _, anc := range parents {
		if hasDeepObserver(anc) && (anc.Item == nil || !anc.Item.IsDeleted()) {
			deepTargets = append(deepTargets, anc)
		}
	}
	for _, anc := range deepTargets {
		type pathed struct {
			ev    any
			depth int
		}
		batch := make([]pathed, 0, len(under[anc]))
		for _, get := range under[anc] {
			ev := get()
			target := eventBranch(ev)
			if target == nil || (target.Item != nil && target.Item.IsDeleted()) {
				continue
			}
			path, ok := pathBetween(anc, target)
			if !ok {
				continue
			}
			batch = append(batch, pathed{ev: withPath(ev, path), depth: len(path)})
		}
		sort.SliceStable(batch, func(i, j int) bool { return batch[i].depth < batch[j].depth })
		events := make([]any, len(batch))
		for i, p := range batch {
			events[i] = p.ev
		}
		// Each deep-observed type in its own slot, as yjs queues one
		// function per type: a panic in one does not stop the next.
		doc.RunCallback(t, func() { anc.CallDeepObservers(events) })
	}
}

// hasDeepObserver reports whether br has a deep observer now.
func hasDeepObserver(br *block.Branch) bool {
	return br.HasDeepObservers()
}

// eventBranch returns the branch an event is about.
func eventBranch(ev any) *block.Branch {
	switch e := ev.(type) {
	case *MapEvent:
		return e.Target.branch
	case *ArrayEvent:
		return e.Target.branch
	case *TextEvent:
		return e.Target.branch
	case *XmlEvent:
		switch x := e.Target.(type) {
		case *XmlElement:
			return x.branch
		case *XmlFragment:
			return x.branch
		}
	}
	return nil
}

// ancestorBranch returns the branch that directly contains br (the
// parent of br's owning item), or nil if br is a root.
func ancestorBranch(br *block.Branch) *block.Branch {
	if br == nil || br.Item == nil {
		return nil
	}
	return br.Item.Parent.Branch
}

// pathBetween returns the path of segments (map keys and array
// indices) from ancestor down to target, or ok=false when target is
// not nested under ancestor.
func pathBetween(ancestor, target *block.Branch) ([]any, bool) {
	var segs []any
	cur := target
	for cur != ancestor {
		item := cur.Item
		if item == nil {
			return nil, false // reached a root without hitting ancestor
		}
		if item.ParentSub != nil {
			segs = append(segs, *item.ParentSub)
		} else {
			segs = append(segs, itemIndex(item))
		}
		cur = item.Parent.Branch
		if cur == nil {
			return nil, false
		}
	}
	// segs is target..ancestor; reverse to ancestor..target.
	for i, j := 0, len(segs)-1; i < j; i, j = i+1, j-1 {
		segs[i], segs[j] = segs[j], segs[i]
	}
	return segs, true
}

// itemIndex returns the positional index of item within its parent's
// live element sequence (the path segment for an array-nested type).
func itemIndex(item *block.Item) int {
	idx := 0
	parent := item.Parent.Branch
	if parent == nil {
		return 0
	}
	for it := parent.Start; it != nil && it != item; it = it.Right {
		if !it.IsDeleted() && it.IsCountable() {
			idx += int(it.Len)
		}
	}
	return idx
}

// withPath returns a copy of ev carrying path, the location of its target
// relative to the deep observer it is delivered to.
func withPath(ev any, path []any) any {
	switch e := ev.(type) {
	case *MapEvent:
		c := *e
		c.Path = path
		return &c
	case *ArrayEvent:
		c := *e
		c.Path = path
		return &c
	case *TextEvent:
		c := *e
		c.Path = path
		return &c
	case *XmlEvent:
		c := *e
		c.Path = path
		return &c
	}
	return ev
}

// adds reports whether item was created during this transaction (the
// y-protocols adds() predicate: clock >= beforeState).
func adds(t *doc.TransactionMut, it *block.Item) bool {
	if it == nil {
		return false
	}
	added := it.ID.Clock >= doc.BeforeSnap(t).Get(it.ID.Client)
	if store.Verify {
		verifyAdds(t, it, added)
	}
	return added
}

// deletes reports whether item was tombstoned during this transaction.
func deletes(t *doc.TransactionMut, it *block.Item) bool {
	return it != nil && t.DeletedThisTxn(it.ID)
}

// contentValues returns each element value of an item's content, the
// equivalent of yjs item.content.getContent(). A multi-value
// ContentAny item (a packed range insert) yields all its values; other
// content kinds yield a single value.
func contentValues(c block.Content) []any {
	if c.Kind == block.KindAny {
		return append([]any(nil), c.Anys...)
	}
	return []any{extractValue(c)}
}

// buildMapEvent builds a MapEvent for a changed map branch following
// yjs YMapEvent.keys semantics. The caller fires it to observers.
func buildMapEvent(t *doc.TransactionMut, br *block.Branch, changed map[string]struct{}) *MapEvent {
	adds := func(it *block.Item) bool { return adds(t, it) }
	deletes := func(it *block.Item) bool {
		return it != nil && t.DeletedThisTxn(it.ID)
	}

	keys := make(map[string]KeyChange, len(changed))
	for key := range changed {
		item := br.Map[key] // current winner (may be deleted)
		if item == nil {
			continue
		}
		var change KeyChange
		var skip bool
		if adds(item) {
			prev := item.Left
			for prev != nil && adds(prev) {
				prev = prev.Left
			}
			if deletes(item) {
				if prev != nil && deletes(prev) {
					change = KeyChange{Action: "delete", OldValue: extractValue(prev.Content)}
				} else {
					skip = true // added and removed this txn: net no-op
				}
			} else {
				if prev != nil && deletes(prev) {
					change = KeyChange{Action: "update", OldValue: extractValue(prev.Content)}
				} else {
					change = KeyChange{Action: "add"}
				}
			}
		} else {
			if deletes(item) {
				change = KeyChange{Action: "delete", OldValue: extractValue(item.Content)}
			} else {
				skip = true // no observable change
			}
		}
		if !skip {
			keys[key] = change
		}
	}
	// Return even when keys ends up empty (e.g. a key added and removed
	// in the same transaction nets to no-op): yjs still delivers the
	// event, with an empty changes.keys, because the type was touched.
	return &MapEvent{Target: &Map{branch: br}, Keys: keys}
}

// ArrayDeltaOp is one operation of an array change delta. Exactly one
// of the three is set: Insert (the inserted values), Delete (a count
// of removed elements), or Retain (a count of unchanged elements). The
// text DeltaOp (text_format.go) is the string-valued analogue for Text.
type ArrayDeltaOp struct {
	Insert []any
	Delete int
	Retain int
}

// ArrayEvent is delivered to Array observers (Array.Observe) after a
// transaction that changed the array. Delta is the Quill-style change
// description. Mirrors yjs YArrayEvent.
type ArrayEvent struct {
	Target *Array
	// Path locates Target relative to the ObserveDeep type firing;
	// empty for shallow Observe.
	Path  []any
	Delta []ArrayDeltaOp
}

// Observe registers fn to run after every transaction that changes
// this array, with an ArrayEvent carrying the change delta. Returns an
// unsubscribe function. Fires on local edits and remote updates.
//
// Mirrors yjs yarray.observe. The callback runs while the doc write
// lock is held; it must not start a new transaction on the same doc,
// and must not edit through the transaction being committed: the
// commit's events are built when first given out, so a later one may
// show such an edit.
func (a *Array) Observe(fn func(*ArrayEvent)) func() {
	adapter := func(ev any) {
		if e, ok := ev.(*ArrayEvent); ok {
			fn(e)
		}
	}
	return a.branch.AddObserver(adapter)
}

// op kinds for the delta builder.
const (
	opNone = iota
	opInsert
	opDelete
	opRetain
)

// buildPositionalDelta walks a branch's positional item list and
// builds the array change delta following yjs YEvent.changes: items
// deleted this transaction (and not also added) become delete ops,
// items added this transaction become insert ops, surviving
// pre-existing items become retain ops. A trailing retain is dropped
// (a delta ending in retain is meaningless).
func buildPositionalDelta(t *doc.TransactionMut, br *block.Branch) []ArrayDeltaOp {
	var delta []ArrayDeltaOp
	var cur ArrayDeltaOp
	kind := opNone
	pack := func() {
		if kind != opNone {
			delta = append(delta, cur)
			cur = ArrayDeltaOp{}
			kind = opNone
		}
	}
	for it := br.Start; it != nil; it = it.Right {
		switch {
		case it.IsDeleted():
			if deletes(t, it) && !adds(t, it) {
				if kind != opDelete {
					pack()
					kind = opDelete
				}
				cur.Delete += int(it.Len)
			}
		case adds(t, it):
			if kind != opInsert {
				pack()
				cur = ArrayDeltaOp{Insert: []any{}}
				kind = opInsert
			}
			cur.Insert = append(cur.Insert, contentValues(it.Content)...)
		default:
			if kind != opRetain {
				pack()
				kind = opRetain
			}
			cur.Retain += int(it.Len)
		}
	}
	// Drop a trailing retain; pack any trailing insert/delete.
	if kind != opNone && kind != opRetain {
		pack()
	}
	return delta
}

// ObserveDeep registers fn to run after any transaction that changes
// this array OR any shared type nested under it, with the list of
// events (each carrying its Path relative to this array). Returns an
// unsubscribe function. Mirrors yjs yarray.observeDeep.
// The callback runs under the same rules as Observe.
func (a *Array) ObserveDeep(fn func([]any)) func() {
	return observeDeep(a.branch, fn)
}

// TextEvent is delivered to Text observers (Text.Observe) after a
// transaction that changed the text. Delta is the Quill-style,
// formatting-aware change description (the same DeltaOp shape ToDelta
// produces). Mirrors yjs YTextEvent.
//
// Delta is computed when the event is first given out and changes
// nothing. yjs's event.delta getter also deletes the format markers it
// finds redundant (one added equal to the attribute in effect, or an
// older one equal to the attribute an added one sets), in a transaction
// of its own; ReadDelta is that getter. A receiver that never reads
// event.delta in yjs ends as one that reads only Delta here.
type TextEvent struct {
	Target *Text
	// Path locates Target relative to the ObserveDeep type firing;
	// empty for shallow Observe.
	Path  []any
	Delta []DeltaOp
	// Keys maps each attribute of the text changed by the transaction
	// (yjs YText.setAttribute, an XmlText's attributes) to how it changed,
	// as MapEvent.Keys does; nil when none changed.
	Keys map[string]KeyChange

	// read is shared by the copies of the event given to deep observers,
	// as yjs gives them one event object and caches its delta on it.
	read *textRead
}

// textRead is a TextEvent's ReadDelta state.
type textRead struct {
	once sync.Once
	txn  *doc.TransactionMut
	br   *block.Branch
	ops  []DeltaOp
}

// ReadDelta returns the event's delta as yjs's event.delta getter does,
// computed on the first call (by this event or a copy of it given to
// another observer) and the same on every later call.
//
// A first call during the commit that delivered the event, from its
// observers or those of the transactions that commit runs after it,
// opens a local transaction with Origin nil, as the getter's transact
// does, which deletes the format markers the walk finds redundant: a
// marker the transaction added whose value is the attribute already in
// effect, and an older marker whose value is the attribute an added one
// set. That transaction is committed after the delivering one (its update
// and events come after), and opened whether or not it deletes anything.
//
// Delta is the delta when the event was first given out; ReadDelta's is
// computed at its first call, as yjs's getter's is, so it sees what
// changed the text in between: the deletions of another event's first
// read, a transaction run after this one (the format cleanup's). Read
// before anything changed the text since the event was given out, they
// are the same. After that commit ReadDelta deletes nothing
// and returns Delta: yjs would open a transaction of its own then.
//
// Call it from the goroutine running the commit (an observer or handler
// of the commit, or of a transaction it runs after it). From another
// goroutine while the commit runs it races with the commit, as any use
// of the document there does; after the commit it is safe.
func (e *TextEvent) ReadDelta() []DeltaOp {
	r := e.read
	if r == nil {
		return e.Delta
	}
	r.once.Do(func() {
		f := (*doc.TransactionMut)(nil)
		if doc.Delivering(r.txn) {
			f = doc.OpenFollowUp(r.txn)
		}
		if f == nil {
			r.ops = e.Delta
			return
		}
		r.ops = buildTextDeltaWith(r.txn, r.br, f)
	})
	return r.ops
}

// Observe registers fn to run after every transaction that changes
// this text, with a TextEvent carrying the formatting-aware change
// delta. Returns an unsubscribe function. Fires on local edits and
// remote updates.
//
// Mirrors yjs ytext.observe. The callback runs while the doc write
// lock is held; it must not start a new transaction on the same doc,
// and must not edit through the transaction being committed: the
// commit's events are built when first given out, so a later one may
// show such an edit.
func (t *Text) Observe(fn func(*TextEvent)) func() {
	adapter := func(ev any) {
		if e, ok := ev.(*TextEvent); ok {
			fn(e)
		}
	}
	return t.branch.AddObserver(adapter)
}

// observeDeep registers a deep observer on a branch and returns an
// unsubscribe. Shared by every type's ObserveDeep.
func observeDeep(br *block.Branch, fn func([]any)) func() {
	return br.AddDeepObserver(fn)
}

// isTextBranch reports whether br is a Text or an XmlText (tagged by
// NewText / the XmlText constructors and the content type).
func isTextBranch(br *block.Branch) bool {
	return br.TypeRef == block.TypeRefText || br.TypeRef == block.TypeRefXmlText
}

// newTextEvent builds the TextEvent for br in t, with the attributes in
// keys when some changed.
func newTextEvent(t *doc.TransactionMut, br *block.Branch, keys map[string]struct{}) *TextEvent {
	e := &TextEvent{Target: &Text{branch: br}, Delta: buildTextDelta(t, br), read: &textRead{txn: t, br: br}}
	if len(keys) > 0 {
		e.Keys = buildMapEvent(t, br, keys).Keys
	}
	return e
}

// buildTextDelta is buildTextDeltaWith without deleting: the walk steps
// over the markers yjs's getter deletes as if they were deleted, so the
// delta is the getter's.
func buildTextDelta(txn *doc.TransactionMut, br *block.Branch) []DeltaOp {
	return buildTextDeltaWith(txn, br, nil)
}

// buildTextDeltaWith is a faithful port of yjs YTextEvent.delta: it walks
// the text's items tracking the formatting active at the cursor
// (currentAttrs), and emits insert (string or embed) / delete / retain
// ops, where retain ops carry the attribute changes a format marker
// introduced. Trailing retains without attribute changes are dropped.
// The getter deletes, in its own transaction, an added marker whose value
// is the attribute in effect and an older one whose value is the
// attribute an added one set; del is that transaction, or nil to step
// over those markers without deleting them.
func buildTextDeltaWith(txn *doc.TransactionMut, br *block.Branch, del *doc.TransactionMut) []DeltaOp {
	var delta []DeltaOp
	currentAttrs := Attrs{}
	oldAttrs := Attrs{}
	attributes := Attrs{} // retain-op attribute diff
	action := ""          // "insert" | "delete" | "retain" | ""
	insertStr := ""
	var insertEmbed any
	insertIsEmbed := false
	var retain, deleteLen uint64

	addOp := func() {
		if action == "" {
			return
		}
		switch action {
		case "delete":
			if deleteLen > 0 {
				delta = append(delta, DeltaOp{Delete: deleteLen})
			}
			deleteLen = 0
		case "insert":
			if insertIsEmbed {
				delta = append(delta, DeltaOp{Embed: insertEmbed, Attributes: nonNullAttrs(currentAttrs)})
			} else if insertStr != "" {
				delta = append(delta, DeltaOp{Insert: insertStr, Attributes: nonNullAttrs(currentAttrs)})
			}
			insertStr = ""
			insertEmbed = nil
			insertIsEmbed = false
		case "retain":
			if retain > 0 {
				op := DeltaOp{Retain: retain}
				if len(attributes) > 0 {
					op.Attributes = copyAttrs(attributes)
				}
				delta = append(delta, op)
			}
			retain = 0
		}
		action = ""
	}

	for it := br.Start; it != nil; it = it.Right {
		switch it.Content.Kind {
		case block.KindEmbed, block.KindType, block.KindDoc:
			if adds(txn, it) {
				if !deletes(txn, it) {
					addOp()
					action = "insert"
					insertIsEmbed = true
					insertEmbed = contentValues(it.Content)[0]
					addOp()
				}
			} else if deletes(txn, it) {
				if action != "delete" {
					addOp()
					action = "delete"
				}
				deleteLen++
			} else if !it.IsDeleted() {
				if action != "retain" {
					addOp()
					action = "retain"
				}
				retain++
			}
		case block.KindString:
			if adds(txn, it) {
				if !deletes(txn, it) {
					if action != "insert" {
						addOp()
						action = "insert"
					}
					insertStr += it.Content.Str
				}
			} else if deletes(txn, it) {
				if action != "delete" {
					addOp()
					action = "delete"
				}
				deleteLen += it.Len
			} else if !it.IsDeleted() {
				if action != "retain" {
					addOp()
					action = "retain"
				}
				retain += it.Len
			}
		case block.KindFormat:
			key := it.Content.FormatKey
			var value any
			if len(it.Content.Anys) > 0 {
				value = it.Content.Anys[0]
			}
			// redundant: yjs's getter deletes the marker here, so the rest
			// of the walk sees it deleted.
			redundant := false
			if adds(txn, it) {
				if !deletes(txn, it) {
					if !attrValuesEqual(orNull(currentAttrs[key]), value) {
						if action == "retain" {
							addOp()
						}
						if attrValuesEqual(value, orNull(oldAttrs[key])) {
							delete(attributes, key)
						} else {
							attributes[key] = value
						}
					} else if value != nil {
						redundant = true
					}
				}
			} else if deletes(txn, it) {
				oldAttrs[key] = value
				if cur := orNull(currentAttrs[key]); !attrValuesEqual(cur, value) {
					if action == "retain" {
						addOp()
					}
					attributes[key] = cur
				}
			} else if !it.IsDeleted() {
				oldAttrs[key] = value
				if attr, ok := attributes[key]; ok && !isUndefined(attr) {
					if !attrValuesEqual(attr, value) {
						if action == "retain" {
							addOp()
						}
						if value == nil {
							delete(attributes, key)
						} else {
							attributes[key] = value
						}
					} else if attr != nil {
						redundant = true
					}
				}
			}
			if redundant && del != nil {
				del.Delete(it)
			}
			if !it.IsDeleted() && !redundant {
				if action == "insert" {
					addOp()
				}
				updateCurrentAttrs(currentAttrs, key, value)
			}
		}
	}
	addOp()
	// Drop trailing retains that carry no attribute change.
	for len(delta) > 0 {
		last := delta[len(delta)-1]
		if last.Retain > 0 && last.Insert == "" && last.Embed == nil && last.Delete == 0 && len(last.Attributes) == 0 {
			delta = delta[:len(delta)-1]
		} else {
			break
		}
	}
	return delta
}

// nonNullAttrs copies attrs, dropping keys whose value is nil (a nil
// value in currentAttributes means the attribute is cleared, which an
// insert op should not carry). Returns nil for an empty result.
func nonNullAttrs(attrs Attrs) Attrs {
	var out Attrs
	for k, v := range attrs {
		if v != nil {
			if out == nil {
				out = Attrs{}
			}
			out[k] = v
		}
	}
	return out
}
