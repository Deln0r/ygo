package undo

import (
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
	ystore "github.com/Deln0r/ygo/internal/store"
)

// DefaultCaptureTimeout groups subsequent edits into the same StackItem
// when they land within this window of the previous capture. Matches
// the upstream yjs default of 500 milliseconds.
const DefaultCaptureTimeout = 500 * time.Millisecond

// Options configures an UndoManager. All fields are optional; a zero
// value is equivalent to passing no Options at all.
type Options struct {
	// CaptureTimeout groups bursty edits into a single StackItem.
	// Zero means "use DefaultCaptureTimeout"; a negative value
	// disables grouping (every transaction becomes its own
	// StackItem).
	CaptureTimeout time.Duration

	// TrackedOrigins is the set of TransactionMut.Origin values
	// that qualify as "this UndoManager should record this edit".
	// nil means default-track-local: a single entry of the untyped
	// nil origin (matching the default a local edit produces).
	TrackedOrigins map[any]struct{}

	// IgnoreRemoteMapChanges, when true, suppresses StackItem
	// capture for transactions whose only effect on the scope is
	// a Map operation overwriting a key from a non-tracked origin.
	// Off by default; the implementation hook lands with full
	// nested-type support in a follow-up.
	IgnoreRemoteMapChanges bool
}

// UndoManager records local mutations under a scope of root branches
// and replays them on Undo / Redo. See package doc for semantics.
//
// An UndoManager is safe for concurrent reads of CanUndo / CanRedo;
// Undo, Redo, StopCapturing, and Clear must be serialised by the
// caller (mirroring the Doc write-lock contract).
type UndoManager struct {
	doc *doc.Doc

	// scope is the set of root branches whose mutations qualify.
	// Nested-type ancestry walks up Branch.Item.Parent to find a
	// matching scope entry.
	scope []*block.Branch

	captureTimeout time.Duration
	// trackedOrigins is replaced, never written, by AddTrackedOrigin /
	// RemoveTrackedOrigin; read and swapped under mu.
	trackedOrigins         map[any]struct{}
	ignoreRemoteMapChanges bool //nolint:unused // wired in nested-type follow-up

	mu        sync.Mutex
	undoStack []*StackItem
	redoStack []*StackItem

	// undoing / redoing flip true while Undo or Redo runs an
	// internally-issued transaction; the AfterTransaction handler
	// uses these flags to route the new StackItem to the opposite
	// stack instead of the usual undoStack.
	undoing bool
	redoing bool

	// lastChange is the wall-clock time of the previous captured
	// transaction. Used together with captureTimeout to decide
	// whether the next transaction extends the top StackItem or
	// opens a new one. Zero means "no prior change".
	lastChange time.Time

	// nowFn returns the current wall-clock time. Indirected so tests
	// can drive grouping deterministically without sleeping.
	nowFn func() time.Time

	unsubscribe func()
	closed      bool

	// afterKeep, when set (tests only), runs after a capture has kept its
	// deletions and before it publishes its step: the window a Clear on
	// another goroutine can fall into.
	afterKeep func()
}

// NewUndoManager registers an UndoManager on doc, watching the given
// scope of root branches. Returns the manager; call Close when done
// to unregister the handler.
//
// Panics if scope is empty (a no-scope UndoManager would silently
// drop every transaction; almost always a programming error).
func NewUndoManager(d *doc.Doc, scope []*block.Branch, opts ...Options) *UndoManager {
	if len(scope) == 0 {
		panic("undo: NewUndoManager requires at least one scope branch")
	}
	var opt Options
	if len(opts) > 0 {
		opt = opts[0]
	}

	captureTimeout := opt.CaptureTimeout
	if captureTimeout == 0 {
		captureTimeout = DefaultCaptureTimeout
	}

	// A copy: the caller keeps its map, and Add/RemoveTrackedOrigin
	// replace ours instead of writing to it.
	trackedOrigins := map[any]struct{}{nil: {}}
	if opt.TrackedOrigins != nil {
		trackedOrigins = make(map[any]struct{}, len(opt.TrackedOrigins))
		for o := range opt.TrackedOrigins {
			trackedOrigins[o] = struct{}{}
		}
	}

	um := &UndoManager{
		doc:                    d,
		scope:                  append([]*block.Branch(nil), scope...),
		captureTimeout:         captureTimeout,
		trackedOrigins:         trackedOrigins,
		ignoreRemoteMapChanges: opt.IgnoreRemoteMapChanges,
		nowFn:                  time.Now,
	}
	um.unsubscribe = d.OnAfterTransaction(um.onAfterTransaction)
	return um
}

