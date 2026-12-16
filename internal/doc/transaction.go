package doc

import (
	"cmp"
	"slices"
	"sort"
	"sync/atomic"

	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/store"
)

// Transaction is a read-only transaction holding the doc's read lock
// for its lifetime. Created by Doc.ReadTxn; released by Close.
//
// Mirrors yrs Transaction<'doc>. The lock is held until Close runs;
// Go has no Drop trait, so Close must be called explicitly. Use a
// `defer txn.Close()` immediately after acquisition.
//
// A Transaction value must not be retained past its Close call. yrs
// enforces this with a 'doc lifetime parameter; we document the
// contract and trust callers (see tech-debt.md).
type Transaction struct {
	doc    *Doc
	closed bool
}

// ReadTxn acquires the doc's read lock and returns a Transaction. The
// caller MUST call Close (typically via defer) to release the lock.
//
// Multiple read transactions may coexist; they block any concurrent
// WriteTxn until all read transactions close.
func (d *Doc) ReadTxn() *Transaction {
	d.mu.RLock()
	return &Transaction{doc: d}
}

// Close releases the read lock. Safe to call more than once; only the
// first call unlocks.
func (t *Transaction) Close() {
	if t.closed {
		return
	}
	t.closed = true
	t.doc.mu.RUnlock()
	// A subdocument's Load that found the lock taken by this reader runs
	// now; a panic of its OnSubdocs handlers goes on from here.
	t.doc.releaseDrain()
}

// Doc returns the Doc this transaction was created from.
func (t *Transaction) Doc() *Doc { return t.doc }

// Store returns the doc's BlockStore for read access. Mutations
// through this pointer would race with WriteTxn writers; do not
// mutate from within a read transaction.
func (t *Transaction) Store() *store.BlockStore { return t.doc.store }

// RootBranches returns the document's root branches by name, read-only:
// the map is the document's own, valid while the transaction is open.
func (t *Transaction) RootBranches() map[string]*block.Branch { return t.doc.rootBranches }

// PendingState returns the opaque pending-update state stored on
// the doc, read-only. Concrete type is *encoding.Pending; see
// TransactionMut.PendingState for the rationale.
func (t *Transaction) PendingState() any { return t.doc.pendingState }

// TransactionMut is a write transaction holding the doc's write lock
// for its lifetime. Created by Doc.WriteTxn; released by Commit.
//
// Mirrors yrs TransactionMut<'doc>. Accumulates change-tracking state
// during the transaction; consumes it at Commit time to run the
// post-commit lifecycle (observers, squash, after-transaction handlers,
// GC, update events); see Commit.
type TransactionMut struct {
	doc    *Doc
	closed bool

	// opener is the transaction opened by WriteTxn whose Commit runs this
	// one as a follow-up (OpenFollowUp), nil for one opened by WriteTxn.
	opener *TransactionMut
	// delivered is set on a transaction opened by WriteTxn when its Commit
	// has run it and every follow-up (Delivering).
	delivered atomic.Bool
	// panics, on a transaction opened by WriteTxn while its Commit runs,
	// records the callback panics of it and its follow-ups (RunCallback).
	panics *callbackPanics
	// formatCleanup is set when a changed formatted text requested the
	// cleanup after a remote transaction: its shallow observers returned,
	// as yjs YText._callObserver sets _needFormattingCleanup.
	formatCleanup bool
	// pushes is the store's Pushes when the transaction opened, with
	// beforeState (ClocksUnmoved).
	pushes uint64
	// collectOwn and collectFollowUps, on a transaction opened by
	// WriteTxn, make its Commit keep the V1 update of the transaction
	// itself and of its follow-ups (CollectUpdates), in ownUpdate and
	// followUpdates.
	collectOwn, collectFollowUps bool
	ownUpdate                    []byte
	followUpdates                [][]byte

	// Origin is an opaque caller-supplied value attached to this
	// transaction. Mirrors yrs Origin (transaction.rs:1210-1288).
	// Visible in observer events to distinguish e.g. local edits
	// from updates applied via ApplyUpdate.
	Origin any

	// Local reports whether the transaction makes changes here rather
	// than applying an update made elsewhere, as yjs transaction.local:
	// true for WriteTxn, false for the transactions that ApplyUpdate,
	// its V2 and origin forms, and the stored-update loaders open. It is
	// independent of Origin. A non-local transaction that changes
	// formatted text is followed by a format cleanup (see Commit), and
	// one that advances the doc's own client clock gives the doc a new
	// client ID (Doc.ClientID): a WriteTxn set to false that then edits
	// changes the ID at every commit.
	Local bool

	// deletedIDs records the head ID of every item tombstoned during this
	// transaction via Delete. Subdocument tracking reads it; GC, the
	// observers' deletes() predicate and the wire delete set go by
	// deletedRanges, because a later split in the same transaction cuts a
	// deleted item into pieces whose heads are not here.
	deletedIDs []block.ID

	// deletedRanges holds the exact clock range of every Delete, taken
	// when the item is tombstoned. Commit-time squash may later merge the
	// tombstone with a neighbouring one, after which the store item no
	// longer says which clocks this transaction deleted.
	deletedRanges []DeletedRange

	// changedTypes records, per branch whose user-observable state
	// changed this transaction, which map keys changed and whether
	// positional content changed. Drives observer dispatch at Commit.
	// Read by ChangedTypes / ChangedKeys / PositionalChanged.
	changedTypes map[*block.Branch]*changedSet

	// changedOrder holds the branches of changedTypes in the order they
	// were first changed. Observers fire in this order, as yjs fires them
	// in the insertion order of transaction.changed.
	changedOrder []*block.Branch

	// staleMarkers holds the branches whose positional content changed
	// since the last InvalidatePositionalMarkers (changedSet.stale), so
	// that a transaction applying many updates (MergeUpdatesV2) resets
	// what each one moved, not every type changed so far.
	staleMarkers []*block.Branch

	// mergeStructs is yjs transaction._mergeStructs: the right half of
	// every split made through this transaction (the store records them
	// here, see Store) and the already-deleted children a type's deletion
	// met (deleteTypeContent), in that order; mergeSplits merges each back
	// with its neighbours. Owned by this transaction, so a follow-up's
	// candidates wait for its own commit.
	mergeStructs []block.ID

	// deletedByClient is deletedRanges per client, sorted and merged,
	// built lazily by DeletedThisTxn and gcDeleted and dropped by Delete.
	deletedByClient map[uint64][]clockRange

	// before is the store's state vector published when this
	// transaction acquired the write lock; after is the one published
	// immediately before observer dispatch in Commit, nil until then.
	// UndoManager (and any change-tracking observer) derives the
	// per-transaction insertion ranges as after - before. Both are
	// shared with the store and other transactions and never change
	// (store.SVSnap); internal readers take them with BeforeSnap and
	// AfterSnap.
	before, after *store.SVSnap
	// beforeMap and afterMap are the maps BeforeState and AfterState
	// return, built on their first call.
	beforeMap, afterMap atomic.Pointer[store.StateVector]
	// legacyBefore and legacyAfter are the state vectors built from the
	// client lists, kept only under the ygoverify build tag for the
	// readers that compare their former map code (LegacyStates).
	legacyBefore, legacyAfter store.StateVector

	// subAdded / subRemoved / subLoaded are yjs's subdocsAdded /
	// subdocsRemoved / subdocsLoaded Sets: the handles of the references
	// this transaction integrated, deleted and reports loaded, in the order
	// they joined (AddedSubdoc, subdocDeleted, Load). Guarded by the doc's
	// followMu: a Load on another goroutine may add to an open body's.
	subAdded   []*Doc
	subRemoved []*Doc
	subLoaded  []*Doc

	// There is no mergeBlocks list: squashNewBlocks walks every client
	// whose clock moved in this transaction, from its start state on,
	// and gcDeleted merges around the deleted items.
}

