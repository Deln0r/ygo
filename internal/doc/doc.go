// Package doc owns the Doc and Transaction types — the document
// container plus its mutation-lifecycle wrapper.
//
// A Doc is the smallest self-contained CRDT replica: it holds a
// client identifier, a block store of every Item this replica has
// produced or received, and a single RWMutex that gates concurrent
// access. Mutations occur inside a Transaction (write) or are
// observed inside a Transaction (read).
//
// See docs/yrs-port-notes/transaction.md for the per-method contract
// and the commit lifecycle yrs runs at TransactionMut.Commit; the
// lifecycle ygo runs is listed on Commit.
package doc

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/store"
)

// MaxClientID is 2^53-1, the JavaScript safe-integer range: the largest
// client ID a JavaScript peer reads exactly. Generated IDs are smaller:
// NewDoc draws them from [1, 2^32-1], as yjs 13 and 14 draw a uint32, or
// from [1, 2^ClientIDBits-1]. An explicit Options.ClientID is not checked
// against it.
const MaxClientID uint64 = (1 << 53) - 1

// Options bundles per-Doc settings. The zero value (Options{}) gives
// the safe defaults that JS Yjs and yrs use: GC enabled, random
// ClientID. Fields are inverted from their natural English where
// needed so that Go's zero-value default matches the recommended
// configuration.
type Options struct {
	// DisableGC turns OFF garbage collection of fully-observed
	// deleted items at transaction commit. Default (false) means GC
	// is enabled, matching JS Yjs and yrs. Set to true only if you
	// intend to use snapshots; otherwise GC may drop content the
	// snapshot needs to materialize.
	DisableGC bool

	// ClientID overrides the random client identifier. When zero
	// (the default), NewDocWithOptions generates one via crypto/rand.
	// Pass a fixed value only for deterministic tests. A fixed ID is
	// replaced like a random one when an update advances it (see
	// Doc.ClientID), loading the document's own history included.
	ClientID uint64

	// ClientIDBits is the width of the random client IDs the document
	// draws: when ClientID is zero, and every time a commit finds the
	// document's ID in use by another writer. Zero means 32, as yjs
	// draws a uint32; 32 to 53 are accepted, 53 as yrs draws
	// (ClientID::random) and the most a JavaScript peer reads exactly.
	// Update bytes list clients from the highest ID down, so a wider ID
	// sorts first. Subdocuments the document creates or receives draw
	// with the same width. NewDocWithOptions panics on any other value.
	ClientIDBits int

	// GUID is the document's stable string identity. Subdocuments are
	// referenced by GUID on the wire. When empty (the default), a
	// random GUID is generated. Two Docs sharing a GUID are treated as
	// the same logical (sub)document.
	GUID string

	// AutoLoad is yjs's autoLoad: a reference to this document, once it
	// is a subdocument, asks every peer that receives it to load it.
	AutoLoad bool

	// Meta is yjs's meta: any lib0-encodable value written in the
	// reference to this document, which every peer's handle reads back
	// (Doc.Meta). nil is yjs's null and is not written.
	// NewDocWithOptions panics with ErrUnsupportedValue for a value lib0
	// cannot encode.
	Meta any

	// CollectionID is yjs's collectionid, for providers that group
	// documents. "" means none (yjs null): a subdocument without one takes
	// its parent's when its reference is added. It is not written in the
	// reference.
	CollectionID string

	// DeferLoad is yjs's shouldLoad: false. A document is otherwise
	// marked to load (Doc.ShouldLoad) from the start, as a new yjs Doc
	// is, so inserting it as a subdocument reports it loaded; with
	// DeferLoad that waits for Doc.Load.
	DeferLoad bool
}