// onAfterTransaction is the Doc-level hook. Called under the Doc
// write lock; mutations to UndoManager state happen here. We take
// the local mu inside this callback so external readers of
// CanUndo / CanRedo see consistent state even between transactions.
func (um *UndoManager) onAfterTransaction(mut *doc.TransactionMut) {
	// Closed flag is written by Close from arbitrary goroutines (a
	// mobile UI thread closing while a background sync client commits
	// remote transactions), so the read must hold the lock.
	um.mu.Lock()
	closed := um.closed
	um.mu.Unlock()
	if closed {
		return
	}

	// Origin filter: skip transactions whose Origin is not in
	// trackedOrigins. The receiver itself is implicitly tracked so
	// Undo / Redo's own transactions roundtrip back to the opposite
	// stack.
	if !um.isTrackedOrigin(mut.Origin) {
		return
	}

	// Scope gate: the transaction must have changed a shared type in
	// scope that still exists, as yjs requires the scope to be in
	// transaction.changedParentTypes (every ancestor of each changed type
	// that was not deleted). Deleting a scoped type through its parent
	// deletes the items inside it, which are in scope, but the type
	// reports no change, so yjs records nothing, keeps nothing and leaves
	// the redo history alone.
	if !um.scopeChanged(mut) {
		return
	}

	// A fresh edit drops the redo history, releasing what it kept, before
	// this step keeps its own deletions, as yjs clear(false, true) runs
	// before it keeps them: released the other way round, a shared
	// ancestor this step just kept would lose its keep. An undo ends the
	// capture group (yjs stopCapturing), so the next edit opens a new
	// step instead of joining the one before the undo.
	um.mu.Lock()
	if um.closed {
		um.mu.Unlock()
		return
	}
	// Only the manager's own Undo / Redo transaction goes to the opposite
	// stack: while Undo waits for the doc lock, another goroutine's commit
	// runs this handler with the flag already set, and is an ordinary edit.
	// So do the follow-ups its commit runs (a text event's delta read from
	// an observer deletes in one), whatever their origin: yjs cleans them
	// up within undo(), with its undoing flag set.
	own := mut.Origin == um || (doc.Opener(mut) != nil && doc.Opener(mut).Origin == um)
	undoing, redoing := um.undoing && own, um.redoing && own
	var dropped []*StackItem
	if !undoing && !redoing {
		dropped = um.redoStack
		um.redoStack = nil
	}
	if undoing {
		um.lastChange = time.Time{}
	}
	um.mu.Unlock()
	for _, old := range dropped {
		um.releaseKeep(mut, old)
	}

	// Build the StackItem for this transaction, keeping only what lies
	// in scope.
	store := mut.Store()
	si := newStackItem()

	// Insertions: per-client newly-created clocks (afterState minus
	// beforeState), keeping only items whose parent is in scope.
	before := doc.BeforeSnap(mut)
	after := doc.AfterSnap(mut)
	// The clients whose clock moved (the same set as every client with
	// after > before; the order is not observable here, noteInsertion
	// below keeps arrival order).
	ystore.ChangedClients(before, after, func(client, start, end uint64) bool {
		um.recordInsertions(si, store, client, start, end)
		return true
	})

	// Insertion clients in the order they joined the store, as yjs builds
	// its insertions from afterState: every client with new clocks in the
	// transaction, in scope or not, since yjs keeps the whole set.
	for _, client := range store.ClientOrder() {
		if after.Get(client) > before.Get(client) {
			si.noteInsertion(client)
		}
	}
	if ystore.Verify {
		um.verifyInsertions(mut, si)
	}

	// Deletions: the exact range of every Delete this transaction whose
	// item is in scope. The range is taken when the item is tombstoned:
	// commit-time squash runs before this hook and can merge the
	// tombstone with an older one, and recording the merged item's extent
	// would make undo resurrect content this transaction never deleted.
	// The order of clients is noted for every deletion, in scope or not:
	// yjs keeps the transaction's whole delete set, whose clients run in
	// the order they first deleted, and restores in that order.
	for _, dr := range mut.DeletedRanges() {
		si.noteDeletion(dr.ID.Client)
		it := store.GetItem(dr.ID)
		if it == nil || !um.itemInScope(it) {
			continue
		}
		si.Deletions.Insert(dr.ID.Client, dr.ID.Clock, dr.Len)
		// Keep every item covering the range so commit-time GC does not
		// free the content this manager needs to resurrect it on undo
		// (redoItem copies the original content). Runs before gcDeleted,
		// which skips kept items.
		for clock := dr.ID.Clock; clock < dr.ID.Clock+dr.Len; {
			cov := store.GetItem(block.ID{Client: dr.ID.Client, Clock: clock})
			if cov == nil {
				break
			}
			keepItem(cov, true)
			if !advanceClock(&clock, cov.ID.Clock+cov.Len-1) {
				break
			}
		}
	}

	if um.afterKeep != nil {
		um.afterKeep()
	}

	// Nothing in scope changed: this transaction is invisible to us.
	if si.Insertions.ClientCount() == 0 && si.Deletions.ClientCount() == 0 {
		return
	}

	um.mu.Lock()
	defer um.mu.Unlock()
	if um.closed {
		return // closed concurrently while this capture was being built
	}

	now := um.nowFn()
	target := &um.undoStack
	if undoing {
		target = &um.redoStack
	}

	if !undoing && !redoing &&
		len(*target) > 0 &&
		!um.lastChange.IsZero() &&
		um.captureTimeout >= 0 &&
		now.Sub(um.lastChange) < um.captureTimeout {
		// Group with the previous StackItem.
		(*target)[len(*target)-1].merge(si)
	} else {
		*target = append(*target, si)
	}

	if !undoing && !redoing {
		um.lastChange = now
	}
}

