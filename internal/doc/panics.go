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
	// Whether fn panicked is told by its not returning, not by the value
	// recover gives: panic(nil) gives nil under GODEBUG=panicnil=1. A
	// runtime.Goexit is not stopped by recover and never reaches the line
	// after the call, so it goes on.
	returned := false
	var v any
	func() {
		defer func() {
			if !returned {
				v = recover()
			}
		}()
		fn()
		returned = true
	}()
	if !returned {
		p.v, p.ok = v, true
	}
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