// Doc is a single CRDT replica. Construct with NewDoc.
//
// Doc is safe for concurrent access through ReadTxn / WriteTxn — those
// methods acquire the internal RWMutex appropriately. Direct field
// access from outside the doc package is not safe.
type Doc struct {
	// clientID is read outside the doc lock (Doc.ClientID) and written by
	// a commit that finds the ID in use elsewhere.
	clientID atomic.Uint64
	// clientIDBits is the width of the random IDs it draws (32..53).
	clientIDBits int
	// followUps is what the running Commit has yet to run, in the order it
	// was queued (OpenFollowUp, and a Load called while it delivers), under
	// the write lock and followMu.
	followUps    []followUp
	followMu     sync.Mutex
	guid         string
	store        *store.BlockStore
	gc           bool
	mu           sync.RWMutex
	rootBranches map[string]*block.Branch

	// subdocsMu guards the subdocument state below: the registry of this
	// document's subdocuments (subdocList, subdocCache) and this
	// document's own state as a subdocument (shouldLoad, requested,
	// owner, item, destroyed, collection). It is not the doc lock, which a
	// transaction holds while it integrates a reference. Lock order:
	// a parent's mu, then a handle's subdocsMu; a parent's followMu, then a
	// handle's subdocsMu (a Load's report); a parent's followMu is never
	// taken while a handle's subdocsMu is held.
	subdocsMu sync.Mutex
	// subdocList holds the handles of the subdocuments referenced from
	// this document, in the order yjs's doc.subdocs Set gets them (added
	// at the end of the transaction that integrated the reference,
	// removed at the end of the one that deleted it).
	subdocList []*Doc
	// subdocCache holds the handles Subdoc made for GUIDs no reference
	// held at the time; they are never attached.
	subdocCache map[string]*Doc

	// shouldLoad is yjs's shouldLoad: true for a document made by
	// NewDocWithOptions without DeferLoad, and for a subdocument handle
	// when its reference asks for autoLoad or someone called Load.
	shouldLoad bool
	// requested is set when a Load queued this subdocument's report with
	// its parent (with the parent's followMu held, as the entry was
	// queued), so concurrent Loads report it once.
	requested bool
	// reporter is the ID of the goroutine committing this subdocument's
	// report for a Load made outside the parent's transactions (runLateLoad),
	// while it does (0: none). A Load on that goroutine, from a callback of
	// that commit, reports again, as yjs's does before its shouldLoad is
	// set; a Load on any other goroutine is deduplicated.
	reporter uint64
	// autoLoad, meta and metaOrder are the subdocument options written in
	// a reference to this document (yjs autoLoad and meta).
	autoLoad  bool
	meta      any
	metaOrder *block.KeyOrder
	// collection is yjs's collectionid as written (a string from
	// Options.CollectionID, any value from a peer's reference);
	// hasCollection is false for null.
	collection    any
	hasCollection bool
	// owner and item are the parent document and the reference item this
	// handle is attached to (yjs doc._item); nil when the handle is not a
	// subdocument or was destroyed.
	owner *Doc
	item  *block.Item
	// ref is the reference item the handle was last attached to, kept when
	// it is detached: a cascade that copied the registry before the handle
	// was replaced finds the reference's current handle through it.
	ref *block.Item
	// destroyed is set when the reference was removed and its handle
	// destroyed (yjs doc.isDestroyed).
	destroyed bool
	// listenerDrops counts the destroys that dropped the document's
	// listeners (ListenerDrops).
	listenerDrops atomic.Uint64

	// Load state, guarded by followMu: the write transaction whose body
	// is open (bodyTxn), the transaction whose commit is delivering
	// (delivering; a Load then queues its report in followUps), and the
	// work waiting for the lock (lateLoads): Loads of subdocuments to
	// report, destroys of subdocuments to report, and the finish of this
	// document's own destroy, in order.
	bodyTxn    *TransactionMut
	delivering *TransactionMut
	lateLoads  []lateEntry
	// lateDrainTok is the token of the goroutine running lateLoads (0:
	// none); lateDrainSeq numbers the tokens.
	lateDrainTok uint64
	lateDrainSeq uint64

	// destroyMu serializes direct Destroy calls on this document.
	destroyMu sync.Mutex

	// pendingState is an opaque pointer the encoding layer uses to
	// store a *encoding.Pending value (queued blocks and delete-set
	// entries awaiting unresolved dependencies). We keep the type
	// any here so the doc package does not import encoding —
	// encoding already imports doc, so the reverse direction would
	// be a cycle. Read and written under the same write lock that
	// guards the store (see PendingState / SetPendingState on
	// TransactionMut).
	pendingState any

	// orders shares the key orders of the document's contents across
	// updates (block.OrderSet); used under the write lock.
	orders block.OrderSet

	// handlersMu guards the handler lists below, which Commit runs in
	// registration order before the write lock is released. It is not
	// the doc lock: Commit calls the handlers with the doc lock held,
	// and a handler may register or unsubscribe one, itself included,
	// or close an UndoManager, from inside the call. Commit runs a
	// snapshot taken under handlersMu.
	handlersMu sync.Mutex

	// afterTxnHandlers fire at the end of TransactionMut.Commit, after
	// the write-lock state is finalised. UndoManager and any other
	// observer (logging, sync provider broadcast, etc.) subscribe via
	// OnAfterTransaction.
	afterTxnHandlers []*registeredAfterTxn

	// updateHandlers / updateV2Handlers receive each committed
	// transaction's update (OnUpdate / OnUpdateV2).
	updateHandlers   []*registeredUpdate
	updateV2Handlers []*registeredUpdate

	// subdocsHandlers fire last in Commit, after the update handlers, as
	// yjs emits 'subdocs' after GC and 'update' (OnSubdocs).
	subdocsHandlers []*registeredSubdocs
	// destroyHandlers run when the document is destroyed (OnDestroy).
	destroyHandlers []*registeredDestroy

	// queued holds one-shot functions the next Commit runs before its
	// next after-transaction handler or its garbage collection
	// (QueueUnderLock).
	queued []func(*TransactionMut)
}