// CanUndo reports whether there is anything on the undo stack.
func (um *UndoManager) CanUndo() bool {
	um.mu.Lock()
	defer um.mu.Unlock()
	return len(um.undoStack) > 0
}

// CanRedo reports whether there is anything on the redo stack.
func (um *UndoManager) CanRedo() bool {
	um.mu.Lock()
	defer um.mu.Unlock()
	return len(um.redoStack) > 0
}

// StopCapturing prevents the next change from grouping with the
// current top StackItem. Useful before a logical "boundary" event
// such as a save, a programmatic batch, or a user-visible step end.
func (um *UndoManager) StopCapturing() {
	um.mu.Lock()
	defer um.mu.Unlock()
	um.lastChange = time.Time{}
}

// Clear empties both stacks. After Clear, CanUndo and CanRedo both
// return false. The items the dropped steps kept from garbage
// collection are released, as yjs clear does. The release changes items
// and needs the doc lock, which Clear may be called with already held
// (from a commit handler), so it runs at the next point where anything
// could keep or collect an item: when the next write transaction opens
// (an Undo of another manager included), before the next after-transaction
// handler of a commit in progress, or right before its GC
// (doc.QueueUnderLock).
// The release cannot take away a keep a step captured after Clear needs,
// such as on a shared parent: it keeps the steps on the stacks again
// after releasing, and every step there then was captured after Clear,
// which emptied them. That also covers a commit on another goroutine
// whose capture had already kept its items when Clear ran.
func (um *UndoManager) Clear() {
	um.mu.Lock()
	dropped := append(append([]*StackItem(nil), um.undoStack...), um.redoStack...)
	um.undoStack = nil
	um.redoStack = nil
	um.lastChange = time.Time{}
	um.mu.Unlock()
	if len(dropped) > 0 {
		doc.QueueUnderLock(um.doc, func(t *doc.TransactionMut) {
			for _, si := range dropped {
				um.releaseKeep(t, si)
			}
			um.mu.Lock()
			live := append(append([]*StackItem(nil), um.undoStack...), um.redoStack...)
			um.mu.Unlock()
			for _, si := range live {
				um.setKeep(t, si, true)
			}
		})
	}
}