// WriteTxn acquires the doc's write lock and returns a TransactionMut.
// The caller MUST call Commit (typically via defer) to release the
// lock and run the commit lifecycle. With defer, a panic in the
// transaction's body (a Range callback, a value's MarshalJSON) still
// commits what was done and releases the lock.
//
// WriteTxn blocks until all concurrent ReadTxn / WriteTxn close.
// Calling WriteTxn while already holding a write lock on this Doc
// from the same goroutine deadlocks (Go RWMutex is not re-entrant),
// matching yrs's transact_mut behaviour (transact.rs:255 explicit
// "this will hang forever" comment).
func (d *Doc) WriteTxn() *TransactionMut {
	d.mu.Lock()
	return d.openLocked(nil)
}

// openLocked opens a local write transaction with the write lock held by
// the caller and marks its body open (a subdocument's Load joins it). If
// opening panics (work queued while no transaction ran), the lock is
// released and undo runs before the panic goes on: the transaction never
// opened, so nothing will commit it.
func (d *Doc) openLocked(undo func()) *TransactionMut {
	opened := false
	defer func() {
		if !opened {
			d.store.RecordSplitsInto(nil)
			d.mu.Unlock()
			if undo != nil {
				undo()
			}
			// Loads queued behind this lock still run; the opening
			// panic goes on, a handler's is dropped.
			d.drainLateLoads()
		}
	}()
	t := d.newLockedTxn()
	d.followMu.Lock()
	d.bodyTxn = t
	d.followMu.Unlock()
	opened = true
	return t
}

// newLockedTxn opens a local transaction while the caller holds the
// write lock: WriteTxn, and the format cleanup Commit runs inside a
// remote transaction's lock.
func (d *Doc) newLockedTxn() *TransactionMut {
	t := d.newLockedTxnNoQueue()
	// Work queued while no transaction ran (QueueUnderLock), such as an
	// UndoManager releasing what a cleared step kept, runs before this
	// transaction can keep or delete anything.
	d.runQueued(t)
	return t
}

func (d *Doc) newLockedTxnNoQueue() *TransactionMut {
	t := &TransactionMut{
		doc:    d,
		Local:  true,
		before: d.store.Snapshot(),
		pushes: d.store.Pushes(),
	}
	if store.Verify {
		t.legacyBefore = d.store.GetStateVector()
	}
	d.store.RecordSplitsInto(&t.mergeStructs)
	return t
}

// Commit runs the post-commit lifecycle and releases the write lock.
// Safe to call more than once; subsequent calls are no-ops.
//
// A callback that panics (an observer, an after-transaction, update or
// subdocs handler) does not cut the lifecycle short: the other callbacks,
// the rest of the steps and the follow-ups run, the lock is released, and
// Commit then panics with that value (the last one, if several), as yjs
// runs every observer with callAll and lets the last exception through. A
// text whose own observer panicked does not ask for the format cleanup,
// as in yjs. A panic from ygo itself goes on at once; the lock is released
// all the same.
//
// Lifecycle, in order, all with the write lock held, as yjs
// cleanupTransactions runs it:
//  1. Snapshot the after-state.
//  2. Shared-type observers (Observe / ObserveDeep), on the layout as
//     the transaction left it.
//  3. Record subdocument changes.
//  4. After-transaction handlers (the UndoManager, sync clients), which
//     may mark deleted items kept. Functions queued with
//     QueueUnderLock run before each handler and once more after the
//     last (and when a write transaction opens).
//  5. GC: free deleted content (unless GC is off or the item is kept)
//     and merge deleted runs.
//  6. Merge this transaction's new blocks into their left neighbours,
//     then the pieces of the items it split (yjs _mergeStructs). Merging
//     after GC means a deleted item this commit collects can no longer
//     merge into a kept neighbour and keep its content.
//  7. Update handlers (OnUpdate, OnUpdateV2), on the final layout.
//  8. Subdocument handlers (OnSubdocs), as yjs emits 'subdocs' last.
//
// A transaction that is not Local and changed a Text or XmlText with
// formatting is followed, as in yjs (cleanupYTextAfterTransaction), by a
// cleanup: a local transaction with Origin nil that deletes format
// markers the remote content made redundant. It is opened and does its
// deletions between steps 4 and 5, where yjs runs it, while deleted
// items still hold their content; its own lifecycle (steps 1-8, its
// update after this transaction's) runs after step 8. Both run under
// this one lock hold, so no other writer comes between them.
func (t *TransactionMut) Commit() {
	// A follow-up is run by the Commit that drains it, under that
	// Commit's lock hold; committing it here would run it twice and
	// release a lock it does not hold.
	// A callback's panic goes on once everything is delivered and the
	// document is free again: the last one, as lib0's callAll lets it.
	t.CommitHolding()()
}