// registeredAfterTxn wraps a handler so each registration has a
// stable identity for unsubscribe. Function values are not directly
// comparable in Go; comparing pointers to the wrapper sidesteps that.
type registeredAfterTxn struct {
	fn AfterTransactionHandler
}

// AfterTransactionHandler is invoked once per committed write
// transaction, after the change-tracking state on TransactionMut has
// been finalised. The handler runs with the doc's write lock still
// held; it must not acquire ReadTxn or WriteTxn on the same doc.
// Heavy or blocking work should be dispatched to a goroutine.
type AfterTransactionHandler func(*TransactionMut)

// OnAfterTransaction registers fn to fire at the end of every future
// TransactionMut.Commit. Returns an unsubscribe function that removes
// the handler; calling it more than once is a no-op.
//
// Registration order is preserved; handlers fire in registration
// order. A handler may register or unsubscribe handlers, itself
// included, or close an UndoManager, from inside the call; the change
// applies from the next transaction. A handler that panics does not stop
// the others: every handler, the rest of the commit and its follow-ups
// run, the lock is released, and Commit then re-raises the panic (the
// last one, if several). yjs stops at the first throwing listener of a
// document event; ygo goes on so that an UndoManager or a sync client
// registered after a failing handler still sees the transaction.
func (d *Doc) OnAfterTransaction(fn AfterTransactionHandler) func() {
	h := &registeredAfterTxn{fn: fn}
	d.handlersMu.Lock()
	d.afterTxnHandlers = append(d.afterTxnHandlers, h)
	d.handlersMu.Unlock()
	return func() {
		d.handlersMu.Lock()
		defer d.handlersMu.Unlock()
		for i, r := range d.afterTxnHandlers {
			if r == h {
				d.afterTxnHandlers = append(d.afterTxnHandlers[:i], d.afterTxnHandlers[i+1:]...)
				return
			}
		}
	}
}

// fireAfterTransactionHandlers runs every registered handler with
// the given mut. Called from TransactionMut.Commit while holding the
// write lock. Snapshot the slice first so a handler that calls
// OnAfterTransaction (registers a new observer) does not see itself
// added mid-iteration.
func (d *Doc) fireAfterTransactionHandlers(mut *TransactionMut) {
	d.handlersMu.Lock()
	handlers := make([]*registeredAfterTxn, len(d.afterTxnHandlers))
	copy(handlers, d.afterTxnHandlers)
	d.handlersMu.Unlock()
	for _, h := range handlers {
		// Work queued before this handler (QueueUnderLock), from outside
		// the commit or from an earlier handler, runs first, as if it had
		// run when it was queued.
		d.runQueued(mut)
		RunCallback(mut, func() { h.fn(mut) })
	}
}