// Close unregisters this UndoManager from the doc and releases its
// stacks. After Close, all methods become no-ops (in particular Undo
// and Redo return false even if they would otherwise have anything
// to do).
func (um *UndoManager) Close() {
	um.mu.Lock()
	if um.closed {
		um.mu.Unlock()
		return
	}
	um.closed = true
	um.undoStack = nil
	um.redoStack = nil
	unsubscribe := um.unsubscribe
	um.unsubscribe = nil
	um.mu.Unlock()
	// Unsubscribe takes the doc lock, so it runs after um.mu is
	// released: a commit on another goroutine holds the doc lock and
	// takes um.mu in onAfterTransaction, and holding both the other
	// way round deadlocked. A commit already past the closed check
	// finds the stacks gone and records nothing.
	if unsubscribe != nil {
		unsubscribe()
	}
}

// AddTrackedOrigin makes the manager capture transactions whose Origin
// is origin, as yjs addTrackedOrigin does. Origins are compared with ==,
// so origin must be comparable (a string, number, pointer, or struct of
// such fields); AddTrackedOrigin panics on a slice, map or func, which
// could never match.
func (um *UndoManager) AddTrackedOrigin(origin any) {
	if !comparableOrigin(origin) {
		panic(fmt.Sprintf("undo: AddTrackedOrigin: origin of type %T is not comparable", origin))
	}
	um.mu.Lock()
	defer um.mu.Unlock()
	next := make(map[any]struct{}, len(um.trackedOrigins)+1)
	for o := range um.trackedOrigins {
		next[o] = struct{}{}
	}
	next[origin] = struct{}{}
	um.trackedOrigins = next
}

// RemoveTrackedOrigin stops capturing transactions whose Origin is
// origin, as yjs removeTrackedOrigin does. Removing nil leaves plain
// local edits, and updates applied without an origin, uncaptured.
func (um *UndoManager) RemoveTrackedOrigin(origin any) {
	if !comparableOrigin(origin) {
		return // never tracked
	}
	um.mu.Lock()
	defer um.mu.Unlock()
	next := make(map[any]struct{}, len(um.trackedOrigins))
	for o := range um.trackedOrigins {
		if o != origin {
			next[o] = struct{}{}
		}
	}
	um.trackedOrigins = next
}

// comparableOrigin reports whether origin can be a map key: nil, or a
// value that is comparable all the way down. The value is checked, not
// its type: a struct with an interface field holding a slice has a
// comparable type and still panics when hashed.
func comparableOrigin(origin any) bool {
	return origin == nil || reflect.ValueOf(origin).Comparable()
}

// Undo pops the top of the undo stack and replays it against the doc:
// items inserted during the captured window are deleted, items deleted
// during the window are resurrected via redoItem. A step that no longer
// changes anything, because other edits already removed what it inserted
// and restored what it deleted, is dropped and the next one is tried, as
// yjs popStackItem does. Returns true if a step changed the document,
// false if none did, the stack was empty, or the manager is closed.
//
// The replay runs in its own WriteTxn with Origin set to the manager,
// so the resulting AfterTransaction is routed to the redo stack rather
// than appended to the undo stack.
//
// Undo must not be called from inside an active transaction on the
// same doc, and concurrent Undo / Redo calls must be serialised by the
// caller.
func (um *UndoManager) Undo() bool {
	return um.popUntilChange(&um.undoStack, &um.undoing)
}

// Redo is the mirror of Undo, replaying the top of the redo stack and
// skipping steps that no longer change anything. Returns true if a step
// changed the document.
func (um *UndoManager) Redo() bool {
	return um.popUntilChange(&um.redoStack, &um.redoing)
}

// popUntilChange pops stack entries and replays them until one changes
// the document or the stack runs out, all in one transaction, as yjs
// popStackItem runs its loop. The steps leave the stack after the
// transaction has the doc lock: a commit on another goroutine then lands
// wholly before the undo (as the step undone, or grouped into it) or
// wholly after it (a new step that drops the redo history), never in
// between.
func (um *UndoManager) popUntilChange(stack *[]*StackItem, active *bool) (changed bool) {
	um.mu.Lock()
	empty := um.closed || len(*stack) == 0
	um.mu.Unlock()
	if empty {
		return false
	}
	txn := um.doc.WriteTxn()
	txn.Origin = um
	um.mu.Lock()
	*active = true
	um.mu.Unlock()
	// The commit and the flag's reset happen however this ends, as yjs
	// resets undoing / redoing in a finally: a panic from a callback of the
	// commit must not leave the manager routing later steps as an undo.
	defer func() {
		defer func() {
			um.mu.Lock()
			*active = false
			um.mu.Unlock()
		}()
		txn.Commit()
	}()
	for !changed {
		um.mu.Lock()
		if um.closed || len(*stack) == 0 {
			um.mu.Unlock()
			break
		}
		si := (*stack)[len(*stack)-1]
		*stack = (*stack)[:len(*stack)-1]
		um.mu.Unlock()
		changed = um.applyStackItem(txn, si)
	}
	return changed
}

