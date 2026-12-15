package doc

import (
	"time"

	"github.com/Deln0r/ygo/internal/block"
)

// Destroying a document, as yjs's Doc.destroy: mark it destroyed; destroy
// each of its subdocuments (the cascade); when it is a live reference,
// give the reference a fresh handle and report the old one removed (and
// the fresh one added unless the reference is deleted) in a transaction of
// the parent; then run its OnDestroy handlers and drop its listeners. The
// parent's commit of that report destroys the removed handle once more
// (yjs's cleanupTransactions does), so a second cascade, 'destroy' and the
// drop happen inside that commit, before its follow-ups, and the outer
// call drops the listeners again.
//
// The same routine runs in two ways. Destroy, called by the application,
// blocks for the locks it needs, one document at a time, holding none
// while it waits (WriteTxn's contract). destroyRef runs it inside a
// parent's commit, whose lock is held: there a subdocument's lock is only
// taken with TryLock, and work that would wait goes to that document's
// late queue, run in order by whoever releases its lock.

// lateKind is the kind of a late-queue entry.
type lateKind uint8

const (
	// lateLoad reports sub, a subdocument, loaded (Doc.Load).
	lateLoad lateKind = iota
	// lateDestroy destroys the handle item holds when the entry runs (sub
	// when it is not attached): a subdocument of the queue's document,
	// cascade and report.
	lateDestroy
	// lateReport reports sub, a subdocument whose cascade already ran,
	// destroyed, and finishes it.
	lateReport
	// lateFinish runs sub's OnDestroy handlers and drops its listeners;
	// sub is the queue's own document.
	lateFinish
)

// lateEntry is work waiting for a document's lock (Doc.lateLoads).
type lateEntry struct {
	sub  *Doc
	item *block.Item
	kind lateKind
}

// registeredDestroy gives each OnDestroy registration an identity for
// unsubscribe.
type registeredDestroy struct {
	fn func(*Doc)
}

// OnDestroy registers fn to run when the document is destroyed (yjs's
// 'destroy' event), with the document; it returns an unsubscribe
// function. A destroy drops every listener of the document (OnUpdate,
// OnUpdateV2, OnAfterTransaction, OnSubdocs and OnDestroy) right after
// these handlers ran. A handler can run while the lock of the document's
// parent (or of an ancestor) is held, as OnSubdocs handlers do: it must
// not open a transaction of that document.
func (d *Doc) OnDestroy(fn func(*Doc)) func() {
	h := &registeredDestroy{fn: fn}
	d.handlersMu.Lock()
	d.destroyHandlers = append(d.destroyHandlers, h)
	d.handlersMu.Unlock()
	return func() {
		d.handlersMu.Lock()
		defer d.handlersMu.Unlock()
		for i, r := range d.destroyHandlers {
			if r == h {
				d.destroyHandlers = append(d.destroyHandlers[:i], d.destroyHandlers[i+1:]...)
				return
			}
		}
	}
}

// Destroy destroys the document (yjs doc.destroy()): it is marked
// destroyed (IsDestroyed), each of its subdocuments is destroyed, and,
// when it is a subdocument whose reference is live, the reference gets a
// fresh handle (not marked to load), which the parent reports added (unless
// the reference is deleted) with this one removed, in a transaction of
// the parent; then OnDestroy handlers run and every listener is dropped.
// The document's content stays readable and writable. Calling it again
// destroys the subdocuments it holds then and drops the listeners again.
//
// Destroy takes the locks of the document's parent and of its
// subdocuments, one at a time, and waits for them: like WriteTxn, it must
// not be called inside a transaction or a callback of the document, its
// parent or an ancestor, or from an OnDestroy handler of the document
// itself. A callback's panic in the transactions it runs is raised after
// the destroy finished (the last one, as Commit raises).
func (d *Doc) Destroy() {
	acc := &callbackPanics{}
	d.destroyDirect(acc)
	if acc.ok {
		panic(acc.v)
	}
}

// destroyDirect is Destroy, gathering callback panics in acc.
func (d *Doc) destroyDirect(acc *callbackPanics) {
	d.destroyMu.Lock()
	defer d.destroyMu.Unlock()
	d.markDestroyed()
	for _, c := range d.GetSubdocs() {
		c.destroyDirect(acc)
	}
	d.subdocsMu.Lock()
	parent := d.owner
	d.subdocsMu.Unlock()
	if parent != nil {
		t := parent.WriteTxn()
		if fresh, item := parent.detach(d); item != nil {
			parent.reportDetached(t, d, fresh, item)
		}
		if v, ok := t.commitHeld(true); ok {
			acc.v, acc.ok = v, true
		}
	}
	// What a destroy inside the parent's commit could not run at once (a
	// subdocument's lock was held) waits in this document's queue: wait for
	// it, so this document's listeners see those reports first.
	d.awaitLate(acc)
	d.finish(acc.run)
}