// UpdateHandler receives one committed transaction as an update and the
// transaction's Origin. The bytes are shared by every handler of that
// transaction; do not modify them.
type UpdateHandler func(update []byte, origin any)

// registeredUpdate gives each update registration a stable identity for
// unsubscribe, as registeredAfterTxn does.
type registeredUpdate struct {
	fn UpdateHandler
}

// UpdateEncoder encodes a committed transaction as the update yjs emits
// for it ('update' when v2 is false, 'updateV2' when true), or returns
// nil when the transaction changed nothing. The encoding package
// installs it in an init: doc cannot import encoding, which imports
// doc. Every package that exposes OnUpdate imports encoding.
var UpdateEncoder func(t *TransactionMut, v2 bool) []byte

// OnUpdate registers fn to receive, after every write transaction that
// changed the document, a V1 update holding exactly that transaction's
// changes, and the transaction's Origin. It is the yjs
// doc.on('update') event: structs created from the transaction's start
// state on (the first of each client cut at that clock) and the delete
// set of what the transaction deleted, byte for byte as yjs writes them
// (checked by the update-event fixtures; none diverges since 1.48.0)
// apart from the Any values ygo writes differently (objects built in Go
// with several keys, written with sorted keys, and whole-number
// float64s). An applied update that changed formatted text
// can be followed by a second update, origin nil, from the format
// cleanup yjs runs after it (see TransactionMut.Commit).
// Local edits, applied updates and UndoManager steps all emit one; a
// transaction that changed nothing emits none.
//
// A handler that panics does not stop the other handlers or the rest of
// the commit; Commit re-raises the panic once the lock is released (see
// TransactionMut.Commit). yjs stops at a throwing 'update' listener; ygo
// goes on so that persistence or a relay registered after it still gets
// the update.
//
// fn runs at the end of Commit, after observers, after-transaction
// handlers and garbage collection, with the write lock still held, so
// updates arrive in commit order even with concurrent writers. Like an
// after-transaction handler it must not open a transaction on the same
// doc; send or queue the bytes. It may register or unsubscribe
// handlers, itself included, or close an UndoManager; a change applies
// from the next transaction. Returns an unsubscribe function; calling
// it more than once is a no-op.
func (d *Doc) OnUpdate(fn UpdateHandler) func() {
	return d.addUpdateHandler(&d.updateHandlers, fn)
}

// OnUpdateV2 is OnUpdate with V2 wire bytes, the yjs
// doc.on('updateV2') event.
func (d *Doc) OnUpdateV2(fn UpdateHandler) func() {
	return d.addUpdateHandler(&d.updateV2Handlers, fn)
}

func (d *Doc) addUpdateHandler(list *[]*registeredUpdate, fn UpdateHandler) func() {
	h := &registeredUpdate{fn: fn}
	d.handlersMu.Lock()
	*list = append(*list, h)
	d.handlersMu.Unlock()
	return func() {
		d.handlersMu.Lock()
		defer d.handlersMu.Unlock()
		for i, r := range *list {
			if r == h {
				*list = append((*list)[:i:i], (*list)[i+1:]...)
				return
			}
		}
	}
}

// fireUpdateHandlers encodes the committed transaction once per wire
// version that has a handler and calls those handlers in registration
// order. Called from Commit under the write lock. Both handler lists
// are copied before any call, so handlers can change them.
func (d *Doc) fireUpdateHandlers(t *TransactionMut) {
	if UpdateEncoder == nil {
		return
	}
	// Each list is copied right before its own delivery, as yjs emits
	// 'update' and only then looks up the 'updateV2' listeners: an
	// update handler that swaps the V2 handler reaches the new one in
	// this commit.
	// What the commit's opener asked to keep (CollectUpdates): the V1
	// update of t, encoded once for it and the handlers.
	root := t
	if t.opener != nil {
		root = t.opener
	}
	collect := root.collectFollowUps
	if t == root {
		collect = root.collectOwn
	}
	for _, v2 := range []bool{false, true} {
		d.handlersMu.Lock()
		list := d.updateHandlers
		if v2 {
			list = d.updateV2Handlers
		}
		handlers := append([]*registeredUpdate(nil), list...)
		d.handlersMu.Unlock()
		keep := collect && !v2
		if len(handlers) == 0 && !keep {
			continue
		}
		update := UpdateEncoder(t, v2)
		if update == nil {
			return // the transaction changed nothing, in either version
		}
		if keep {
			kept := update
			if len(handlers) > 0 {
				kept = append([]byte(nil), update...) // a handler may write into its slice
			}
			if t == root {
				root.ownUpdate = kept
			} else {
				root.followUpdates = append(root.followUpdates, kept)
			}
		}
		for _, h := range handlers {
			RunCallback(t, func() { h.fn(update, t.Origin) })
		}
	}
}

