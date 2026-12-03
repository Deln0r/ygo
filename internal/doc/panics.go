package doc

// callbackPanics records the panics of the user callbacks one Commit runs
// (observers and handlers of its transaction and of its follow-ups). As
// lib0's callAll runs every function and lets the last exception through,
// each callback still runs after another panicked, the commit and every
// follow-up finish, and Commit re-raises the last value, unwrapped, once the
// lock is released.
type callbackPanics struct {
	v  any
	ok bool
}

func (p *callbackPanics) run(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			p.v, p.ok = r, true
		}
	}()
	fn()
}

// RunCallback runs fn, a user callback of t's commit (an observer, an
// after-transaction, update or subdocs handler), so that a panic in it does
// not cut the commit short: it is recorded, the commit and its follow-ups
// go on, and the Commit that runs t re-raises it after releasing the lock.
// Outside a Commit, fn runs as it is.
func RunCallback(t *TransactionMut, fn func()) {
	root := t
	if t.opener != nil {
		root = t.opener
	}
	if root.panics == nil {
		fn()
		return
	}
	root.panics.run(fn)
}