// applyStackItem runs the deletion-of-insertions and resurrection-of-
// deletions for one StackItem inside txn, whose Origin is the manager:
// the commit's AfterTransaction routes it to the opposite stack.
func (um *UndoManager) applyStackItem(txn *doc.TransactionMut, si *StackItem) bool {
	changed := false

	// Delete everything that was inserted during the captured window, the
	// way yjs popStackItem does. Each inserted item is first cut at the
	// captured range (yjs iterateStructs), so the neighbours commit-time
	// squash merged it with are left alone. An item that an earlier Undo
	// or Redo resurrected is followed through the Redone chain from its
	// start, and the live copy is cut there and deleted to its end: the
	// copy can hold more than this range, for instance text from before
	// the manager that had merged with it, and its start is where this
	// range's content begins.
	bs := txn.Store()
	var toDelete []*block.Item
	for _, client := range si.insertionClients() {
		for _, r := range si.Insertions.ClientRanges(client) {
			clock := r.Start
			end := r.End()
			for clock < end {
				cell, ok := bs.GetBlock(block.ID{Client: client, Clock: clock})
				if !ok {
					break
				}
				if cell.AsItem() == nil {
					if !advanceClock(&clock, cell.ClockEnd()) {
						break
					}
					continue
				}
				it := txn.MaterializeCleanStart(block.ID{Client: client, Clock: clock})
				if it == nil {
					if !advanceClock(&clock, cell.ClockEnd()) {
						break
					}
					continue
				}
				if it.ID.Clock+it.Len > end {
					_ = txn.MaterializeCleanEnd(block.ID{Client: client, Clock: end - 1})
					if it = txn.GetItem(block.ID{Client: client, Clock: clock}); it == nil {
						break
					}
				}
				target := it
				if it.Redone != nil {
					live, at := followRedoneAt(txn, it.ID)
					if live != nil && at > live.ID.Clock {
						live = txn.MaterializeCleanStart(block.ID{Client: live.ID.Client, Clock: at})
					}
					target = live
				}
				// The live copy may sit in a new copy of a parent another
				// manager restored, outside this manager's scope; yjs
				// checks the scope on the resolved item.
				if target != nil && !target.IsDeleted() && um.itemInScope(target) {
					toDelete = append(toDelete, target)
				}
				if !advanceClock(&clock, it.ID.Clock+it.Len-1) {
					break
				}
			}
		}
	}

	// Resurrect everything that was deleted during the captured window,
	// except what the same window inserted. Typing "abc" and deleting the
	// "b" is one step; undoing it must leave nothing behind, not the "b".
	// yjs popStackItem skips those items for the same reason.
	// Clients in the order they deleted, as yjs walks its delete set. Each
	// deleted item is first cut at the step's range (yjs iterateStructs):
	// a tombstone merged with a neighbour this step did not delete must
	// bring back only what the step deleted. The items are collected
	// first and restored after, as yjs fills its itemsToRedo Set before it
	// calls redoItem: restoring one can cut another (an item whose redone
	// copy getItemCleanStart cuts), and the piece cut off then is not in
	// the set, so it is not restored (seed 24219046 of the differential
	// fuzzer: the two halves of a surrogate pair a format split).
	var toRedo []*block.Item
	for _, client := range si.deletionClients() {
		for _, r := range si.Deletions.ClientRanges(client) {
			clock := r.Start
			for clock < r.End() {
				cell, ok := bs.GetBlock(block.ID{Client: client, Clock: clock})
				if !ok {
					break
				}
				it := cell.AsItem()
				if it == nil {
					if !advanceClock(&clock, cell.ClockEnd()) {
						break
					}
					continue
				}
				if it.ID.Clock < clock {
					if it = txn.MaterializeCleanStart(block.ID{Client: client, Clock: clock}); it == nil {
						break
					}
				}
				if it.ID.Clock+it.Len > r.End() {
					_ = txn.MaterializeCleanEnd(block.ID{Client: client, Clock: r.End() - 1})
					if it = txn.GetItem(block.ID{Client: client, Clock: clock}); it == nil {
						break
					}
				}
				if !si.Insertions.Contains(client, it.ID.Clock) {
					toRedo = append(toRedo, it)
				}
				if !advanceClock(&clock, it.ID.Clock+it.Len-1) {
					break
				}
			}
		}
	}
	for _, it := range toRedo {
		if um.redoItem(txn, it, si) != nil {
			changed = true
		}
	}

	// Delete what the step inserted last, children before parents (in
	// reverse of the order collected), as yjs popStackItem does: restoring
	// first lets a restored item land in a parent this step is about to
	// delete, as in yjs.
	for i := len(toDelete) - 1; i >= 0; i-- {
		if it := toDelete[i]; !it.IsDeleted() {
			txn.Delete(it)
			changed = true
		}
	}
	// The step's deletions moved indices the types' search markers knew,
	// as yjs popStackItem resets them.
	txn.InvalidatePositionalMarkers()
	txn.ClearPositionalTextMarkers()
	return changed
}