// destroyRef is yjs's destroy of s, a handle the transaction t of d (its
// parent) reported removed, run by t's commit with d's lock held: the
// cascade (subdocuments' locks by TryLock only), then, while s is still
// attached, its fresh handle and the report of both in a transaction after
// this one (the echo), then OnDestroy and the listener drop. For a handle
// a Destroy detached itself, this is the second cascade and the first drop
// of that Destroy; for the echo, a cascade and a drop.
func (d *Doc) destroyRef(t *TransactionMut, s *Doc) {
	run := func(fn func()) { RunCallback(t, fn) }
	s.markDestroyed()
	s.cascadeNested(run)
	if fresh, item := d.detach(s); item != nil {
		if f := OpenFollowUp(t); f != nil {
			d.reportDetached(f, s, fresh, item)
		}
	}
	s.finishOrQueue(run)
}

func (d *Doc) markDestroyed() {
	d.subdocsMu.Lock()
	d.destroyed = true
	d.subdocsMu.Unlock()
}

// detach detaches s, a handle attached to a reference item of d (whose
// write lock the caller holds), and gives the item a fresh handle made
// from the written options. It returns the fresh handle and the item, or
// a nil item when s was not attached to d.
func (d *Doc) detach(s *Doc) (fresh *Doc, item *block.Item) {
	s.subdocsMu.Lock()
	item = s.item
	if s.owner != d || item == nil {
		s.subdocsMu.Unlock()
		return nil, nil
	}
	s.item, s.owner = nil, nil
	s.subdocsMu.Unlock()
	if item.Content.Kind != block.KindDoc {
		return nil, item
	}
	fresh = d.replacementHandle(item.Content)
	fresh.owner, fresh.item, fresh.ref = d, item, item
	item.Content.DocHandle = fresh
	return fresh, item
}

// reportDetached has t report s removed, and fresh added unless the
// reference item is deleted.
func (d *Doc) reportDetached(t *TransactionMut, s, fresh *Doc, item *block.Item) {
	d.followMu.Lock()
	if fresh != nil && !item.IsDeleted() {
		t.subAdded = addDoc(t.subAdded, fresh)
	}
	t.subRemoved = addDoc(t.subRemoved, s)
	d.followMu.Unlock()
}

// cascadeNested destroys each of s's subdocuments from inside a commit
// that holds an ancestor's lock.
func (s *Doc) cascadeNested(run func(func())) {
	for _, c := range s.GetSubdocs() {
		s.destroyChildNested(c, run)
	}
}

// destroyChildNested destroys c, a subdocument of s, from inside a commit
// that holds an ancestor's lock, as yjs's destroy() of c: c's own cascade
// first, while s's lock is free (a Load a callback makes then reports at
// once, in a transaction of s), then c's report in a transaction of s.
// s's lock is taken only with TryLock: when another goroutine holds it,
// the destroy (or, after the cascade, the report) waits in s's queue for
// whoever releases it, and finds the handle of c's reference then.
func (s *Doc) destroyChildNested(c *Doc, run func(func())) {
	c.subdocsMu.Lock()
	item := c.ref // kept when c was detached (an earlier cascade replaced it)
	c.subdocsMu.Unlock()
	// Work already waiting in s's queue (or running from it) goes first:
	// this destroy waits behind it and finds the reference's handle then.
	if s.lateBusy() || !s.mu.TryLock() {
		s.queueLate(lateEntry{sub: c, item: item, kind: lateDestroy})
		s.drainInto(run)
		return
	}
	// The registry copy the cascade walks can be older than the reference:
	// when c was replaced meanwhile (an earlier cascade's report ran), the
	// handle to destroy is the one the reference holds now.
	if item != nil {
		c.subdocsMu.Lock()
		gone := c.item != item
		c.subdocsMu.Unlock()
		if gone {
			if cur, _ := item.Content.DocHandle.(*Doc); cur != nil {
				c = cur
			}
		}
	}
	s.mu.Unlock()
	c.markDestroyed()
	c.cascadeNested(run)
	if !s.lateBusy() && s.mu.TryLock() {
		if v, ok := s.runReportLocked(c); ok {
			run(func() { panic(v) })
		}
	} else {
		s.queueLate(lateEntry{sub: c, item: item, kind: lateReport})
	}
	s.drainInto(run)
}

// lateBusy reports whether work waits in s's queue or runs from it.
func (s *Doc) lateBusy() bool {
	s.followMu.Lock()
	defer s.followMu.Unlock()
	return len(s.lateLoads) > 0 || s.lateDrainTok != 0
}