// QueueUnderLock queues fn to run once with d's write lock held, at the
// first point where anything could keep or collect an item: when the next
// write transaction opens, before its body; before each after-transaction
// handler of the commit in progress; or right before that commit's GC. A
// plain function rather than a method, so it stays off the public
// ygo.Doc.
//
// The UndoManager releases what a cleared step kept this way. yjs clear
// releases at once, so nothing that runs after it can be undone by it:
// here no transaction body, handler or GC keeps or collects an item
// between the Clear and its release. Called from an after-transaction
// handler, the release reaches the GC of that very commit, as in yjs.
func QueueUnderLock(d *Doc, fn func(*TransactionMut)) {
	d.handlersMu.Lock()
	d.queued = append(d.queued, fn)
	d.handlersMu.Unlock()
}

// runQueued runs and forgets the functions queued with QueueUnderLock
// when it starts, one at a time: one queued while they run waits for the
// next call, and one that panics leaves those after it queued.
func (d *Doc) runQueued(t *TransactionMut) {
	d.handlersMu.Lock()
	n := len(d.queued)
	d.handlersMu.Unlock()
	for ; n > 0; n-- {
		d.handlersMu.Lock()
		if len(d.queued) == 0 {
			d.handlersMu.Unlock()
			return
		}
		fn := d.queued[0]
		d.queued[0] = nil
		d.queued = d.queued[1:]
		if len(d.queued) == 0 {
			d.queued = nil
		}
		d.handlersMu.Unlock()
		fn(t)
	}
}

// ClientIDBits is the width of the random client IDs d draws (32 to 53;
// Options.ClientIDBits).
func (d *Doc) ClientIDBits() int { return d.clientIDBits }

// NewDoc returns a fresh Doc with default options and a random
// client identifier in [1, 2^32-1].
func NewDoc() *Doc {
	return NewDocWithOptions(Options{})
}

// NewDocWithOptions returns a fresh Doc with the given options.
// A zero Options{} is equivalent to NewDoc().
func NewDocWithOptions(opts Options) *Doc {
	bits := opts.ClientIDBits
	switch {
	case bits == 0:
		bits = 32
	case bits < 32 || bits > 53:
		panic(fmt.Sprintf("ygo: Options.ClientIDBits is %d; want 0 or 32 to 53", opts.ClientIDBits))
	}
	cid := opts.ClientID
	if cid == 0 {
		cid = newClientID(bits)
	}
	guid := opts.GUID
	if guid == "" {
		guid = newGUID()
	}
	var meta any
	// An undefined meta is yjs's default, null: the Doc constructor's
	// default parameter replaces it, so it is not written.
	if opts.Meta != nil && opts.Meta != (block.Undefined{}) {
		if err := anyval.CheckWritable(opts.Meta); err != nil {
			panic(fmt.Errorf("ygo: Options.Meta: %w", err))
		}
		meta = anyval.Valid(opts.Meta)
	}
	d := &Doc{
		guid:          guid,
		store:         store.NewBlockStore(),
		gc:            !opts.DisableGC,
		rootBranches:  map[string]*block.Branch{},
		clientIDBits:  bits,
		shouldLoad:    !opts.DeferLoad,
		autoLoad:      opts.AutoLoad,
		meta:          meta,
		collection:    opts.CollectionID,
		hasCollection: opts.CollectionID != "",
	}
	d.clientID.Store(cid)
	return d
}