// CommitHolding is Commit that returns a callback's panic instead of
// raising it: when it returns, the commit and its follow-ups are done and
// the lock is released, and rethrow raises the panic of the last callback
// that panicked (it does nothing when none did). A caller that forwards
// what the transaction changed does so before calling rethrow. A panic
// from ygo itself, before or during the commit, is not held: it goes on
// out of CommitHolding, the lock released.
func (t *TransactionMut) CommitHolding() (rethrow func()) {
	rethrow = func() {}
	if v, ok := t.commitHeld(true); ok {
		rethrow = func() { panic(v) }
	}
	return rethrow
}

// commitHeld commits t and returns the panic of the last callback that
// panicked. With drain, the subdocument Loads that found the lock taken
// run after it is released (Doc.Load), their callbacks' panics after t's.
func (t *TransactionMut) commitHeld(drain bool) (v any, ok bool) {
	if t.closed || t.opener != nil {
		return nil, false
	}
	t.panics = &callbackPanics{}
	finished := false
	if drain {
		defer func() {
			// A panic from ygo itself: the Loads queued behind the lock
			// still run; that panic goes on, a handler's is dropped.
			if !finished {
				t.doc.drainLateLoads()
			}
		}()
	}
	func() {
		// On every exit, a panic from ygo itself included, the follow-up
		// queue closes and the lock is released.
		defer t.finishCommit()
		t.runCommit()
	}()
	finished = true
	v, ok = t.panics.v, t.panics.ok
	if drain {
		if dv, dok := t.doc.drainLateLoads(); dok {
			v, ok = dv, true
		}
	}
	return v, ok
}

// CollectUpdates makes the Commit of t, a transaction opened by WriteTxn,
// keep the V1 updates it would give Doc.OnUpdate handlers, whether or not
// there are any: those of the follow-ups it runs (the format cleanup, an
// event's delta read), and with own that of t itself. Call it before the
// commit and read them with Collected after. A caller that forwards what
// one transaction changed (a server) takes them from here: a handler sees
// every transaction of the document.
func (t *TransactionMut) CollectUpdates(own bool) {
	t.collectOwn, t.collectFollowUps = own, true
}

// Collected returns what CollectUpdates kept, once the commit has
// returned: the update of t itself (nil when it was not asked for or t
// changed nothing) and those of its follow-ups that changed something, in
// the order they ran.
func (t *TransactionMut) Collected() (own []byte, followUps [][]byte) {
	return t.ownUpdate, t.followUpdates
}

// RequestFormatCleanup records that a changed formatted text of t, a
// remote transaction, asks for the format cleanup that follows it (see
// Commit): set when the text's shallow observers have returned, as yjs
// YText._callObserver sets _needFormattingCleanup after calling them. A
// request stays made whatever panics after it.
func (t *TransactionMut) RequestFormatCleanup() { t.formatCleanup = true }

// followUp is one entry of the follow-up queue: a transaction OpenFollowUp
// opened, or a subdocument a Load reports in a transaction of its own,
// which the Commit opens when the entry's turn comes. Its before-state is
// taken then, not at the call: nothing in between moves the clocks (the
// entries before it applied their changes when they were opened, and
// they delete or report only; work queued with QueueUnderLock must not
// write either), so it is yjs's before-state at the call.
type followUp struct {
	txn  *TransactionMut
	load *Doc
}

// runCommit runs t's lifecycle and then its follow-ups' (see Commit).
func (t *TransactionMut) runCommit() {
	d := t.doc
	// The body is over: a Load from now on reports in a follow-up.
	d.followMu.Lock()
	if d.bodyTxn == t {
		d.bodyTxn = nil
	}
	d.delivering = t
	d.followMu.Unlock()
	t.commitLocked()
	// The follow-ups, in the order they were queued, as yjs cleans up
	// transactionCleanups: those opened while this transaction's
	// observers ran (an event's delta read, ReadDelta, a Load), its format
	// cleanup, then those their own callbacks open. Work an update or
	// subdoc handler queued (an UndoManager Clear, say) is done before
	// each one's observers, as yjs's synchronous Clear would have done it.
	for {
		d.followMu.Lock()
		if len(d.followUps) == 0 {
			// Delivered under the queue's lock, so a follow-up or a Load is
			// either queued before this point and run, or refused (a Load
			// then waits for the lock).
			d.followUps = nil
			d.delivering = nil
			t.delivered.Store(true)
			d.followMu.Unlock()
			break
		}
		e := d.followUps[0]
		if e.load != nil {
			// A Load called while this commit was delivering: a transaction
			// of its own. The entry stays queued until that transaction
			// committed, so a panic from ygo itself leaves it to the late
			// queue (finishCommit).
			f := d.newLockedTxnNoQueue()
			f.opener = t
			f.subLoaded = []*Doc{e.load}
			d.followMu.Unlock()
			d.runQueued(f)
			f.commitLocked()
			d.followMu.Lock()
			d.followUps[0] = followUp{}
			d.followUps = d.followUps[1:]
			d.followMu.Unlock()
			continue
		}
		d.followUps[0] = followUp{}
		d.followUps = d.followUps[1:]
		d.followMu.Unlock()
		d.runQueued(e.txn)
		e.txn.commitLocked()
	}
}

// finishCommit closes the follow-up queue and releases the lock, after
// runCommit returned or panicked. A follow-up still queued means a panic
// from ygo itself cut the commit short: a transaction is dropped, and any
// later OpenFollowUp is refused; a Load's report (the one that was running
// included) waits for the lock, in order.
func (t *TransactionMut) finishCommit() {
	d := t.doc
	d.followMu.Lock()
	for _, e := range d.followUps {
		if e.load != nil {
			d.lateLoads = append(d.lateLoads, lateEntry{sub: e.load, kind: lateLoad})
			continue
		}
		e.txn.closed = true
	}
	d.followUps = nil
	if d.bodyTxn == t {
		d.bodyTxn = nil
	}
	if d.delivering == t {
		d.delivering = nil
	}
	t.delivered.Store(true)
	d.followMu.Unlock()
	// No transaction is open now: the store records splits into none, so it
	// keeps no committed transaction alive (an update handler's encoding
	// took the last one's Store again).
	d.store.RecordSplitsInto(nil)
	d.mu.Unlock()
}