// keepItem marks it, and every ancestor item up to one already in that
// state, kept (or not): yjs keepItem. A kept item survives garbage
// collection, and keeping the ancestors stops a later deletion of a
// parent from collecting the subtree the kept item is in.
func keepItem(it *block.Item, keep bool) {
	for it != nil && it.IsKeep() != keep {
		it.SetKeep(keep)
		if it.Parent.Kind != block.ParentBranch || it.Parent.Branch == nil {
			return
		}
		it = it.Parent.Branch.Item
	}
}

// keepWithAncestors marks it and every ancestor item kept, whatever their
// state.
func keepWithAncestors(it *block.Item) {
	for it != nil {
		it.SetKeep(true)
		if it.Parent.Kind != block.ParentBranch || it.Parent.Branch == nil {
			return
		}
		it = it.Parent.Branch.Item
	}
}

// releaseKeep un-keeps the items a dropped step deleted in scope, and
// their ancestors (yjs clearUndoManagerStackItem). Called under the doc
// lock, from inside a commit.
func (um *UndoManager) releaseKeep(mut *doc.TransactionMut, si *StackItem) {
	um.setKeep(mut, si, false)
}

// setKeep marks the items a step deleted in scope, and their ancestors,
// kept or not. Releasing goes through keepItem, as yjs does. Keeping walks
// every ancestor, kept or not: it re-keeps the steps left after Clear's
// release, and that release may have un-kept an ancestor of an item that
// is itself still kept, where keepItem would stop.
func (um *UndoManager) setKeep(mut *doc.TransactionMut, si *StackItem, keep bool) {
	bs := mut.Store()
	si.Deletions.Iterate(func(client uint64, ranges []encoding.Range) {
		for _, r := range ranges {
			for clock := r.Start; clock < r.End(); {
				cell, ok := bs.GetBlock(block.ID{Client: client, Clock: clock})
				if !ok {
					break
				}
				it := cell.AsItem()
				if it == nil {
					if !advanceClock(&clock, cell.ClockEnd()) {
						break
					}
					continue
				}
				// Exactly the step's clocks, as yjs clearUndoManagerStackItem
				// walks them (iterateDeletedStructs): a tombstone merged with
				// a neighbour another step deleted is cut at the range ends,
				// so the neighbour keeps its own keep. The commit merges the
				// pieces back, carrying keep.
				if it.ID.Clock < clock {
					if it = mut.MaterializeCleanStart(block.ID{Client: client, Clock: clock}); it == nil {
						break
					}
				}
				if it.ID.Clock+it.Len > r.End() {
					_ = mut.MaterializeCleanEnd(block.ID{Client: client, Clock: r.End() - 1})
					if it = mut.GetItem(block.ID{Client: client, Clock: clock}); it == nil {
						break
					}
				}
				if um.itemInScope(it) {
					if keep {
						keepWithAncestors(it)
					} else {
						keepItem(it, false)
					}
				}
				if !advanceClock(&clock, it.ID.Clock+it.Len-1) {
					break
				}
			}
		}
	})
}