// newGUID returns a random hex identifier for a (sub)document,
// mirroring yjs's default random-string guid.
func newGUID() string {
	var b [11]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000000000000000"
	}
	const hexdigits = "0123456789abcdef"
	out := make([]byte, 22)
	for i, x := range b {
		out[i*2] = hexdigits[x>>4]
		out[i*2+1] = hexdigits[x&0x0f]
	}
	return string(out[:21])
}

// GUID returns the document's stable string identity.
func (d *Doc) GUID() string { return d.guid }

// ClientID returns the per-replica identifier, the Client field of every
// ID this replica produces. It changes when an update made elsewhere
// advances it: another replica uses the same ID, or the document's own
// history was loaded into a doc with that ID. The doc then draws a new
// random ID, as yjs does, so its next edits cannot collide; the commit
// of that update changes it after its observers and after-transaction
// handlers ran and before its update handlers run. Safe to call from
// any goroutine.
func (d *Doc) ClientID() uint64 { return d.clientID.Load() }

// GC reports whether garbage collection of fully-observed deleted
// items will run at transaction commit.
func (d *Doc) GC() bool { return d.gc }

// Branch returns the root branch with the given name, creating it
// lazily on first access. The returned *block.Branch is the
// underlying state shared by all types-layer wrappers (Map, Array,
// Text) constructed against this name on this Doc.
//
// Concurrency: Branch acquires the doc's write lock to insert into
// the root-branch registry. It MUST be called outside any active
// Transaction or TransactionMut on this Doc — calling it inside a
// transaction deadlocks (sync.RWMutex is non-reentrant).
//
// Typical usage:
//
//	d := doc.NewDoc()
//	settingsBranch := d.Branch("settings")  // outside any txn
//	m := types.NewMap(settingsBranch)        // wrap once
//	// later, inside a txn:
//	txn := d.WriteTxn()
//	m.Set(txn, "color", "red")
//	txn.Commit()
func (d *Doc) Branch(name string) *block.Branch {
	d.mu.Lock()
	b, ok := d.rootBranches[name]
	if !ok {
		b = &block.Branch{Name: name, Root: true, Map: map[string]*block.Item{}}
		d.rootBranches[name] = b
	}
	d.mu.Unlock()
	d.releaseDrain()
	return b
}

// WithRoot calls fn with the root branch name, created if absent,
// while it holds the document's write lock, so whatever fn sets on the
// branch (its type, say) does not race a transaction on another
// goroutine. Like Branch, it must not be called inside an open
// transaction on this document; TransactionMut.GetOrCreateBranch is the
// form for that.
func (d *Doc) WithRoot(name string, fn func(*block.Branch)) {
	d.mu.Lock()
	returned := false
	defer func() {
		d.mu.Unlock()
		// A subdocument Load fn made while it held the lock runs now; when
		// fn panicked, that panic goes on and a handler's is dropped.
		if v, ok := d.drainLateLoads(); ok && returned {
			panic(v)
		}
	}()
	b, ok := d.rootBranches[name]
	if !ok {
		b = &block.Branch{Name: name, Root: true, Map: map[string]*block.Item{}}
		d.rootBranches[name] = b
	}
	fn(b)
	returned = true
}

// newClientID returns a random client ID in [1, 2^bits-1]. With 32 bits,
// as yjs 13 and 14 draw random.uint32, an ID takes at most 5 bytes as a
// varuint on the wire; with 53, as yrs draws, up to 8. Zero is redrawn
// (it is reserved, as yrs's NonZeroU64).
func newClientID(bits int) uint64 {
	if bits < 32 || bits > 53 {
		bits = 32 // a Doc not built by NewDocWithOptions
	}
	var b [8]byte
	mask := uint64(1)<<bits - 1
	for {
		if _, err := rand.Read(b[:]); err != nil {
			panic("ygo: crypto/rand failed: " + err.Error())
		}
		if id := binary.BigEndian.Uint64(b[:]) & mask; id != 0 {
			return id
		}
	}
}

// newClientIDOtherThan returns a new random client ID of the given width
// different from old.
func newClientIDOtherThan(old uint64, bits int) uint64 {
	for {
		if id := newClientID(bits); id != old {
			return id
		}
	}
}