// OpenFollowUp opens a transaction that the Commit running t runs after
// t and after the follow-ups opened before it: local, Origin nil, under
// the lock that Commit holds, as yjs's transact opens one when it is
// called while transactions are being cleaned up (an event's delta read
// from an observer, the format cleanup). Its changes apply at once; its
// lifecycle (observers, handlers, update) comes after t's. It returns nil
// once that Commit has run every follow-up (Delivering is false): the
// caller then changes nothing. Call it only from the goroutine running
// the Commit (its observers and handlers, or those of its follow-ups).
func OpenFollowUp(t *TransactionMut) *TransactionMut {
	root := t
	if t.opener != nil {
		root = t.opener
	}
	d := t.doc
	d.followMu.Lock()
	if root.delivered.Load() {
		d.followMu.Unlock()
		return nil
	}
	f := d.newLockedTxnNoQueue()
	f.opener = root
	d.followUps = append(d.followUps, followUp{txn: f})
	d.followMu.Unlock()
	// Queued work runs outside followMu, so it may open a follow-up too.
	d.runQueued(f)
	return f
}

// Opener returns the transaction opened by WriteTxn whose Commit runs t
// as a follow-up (OpenFollowUp), or nil when t is not a follow-up.
func Opener(t *TransactionMut) *TransactionMut { return t.opener }

// Delivering reports whether the Commit that runs t (t's own, or its
// opener's when t is a follow-up) has not yet finished running it and
// its follow-ups.
func Delivering(t *TransactionMut) bool {
	root := t
	if t.opener != nil {
		root = t.opener
	}
	return root.closed && !root.delivered.Load()
}

// commitLocked runs the lifecycle of Commit with the write lock held and
// does not release it; the follow-ups it opens are run by Commit.
func (t *TransactionMut) commitLocked() {
	t.closed = true
	// Snapshot the post-mutation state vector before any handlers fire
	// so observers see a stable afterState. Together with beforeState
	// captured in WriteTxn, this is the data UndoManager needs to
	// compute per-transaction insertion ranges.
	t.after = t.doc.store.Snapshot()
	if store.Verify {
		t.legacyAfter = t.doc.store.GetStateVector()
	}
	// Dispatch shared-type observe / observeDeep events FIRST, before
	// any commit-time mutation rewrites the item layout. This mirrors
	// yjs, which computes type-event deltas during cleanup before
	// merging structs: squash would merge a new item into its
	// pre-existing left neighbour (e.g. appending "!" onto "hello"),
	// after which the merged item's clock predates beforeState and the
	// added text reads as a retain, losing the insert. Running here,
	// the items are still un-squashed and un-GC'd, so adds()/deletes()
	// and a delete's oldValue content are all correct.
	if TypeEventHook != nil {
		TypeEventHook(t)
	}
	// AfterTransaction handlers fire here, while the write lock is
	// still held. They observe a finalised TransactionMut state and
	// must not start a new ReadTxn / WriteTxn on the same doc. The
	// UndoManager runs here and marks tombstoned items it tracks with
	// keep, which the GC pass below must see, so observers run BEFORE
	// gcDeleted.
	t.doc.fireAfterTransactionHandlers(t)
	// Work queued since the last handler (QueueUnderLock), such as an
	// UndoManager releasing what a step cleared from a handler kept, so
	// this GC already sees it.
	t.doc.runQueued(t)
	// The format cleanup after a remote transaction, before GC and the
	// merges change what was deleted and where (see Commit).
	if !t.Local && t.formatCleanup && FormatCleanupHook != nil {
		if run := FormatCleanupHook(t); run != nil {
			run(OpenFollowUp(t))
		}
	}
	// Garbage-collect deleted content (free payloads, merge deleted
	// runs), skipping items marked keep by an observer.
	t.gcDeleted()
	// Commit-time block squash: merge same-client adjacent-clock items
	// created this transaction into their predecessors, then the pieces
	// of items split during it. Clocks are preserved, so afterState
	// (captured above) stays valid.
	t.squashNewBlocks()
	t.mergeSplits()
	// An update made elsewhere that advanced this replica's own clock
	// means another replica writes under its ID (or its own history was
	// loaded into a doc with that ID): take a new one, as yjs
	// cleanupTransactions does at this point, so the next edits cannot
	// collide. Local transactions never trigger it. The format cleanup
	// transaction opened above is local and only deletes, so the ID it
	// was opened under does not matter.
	if !t.Local {
		if id := t.doc.ClientID(); t.after.Get(id) != t.before.Get(id) {
			t.doc.clientID.Store(newClientIDOtherThan(id, t.doc.clientIDBits))
		}
	}
	// Update events last, as yjs emits 'update' / 'updateV2' after GC
	// and the struct merge: the bytes describe the final layout.
	t.doc.fireUpdateHandlers(t)
	t.doc.fireSubdocs(t)
}

// gcDeleted frees the content of items tombstoned during this
// transaction and merges adjacent deleted runs, matching yjs's
// commit-time GC (tryGcDeleteSet + tryMergeDeleteSet). A deleted item's
// payload is replaced with a ContentDeleted marker of the same length,
// so the wire form becomes ContentDeleted (ref 1), byte-aligned with
// what yjs emits for a deleted item. Freeing is skipped when GC is
// disabled (snapshots / time-travel need the content) and for items
// marked keep (the UndoManager preserves them to support redo); the
// merge runs either way.
func (t *TransactionMut) gcDeleted() {
	if len(t.deletedRanges) == 0 {
		return
	}
	bs := t.doc.store
	// Every cell inside the deleted ranges, as yjs tryGcDeleteSet walks
	// the structs of transaction.deleteSet: a deleted item that a later
	// integration split has pieces whose heads no Delete call saw. Each
	// range is one Delete's, so they do not overlap and their order does
	// not matter. Each cell is looked up afresh: collecting a type replaces
	// its children's cells with GC runs, possibly further along this walk.
	for _, r := range t.deletedRanges {
		c := r.ID.Client
		for clock := r.ID.Clock; clock < r.ID.Clock+r.Len; {
			cell, ok := bs.GetBlock(block.ID{Client: c, Clock: clock})
			if !ok {
				break
			}
			if it := cell.AsItem(); it != nil && it.IsDeleted() {
				t.gcDeletedItem(it)
			}
			if !advanceClock(&clock, cell.ClockEnd()) {
				break
			}
		}
	}
	t.mergeDeleted()
}