func (s *Doc) queueLate(e lateEntry) {
	s.followMu.Lock()
	s.lateLoads = append(s.lateLoads, e)
	s.followMu.Unlock()
}

// drainInto drains s's queue (the holder may have released the lock before
// an entry was queued) and records a callback panic of it with run.
func (s *Doc) drainInto(run func(func())) {
	if v, ok := s.drainLateLoads(); ok {
		run(func() { panic(v) })
	}
}

// runLateDestroy runs a lateDestroy or lateReport entry with d's lock
// held (it releases it).
func (d *Doc) runLateDestroy(e lateEntry) (v any, ok bool) {
	acc := &callbackPanics{}
	h := e.sub
	if e.item != nil {
		if cur, _ := e.item.Content.DocHandle.(*Doc); cur != nil {
			if e.kind == lateDestroy {
				// The reference's handle now: an earlier entry (a removal's
				// cascade before an echo's) may have replaced it.
				h = cur
			}
		}
	}
	if h == nil {
		d.mu.Unlock()
		return nil, false
	}
	if e.kind == lateDestroy {
		// A panic from ygo itself or a Goexit in the cascade must not
		// leave d locked; it goes on once d is unlocked.
		done := false
		func() {
			defer func() {
				if !done {
					d.mu.Unlock()
				}
			}()
			h.markDestroyed()
			h.cascadeNested(acc.run)
			done = true
		}()
	}
	if pv, pok := d.runReportLocked(h); pok {
		acc.v, acc.ok = pv, true
	}
	return acc.v, acc.ok
}

// runReportLocked reports c, a subdocument of d whose cascade ran,
// destroyed in a transaction of d whose write lock the caller holds (this
// releases it), and finishes c's own destroy; it returns the panic of the
// last callback that panicked. When c is no longer attached to d (a
// removal detached it meanwhile, and destroyed it), only c's finish is
// left to run.
func (d *Doc) runReportLocked(c *Doc) (v any, ok bool) {
	acc := &callbackPanics{}
	fresh, item := d.detach(c)
	if item == nil {
		d.mu.Unlock()
	} else {
		t := d.openLocked(nil)
		d.reportDetached(t, c, fresh, item)
		if pv, pok := t.commitHeld(false); pok {
			acc.v, acc.ok = pv, true
		}
	}
	// The end of c's own destroy, after the one its report's commit ran.
	c.finishOrQueue(acc.run)
	return acc.v, acc.ok
}

// finishOrQueue runs s's finish now, or, when work waits in s's queue
// (reports of a cascade that found s's lock held), after that work.
func (s *Doc) finishOrQueue(run func(func())) {
	s.followMu.Lock()
	if len(s.lateLoads) == 0 && s.lateDrainTok == 0 {
		s.followMu.Unlock()
		s.finish(run)
		return
	}
	s.lateLoads = append(s.lateLoads, lateEntry{sub: s, kind: lateFinish})
	s.followMu.Unlock()
	s.drainInto(run)
}

// finish runs the OnDestroy handlers and drops every listener.
func (s *Doc) finish(run func(func())) {
	// The handlers are taken before they run, so two finishes at once (a
	// removal and a Destroy on two goroutines) run each one once.
	s.handlersMu.Lock()
	hs := s.destroyHandlers
	s.destroyHandlers = nil
	s.handlersMu.Unlock()
	for _, h := range hs {
		run(func() { h.fn(s) })
	}
	// yjs destroy() ends with ObservableV2.destroy, which drops every
	// listener of the document; observers of its shared types stay.
	s.handlersMu.Lock()
	s.afterTxnHandlers, s.updateHandlers, s.updateV2Handlers, s.subdocsHandlers, s.destroyHandlers = nil, nil, nil, nil, nil
	s.listenerDrops.Add(1)
	s.handlersMu.Unlock()
}

// awaitLate waits until d's queue is empty, running what waits there.
// The caller holds no lock.
func (d *Doc) awaitLate(acc *callbackPanics) {
	for {
		d.followMu.Lock()
		n, draining := len(d.lateLoads), d.lateDrainTok != 0
		d.followMu.Unlock()
		if n == 0 && !draining {
			return
		}
		if draining {
			// Another goroutine runs the queue (an entry it took runs
			// until its callbacks returned): wait for it.
			time.Sleep(time.Millisecond)
			continue
		}
		// The holder drains the queue when it releases the lock.
		d.mu.Lock()
		d.mu.Unlock() //nolint:staticcheck // waiting for the holder to release
		if v, ok := d.drainLateLoads(); ok {
			acc.v, acc.ok = v, true
		}
	}
}