// scopeChanged reports whether the transaction changed a shared type at
// or under a scope branch that is not itself deleted.
func (um *UndoManager) scopeChanged(mut *doc.TransactionMut) bool {
	for _, b := range mut.ChangedTypes() {
		if b.Item != nil && b.Item.IsDeleted() {
			continue
		}
		if um.isInScope(b) {
			return true
		}
	}
	return false
}

// advanceClock moves *clock past lastInclusive (the inclusive upper
// clock of the cell just processed) and reports whether it advanced. It
// returns false WITHOUT moving when a step would not make progress: a
// zero-length item (ID.Clock+Len-1 underflows below clock) or a
// malformed Skip whose range reaches MaxUint64 (where +1 wraps to 0 and
// would restart the scan from clock 0). Callers break rather than spin.
// Well-formed updates always advance, so this never fires for valid
// input.
func advanceClock(clock *uint64, lastInclusive uint64) bool {
	if lastInclusive < *clock || lastInclusive == ^uint64(0) {
		return false
	}
	*clock = lastInclusive + 1
	return true
}

// isTrackedOrigin reports whether origin is in trackedOrigins. The
// UndoManager itself is always tracked so its own Undo / Redo
// transactions cycle back into the opposite stack.
func (um *UndoManager) isTrackedOrigin(origin any) bool {
	if origin == um {
		return true
	}
	// A transaction may carry any Origin; one that cannot be a map key
	// (a slice, say) is never tracked, and must not panic the commit.
	if !comparableOrigin(origin) {
		return false
	}
	um.mu.Lock()
	tracked := um.trackedOrigins
	um.mu.Unlock()
	_, ok := tracked[origin]
	return ok
}

// itemInScope reports whether an item's parent branch lies under the
// configured scope. Items with an unresolved or non-branch parent are
// out of scope.
func (um *UndoManager) itemInScope(it *block.Item) bool {
	if it.Parent.Kind != block.ParentBranch || it.Parent.Branch == nil {
		return false
	}
	return um.isInScope(it.Parent.Branch)
}

// isInScope walks up the parent chain of b. The chain terminates at
// a root branch (Branch.Item == nil) or at a non-branch parent.
func (um *UndoManager) isInScope(b *block.Branch) bool {
	for cur := b; cur != nil; {
		for _, s := range um.scope {
			if cur == s {
				return true
			}
		}
		if cur.Item == nil {
			return false
		}
		if cur.Item.Parent.Kind != block.ParentBranch || cur.Item.Parent.Branch == nil {
			return false
		}
		cur = cur.Item.Parent.Branch
	}
	return false
}

// recordInsertions adds to si the items in scope that client created in
// the clock window [start, end), each cut to the window.
func (um *UndoManager) recordInsertions(si *StackItem, store *ystore.BlockStore, client, start, end uint64) {
	clock := start
	for clock < end {
		// Walk cell by cell (not clock by clock): a Skip block covers
		// a huge range in one GC cell, and a malformed update can drive
		// afterState arbitrarily high, so a per-clock scan would hang.
		cell, ok := store.GetBlock(block.ID{Client: client, Clock: clock})
		if !ok {
			break
		}
		it := cell.AsItem()
		if it == nil {
			if !advanceClock(&clock, cell.ClockEnd()) {
				break
			}
			continue
		}
		if um.itemInScope(it) {
			// Record only the portion of this item inside the
			// new-clocks window [start, end). Commit-time squash
			// may have merged the new item with older neighbours,
			// so the item's own range can extend past the window;
			// recording its full range would make Undo delete
			// content from earlier transactions.
			recStart := it.ID.Clock
			if recStart < start {
				recStart = start
			}
			recEnd := it.ID.Clock + it.Len
			if recEnd > end {
				recEnd = end
			}
			si.Insertions.Insert(client, recStart, recEnd-recStart)
		}
		if !advanceClock(&clock, it.ID.Clock+it.Len-1) {
			break
		}
	}
}