// mergeDeleted is yjs tryMergeDeleteSet: for each client, each range of the
// transaction's delete set (sorted and merged), last to first, merges the
// cells from the one after the range's last down to the range's first into
// their left neighbours. yjs merges only there, at the new structs
// (squashNewBlocks) and at its _mergeStructs (mergeSplits): a run of GC cells
// a collected type's subtree became, outside those, stays apart, and a
// merge reaching further would change the state's bytes. The clients'
// lists are independent, so their order does not matter.
func (t *TransactionMut) mergeDeleted() {
	bs := t.doc.store
	seen := map[uint64]bool{}
	for _, r := range t.deletedRanges {
		c := r.ID.Client
		if seen[c] {
			continue
		}
		seen[c] = true
		list := bs.GetClient(c)
		if list == nil {
			continue
		}
		ms := list.BeginMerges()
		ranges := t.deletedRangesOf(c)
		for di := len(ranges) - 1; di >= 0; di-- {
			rg := ranges[di]
			last, ok := ms.Find(rg.end - 1)
			if !ok {
				continue
			}
			// min(len-1, last+1): the cell after the range's last.
			si := last
			if next, ok := ms.Next(last); ok {
				si = next
			}
			// si -= 1 + merged: on from the cell left of where the merges
			// stopped.
			for si > 0 && ms.ClockStart(si) >= rg.start {
				_, held := ms.MergeWithLefts(si)
				left, ok := ms.Left(held)
				if !ok {
					break
				}
				si = left
			}
		}
		ms.Close()
	}
}

// gcDeletedItem records it for the merge pass and, with GC on and it not
// kept, frees its content (collapsing a shared type's subtree).
func (t *TransactionMut) gcDeletedItem(it *block.Item) {
	if !t.doc.gc || it.IsKeep() {
		return
	}
	// A deleted shared type collapses its whole subtree: every child
	// becomes a garbage-collected range (yjs ContentType.gc under
	// parentGCd), while the reference item itself becomes a
	// ContentDeleted marker below. Collect the children before the
	// content swap destroys the branch pointer.
	if it.Content.Kind == block.KindType && it.Content.Branch != nil {
		t.gcNestedChildren(it.Content.Branch)
	}
	if it.Content.Kind != block.KindDeleted {
		it.Content = block.Content{Kind: block.KindDeleted, DeletedLen: it.Len}
		// ContentDeleted is not countable; clear the flag so the
		// item honours the invariant at block/item.go (a deleted
		// marker never contributes to parent length totals).
		it.SetCountable(false)
	}
}

// gcNestedChildren recursively replaces the children of a deleted shared
// type with GC cells, mirroring yjs ContentType.gc: every child collapses
// to a garbage-collected range (ref-0 GC struct on the wire), and nested
// types recurse depth-first. Children are reached two ways, matching the
// store's layout: positional items via Branch.Start (walk Right), and
// keyed items via Branch.Map's winner plus its overwritten left-chain
// (walk Left). The GC cells are merged only where yjs merges them
// (mergeDeleted, mergeSplits): replacing a struct adds no merge candidate.
func (t *TransactionMut) gcNestedChildren(br *block.Branch) {
	bs := t.doc.store
	gcItem := func(it *block.Item) {
		// Depth-first: collapse this child's own subtree first, so a
		// nested-in-nested type is fully collected.
		if it.Content.Kind == block.KindType && it.Content.Branch != nil {
			t.gcNestedChildren(it.Content.Branch)
		}
		list := bs.GetClient(it.ID.Client)
		if list == nil {
			return
		}
		idx, ok := list.FindPivot(it.ID.Clock)
		if !ok {
			return
		}
		list.ReplaceWithGC(idx)
	}
	for it := br.Start; it != nil; it = it.Right {
		gcItem(it)
	}
	for _, winner := range br.Map {
		for it := winner; it != nil; it = it.Left {
			gcItem(it)
		}
	}
	// The collected type keeps no reference to its old items, as yjs
	// ContentType.gc empties _start and _map: a wrapper someone still
	// holds reads an empty type, and the items can be freed.
	br.Start = nil
	br.Map = map[string]*block.Item{}
	br.MapOrder = nil
	br.BlockLen = 0
	br.ContentLen = 0
	br.Markers.Invalidate()
	br.TextMarkers = nil
}

// mergeSplits tries to merge each piece this transaction split off back
// into its neighbours, from the last split to the first, as yjs merges
// transaction._mergeStructs: first the cell after the piece with its
// lefts, and, unless that already took the piece in, the piece with its
// left.
func (t *TransactionMut) mergeSplits() {
	splits := t.mergeStructs
	t.mergeStructs = nil
	if t.doc.store.RecordingSplitsInto(&t.mergeStructs) {
		t.doc.store.RecordSplitsInto(nil)
	}
	sessions := map[uint64]*store.MergeSession{}
	for i := len(splits) - 1; i >= 0; i-- {
		id := splits[i]
		ms := sessions[id.Client]
		if ms == nil {
			list := t.doc.store.GetClient(id.Client)
			if list == nil {
				continue
			}
			ms = list.BeginMerges()
			sessions[id.Client] = ms
		}
		idx, ok := ms.Find(id.Clock)
		if !ok {
			continue
		}
		if next, ok := ms.Next(idx); ok {
			if merged, _ := ms.MergeWithLefts(next); merged > 1 {
				continue
			}
		}
		if idx > 0 {
			ms.MergeWithLefts(idx)
		}
	}
	for _, ms := range sessions {
		ms.Close()
	}
}

// squashNewBlocks merges this transaction's new structs into their left
// neighbours, the classic per-character Text.Insert pattern among them, as
// yjs's commit merges the structs of every client whose clock moved: from
// the last one down to the first new one, each with its lefts, so a merge
// can run on into the cells before it (a GC run arriving next to a
// collected subtree joins it). It removes the V1 per-item overhead that
// otherwise inflates document size by roughly 12x on fine-grained text
// workloads.
func (t *TransactionMut) squashNewBlocks() {
	// Only the clients whose clock moved: the shards the transaction did
	// not touch are not read (store.ChangedClients).
	if store.Verify {
		verifyChanged(t.legacyBefore, t.legacyAfter, t.before, t.after)
	}
	store.ChangedClients(t.before, t.after, func(c, before, after uint64) bool {
		if after <= before {
			return true // no new clocks for this client
		}
		list := t.doc.store.GetClient(c)
		if list == nil {
			return true
		}
		// yjs: from the last struct down to max(findIndexSS(beforeClock),
		// 1), each merging with its lefts (tryToMergeWithLefts).
		first, ok := list.FindPivot(before)
		if !ok {
			return true
		}
		list.MergeLeftsDownTo(first)
		return true
	})
}

// DeleteRange tombstones the clock range [start, end) for client,
// splitting items at the range boundaries so a merged or partially
// covered item is sliced and only the matching part is tombstoned.
// Items already deleted are skipped. Clocks the store has not seen are
// skipped (the range may extend past this replica's state). Returns the
// number of items newly tombstoned.
//
// This is the split-aware delete shared by the wire delete-set path and
// the UndoManager. After commit-time squash a single item can span
// several clocks that belong to distinct logical edits; deleting by
// range with boundary splitting is what keeps undo and remote deletes
// correct in the presence of merged blocks.
func (t *TransactionMut) DeleteRange(client, start, end uint64) int {
	deleted := 0
	clock := start
	for clock < end {
		cell, ok := t.doc.store.GetBlock(block.ID{Client: client, Clock: clock})
		if !ok {
			return deleted // unseen tail
		}
		if it := cell.AsItem(); it == nil || it.IsDeleted() {
			// GC cell or already deleted: nothing to do, and cutting a
			// deleted item would leave its pieces apart for good.
			if !advanceClock(&clock, cell.ClockEnd()) {
				break
			}
			continue
		}
		item := t.MaterializeCleanStart(block.ID{Client: client, Clock: clock})
		if item == nil {
			if !advanceClock(&clock, cell.ClockEnd()) {
				break
			}
			continue
		}
		if item.ID.Clock+item.Len-1 >= end {
			_ = t.MaterializeCleanEnd(block.ID{Client: client, Clock: end - 1})
			item = t.GetItem(block.ID{Client: client, Clock: clock})
			if item == nil {
				return deleted
			}
		}
		if !item.IsDeleted() {
			t.Delete(item)
			deleted++
		}
		if !advanceClock(&clock, item.ID.Clock+item.Len-1) {
			break
		}
	}
	return deleted
}

// advanceClock moves *clock past lastInclusive (the inclusive upper
// clock of the cell just processed) and reports whether it advanced. It
// returns false WITHOUT moving when a step would not make progress —
// lastInclusive below the current clock (a zero-length item underflows
// ID.Clock+Len-1 below clock) or at the top of the uint64 space (a
// malformed Skip reaching MaxUint64, where +1 wraps to 0). Callers stop
// the scan rather than spinning or wrapping back to clock 0. Well-formed
// updates always advance, so this never fires for valid input.
func advanceClock(clock *uint64, lastInclusive uint64) bool {
	if lastInclusive < *clock || lastInclusive == ^uint64(0) {
		return false
	}
	*clock = lastInclusive + 1
	return true
}

// BeforeState returns the per-client clock-head snapshot taken when
// this transaction acquired the write lock. Read-only; do not mutate
// the returned map. The map is built on the first call and every later
// call returns the same one; the store keeps its own, so a write into it
// changes nothing but this transaction's map.
//
// Together with AfterState, the per-transaction insertion ranges are
// `afterState[client] - beforeState[client]` per client.
func (t *TransactionMut) BeforeState() store.StateVector { return stateMap(&t.beforeMap, t.before) }

// ClocksUnmoved reports that no struct was added to the store since t
// opened, by t or by a follow-up opened after it: every client's clock is
// still what BeforeState holds. It costs nothing, where comparing the
// state vector costs a map of every client. false says nothing.
func (t *TransactionMut) ClocksUnmoved() bool { return t.doc.store.Pushes() == t.pushes }

// AfterState returns the per-client clock-head snapshot taken at the
// start of Commit. Populated only after Commit runs; before Commit the
// returned map is empty (nil). Read-only, built on the first call after
// Commit started, as BeforeState.
func (t *TransactionMut) AfterState() store.StateVector {
	if t.after == nil {
		return nil
	}
	return stateMap(&t.afterMap, t.after)
}

// stateMap returns the map cached in p, building it from snap on the
// first call; concurrent first calls agree on one map.
func stateMap(p *atomic.Pointer[store.StateVector], snap *store.SVSnap) store.StateVector {
	if m := p.Load(); m != nil {
		return *m
	}
	m := snap.Map()
	if p.CompareAndSwap(nil, &m) {
		return m
	}
	return *p.Load()
}

// BeforeSnap returns t's state vector at its start, shared and read-only:
// what BeforeState lists, without building a map.
func BeforeSnap(t *TransactionMut) *store.SVSnap { return t.before }

// AfterSnap returns t's state vector at the start of its Commit, nil
// before Commit: what AfterState lists, without building a map.
func AfterSnap(t *TransactionMut) *store.SVSnap { return t.after }

// LegacyStates returns the state vectors built from the client lists at
// t's start and Commit, kept only under the ygoverify build tag (nil
// otherwise), for readers that check their snapshot code against the map
// code it replaced.
func LegacyStates(t *TransactionMut) (before, after store.StateVector) {
	return t.legacyBefore, t.legacyAfter
}

// Doc returns the Doc this transaction was created from.
func (t *TransactionMut) Doc() *Doc { return t.doc }

// RootBranches returns the document's root branches by name, without
// creating one (Transaction.RootBranches). The map is the live one: read
// it, do not change it.
func (t *TransactionMut) RootBranches() map[string]*block.Branch { return t.doc.rootBranches }

// Store returns the doc's BlockStore. Safe to mutate from within
// this transaction; the write lock prevents concurrent access.
func (t *TransactionMut) Store() *store.BlockStore {
	t.doc.store.RecordSplitsInto(&t.mergeStructs)
	return t.doc.store
}

// IntegrateContext implementation. These methods make TransactionMut
// satisfy block.IntegrateContext so Item.Integrate can route store
// access and change-tracking through the active transaction.

// GetItem looks up the Item containing id in the doc's BlockStore.
// Returns nil for GC cells or unknown IDs.
func (t *TransactionMut) GetItem(id block.ID) *block.Item {
	return t.doc.store.GetItem(id)
}

// MaterializeCleanStart returns an Item starting exactly at id.Clock,
// splitting the underlying block in the store if id lands mid-block.
// Returns nil if id is in a GC cell or unknown.
func (t *TransactionMut) MaterializeCleanStart(id block.ID) *block.Item {
	slc, ok := t.doc.store.GetItemCleanStart(id)
	if !ok {
		return nil
	}
	return t.Store().Materialize(slc)
}

// MaterializeCleanEnd returns an Item ending exactly at id.Clock
// (inclusive), splitting if needed.
func (t *TransactionMut) MaterializeCleanEnd(id block.ID) *block.Item {
	slc, ok := t.doc.store.GetItemCleanEnd(id)
	if !ok {
		return nil
	}
	return t.Store().Materialize(slc)
}

// Delete tombstones an Item and records its ID for inclusion in the
// transaction's eventual delete-set emission. The Item must already
// be in the store.
//
// Deleting a shared type's item deletes the items inside it too
// (deleteTypeContent), as yjs ContentType.delete does.
func (t *TransactionMut) Delete(item *block.Item) {
	if item == nil || item.IsDeleted() {
		return
	}
	item.SetDeleted(true)
	t.deletedIDs = append(t.deletedIDs, item.ID)
	t.deletedRanges = append(t.deletedRanges, DeletedRange{ID: item.ID, Len: item.Len})
	t.deletedByClient = nil
	if item.Parent.IsResolved() {
		// Record the parent (and changed key) so observers fire on
		// deletions, mirroring yjs addChangedTypeToTransaction in
		// Item.delete.
		t.AddChangedType(item.Parent.Branch, item.ParentSub)
		// Tombstoning subtracts from the parent's countable totals,
		// mirroring yrs's branch.block_len -= len adjustment.
		if item.IsCountable() && item.ParentSub == nil {
			parent := item.Parent.Branch
			if item.Len <= parent.BlockLen {
				parent.BlockLen -= item.Len
			}
			if item.Len <= parent.ContentLen {
				parent.ContentLen -= item.Len
			}
		}
	}
	if item.Content.Kind == block.KindType && item.Content.Branch != nil {
		t.deleteTypeContent(item.Content.Branch)
	}
	if item.Content.Kind == block.KindDoc {
		t.subdocDeleted(item)
	}
}

// deleteTypeContent deletes every live item of a shared type whose own
// item was just deleted, and forgets the changes recorded on the type in
// this transaction, as yjs ContentType.delete does: the items inside go
// into the transaction's delete set (and so into its update and an
// UndoManager's step), and a deleted type reports no event. Positional
// items go in document order, map entries in the order their keys were
// first set (yjs _map.forEach).
func (t *TransactionMut) deleteTypeContent(br *block.Branch) {
	// A child deleted before this transaction is a merge candidate (yjs
	// ContentType.delete pushes it to _mergeStructs): once collected, its
	// cell can join its neighbours, which no other candidate may reach.
	for it := br.Start; it != nil; it = it.Right {
		if !it.IsDeleted() {
			t.Delete(it)
		} else if it.ID.Clock < t.before.Get(it.ID.Client) {
			t.mergeStructs = append(t.mergeStructs, it.ID)
		}
	}
	for _, k := range br.MapKeys() {
		it := br.Map[k]
		if it == nil {
			continue
		}
		if !it.IsDeleted() {
			t.Delete(it)
		} else if it.ID.Clock < t.before.Get(it.ID.Client) {
			t.mergeStructs = append(t.mergeStructs, it.ID)
		}
	}
	br.Markers.Invalidate()
	br.TextMarkers = nil
	if _, ok := t.changedTypes[br]; ok {
		delete(t.changedTypes, br)
		for i, b := range t.changedOrder {
			if b == br {
				t.changedOrder = append(t.changedOrder[:i:i], t.changedOrder[i+1:]...)
				break
			}
		}
	}
}

// AddChangedType records that a Branch saw user-observable changes
// during this transaction, tracking the changed map keys (parentSub
// != nil) and whether positional content changed (parentSub == nil)
// separately. Drives observer dispatch at Commit. Mirrors yjs
// transaction.changed (Map<AbstractType, Set<string|null>>).
func (t *TransactionMut) AddChangedType(parent *block.Branch, parentSub *string) {
	if parent == nil {
		return
	}
	// As yjs addChangedTypeToTransaction: a nested type created in this
	// transaction reports through its parent's event, and a deleted one
	// reports nothing, so neither is recorded. Root types always are.
	if it := parent.Item; it != nil && (it.ID.Clock >= t.before.Get(it.ID.Client) || it.IsDeleted()) {
		return
	}
	if t.changedTypes == nil {
		t.changedTypes = map[*block.Branch]*changedSet{}
	}
	cs := t.changedTypes[parent]
	if cs == nil {
		cs = &changedSet{keys: map[string]struct{}{}}
		t.changedTypes[parent] = cs
		t.changedOrder = append(t.changedOrder, parent)
	}
	if parentSub != nil {
		cs.keys[*parentSub] = struct{}{}
	} else {
		cs.positional = true
		if !cs.stale {
			cs.stale = true
			t.staleMarkers = append(t.staleMarkers, parent)
		}
	}
}

// ChangedKeys returns the set of map keys changed on branch this
// transaction. Returns nil for a branch with no recorded key changes.
func (t *TransactionMut) ChangedKeys(b *block.Branch) map[string]struct{} {
	if cs := t.changedTypes[b]; cs != nil {
		return cs.keys
	}
	return nil
}

// PositionalChanged reports whether branch saw positional (Array /
// Text) content changes this transaction.
// ClearPositionalTextMarkers empties the TextMarkers of every type whose
// positional content this transaction changed, keeping the items' marker
// flags, as yjs UndoManager popStackItem empties _searchMarker for each
// changed type with a positional change after the step.
func (t *TransactionMut) ClearPositionalTextMarkers() {
	for _, b := range t.changedOrder {
		if cs := t.changedTypes[b]; cs != nil && cs.positional {
			b.TextMarkers.Clear()
		}
	}
}

// InvalidatePositionalMarkers drops the search markers of every type whose
// positional content this transaction changed. The type API keeps its
// markers in step with its own edits; deletions that do not go through
// it (an update's delete set, an UndoManager step) leave them pointing at
// old indices, and yjs resets them there too (_callObserver for a remote
// transaction, popStackItem for undo).
//
// A type whose markers were reset and whose positions have not changed
// since is skipped: its markers are as valid as after the reset.
func (t *TransactionMut) InvalidatePositionalMarkers() {
	// TextMarkers are cleared elsewhere, where yjs clears them: per type as
	// the commit dispatches a remote transaction's events, and after an
	// undo step (ClearPositionalTextMarkers).
	for _, b := range t.staleMarkers {
		if cs := t.changedTypes[b]; cs != nil && cs.stale {
			b.Markers.Invalidate()
			cs.stale = false
		}
	}
	t.staleMarkers = t.staleMarkers[:0]
}

func (t *TransactionMut) PositionalChanged(b *block.Branch) bool {
	if cs := t.changedTypes[b]; cs != nil {
		return cs.positional
	}
	return false
}

// DeletedThisTxn reports whether the clock at id was deleted during this
// transaction, the deletes(struct) predicate of observer events. Like
// yjs's isDeleted(transaction.deleteSet, id) it goes by the deleted clock
// ranges, not by item identity: an item deleted whole and then split by
// a later integration in the same transaction counts as deleted in every
// piece.
func (t *TransactionMut) DeletedThisTxn(id block.ID) bool {
	// A handful of deletions, the common case, is a linear scan with no
	// index to build.
	if len(t.deletedRanges) <= 8 {
		for _, r := range t.deletedRanges {
			if r.ID.Client == id.Client && r.ID.Clock <= id.Clock && id.Clock < r.ID.Clock+r.Len {
				return true
			}
		}
		return false
	}
	ranges := t.deletedRangesOf(id.Client)
	i := sort.Search(len(ranges), func(i int) bool { return ranges[i].end > id.Clock })
	return i < len(ranges) && ranges[i].start <= id.Clock
}

// clockRange is the half-open clock range [start, end) of one client.
type clockRange struct{ start, end uint64 }

// deletedRangesOf returns the clock ranges this transaction deleted for
// client, sorted and merged.
func (t *TransactionMut) deletedRangesOf(client uint64) []clockRange {
	if t.deletedByClient == nil {
		t.deletedByClient = map[uint64][]clockRange{}
		for _, r := range t.deletedRanges {
			t.deletedByClient[r.ID.Client] = append(t.deletedByClient[r.ID.Client], clockRange{r.ID.Clock, r.ID.Clock + r.Len})
		}
		for c, rs := range t.deletedByClient {
			slices.SortFunc(rs, func(a, b clockRange) int { return cmp.Compare(a.start, b.start) })
			merged := rs[:1]
			for _, r := range rs[1:] {
				if last := &merged[len(merged)-1]; r.start <= last.end {
					if r.end > last.end {
						last.end = r.end
					}
					continue
				}
				merged = append(merged, r)
			}
			t.deletedByClient[c] = merged
		}
	}
	return t.deletedByClient[client]
}

// changedSet is the per-branch record of what changed this
// transaction: which map keys, and whether positional content moved.
type changedSet struct {
	keys       map[string]struct{}
	positional bool
	// stale: positional content changed since the last
	// InvalidatePositionalMarkers (TransactionMut.staleMarkers).
	stale bool
}

// TypeEventHook, when set, is invoked during Commit (after observers'
// AfterTransaction handlers, before GC) to dispatch shared-type
// observe events. The types layer installs it in an init, bridging
// the doc -> types direction without an import cycle (types imports
// doc, not the reverse). nil in tests that never register an observer.
var TypeEventHook func(t *TransactionMut)

// FormatCleanupHook, when set, is asked during Commit of a transaction
// that is not Local, after its after-transaction handlers, whether yjs
// would clean up formatting after it, and returns the function that does
// it in the cleanup transaction Commit then opens, or nil. The types
// package installs it.
var FormatCleanupHook func(remote *TransactionMut) func(cleanup *TransactionMut)

// GetOrCreateBranch returns the root branch with the given name from
// the doc's root-branch registry. Used by block.Repair to resolve
// ParentNamed references arriving from wire updates.
//
// We do not call Doc.Branch here because Doc.Branch acquires the
// write lock, which we already hold inside this transaction. Touch
// the registry directly under the existing lock instead.
func (t *TransactionMut) GetOrCreateBranch(name string) *block.Branch {
	if b, ok := t.doc.rootBranches[name]; ok {
		return b
	}
	b := &block.Branch{Name: name, Root: true, Map: map[string]*block.Item{}}
	t.doc.rootBranches[name] = b
	return b
}

// DeletedRange is the clock range one Delete tombstoned: Len clocks
// starting at ID.
type DeletedRange struct {
	ID  block.ID
	Len uint64
}

// DeletedRanges returns the exact clock ranges tombstoned during this
// transaction so far, one per Delete, as they were when deleted.
// Returned slice aliases internal state; do not mutate.
func (t *TransactionMut) DeletedRanges() []DeletedRange { return t.deletedRanges }

// DeletedIDs returns the IDs of items tombstoned during this
// transaction so far. Returned slice aliases internal state; do not
// mutate. Primarily for tests and the future delete-set emitter.
func (t *TransactionMut) DeletedIDs() []block.ID { return t.deletedIDs }

// ChangedTypes returns the branches changed this transaction, in the
// order they were first changed.
func (t *TransactionMut) ChangedTypes() []*block.Branch {
	return append([]*block.Branch(nil), t.changedOrder...)
}

// PendingState returns the opaque pending-update state stored on
// the doc. Returns nil when no encoding-layer state has been
// installed yet. The concrete type is *encoding.Pending; the doc
// package does not depend on encoding so this stays any-typed at
// the boundary. Callers (encoding.ApplyUpdate) type-assert.
func (t *TransactionMut) PendingState() any { return t.doc.pendingState }

// SetPendingState replaces the opaque pending-update state on the
// doc. Pass nil to drop pending state entirely (e.g. when the
// queue drains to empty and the encoding layer wants to release
// the allocation).
func (t *TransactionMut) SetPendingState(s any) { t.doc.pendingState = s }

// OrderSet returns the document's set of key orders (block.OrderSet).
func (t *TransactionMut) OrderSet() *block.OrderSet { return &t.doc.orders }

// Compile-time check that TransactionMut satisfies the
// block.IntegrateContext interface. If this line stops compiling,
// the integrate-context contract has shifted.
var _ block.IntegrateContext = (*TransactionMut)(nil)
