package doc

import (
	"testing"
	"time"
)

func catchPanic(f func()) (v any) {
	defer func() { v = recover() }()
	f()
	return nil
}

// TestWriteTxn_QueuedWorkPanic: work queued with QueueUnderLock that panics
// while a transaction opens does not leave the lock held, and the work
// queued after it still runs, at the next transaction.
func TestWriteTxn_QueuedWorkPanic(t *testing.T) {
	d := NewDoc()
	ran := 0
	QueueUnderLock(d, func(*TransactionMut) { panic("queued") })
	QueueUnderLock(d, func(*TransactionMut) { ran++ })
	if got := catchPanic(func() { d.WriteTxn() }); got != "queued" {
		t.Fatalf("recovered %v", got)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		txn := d.WriteTxn()
		txn.Commit()
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the lock is still held")
	}
	if ran != 1 {
		t.Fatalf("the work queued after the panicking one ran %d times, want 1", ran)
	}
}

// TestCommit_QueueClosedAfterACallbackPanic: after a commit whose callback
// panicked, no follow-up stays queued, the transaction is delivered, no
// later OpenFollowUp is let in, and the next commit runs as usual.
func TestCommit_QueueClosedAfterACallbackPanic(t *testing.T) {
	d := NewDoc()
	var kept *TransactionMut
	unsub := d.OnAfterTransaction(func(tx *TransactionMut) {
		kept = tx
		panic("after")
	})
	txn := d.WriteTxn()
	if got := catchPanic(txn.Commit); got != "after" {
		t.Fatalf("recovered %v", got)
	}
	unsub()
	d.followMu.Lock()
	queued := len(d.followUps)
	d.followMu.Unlock()
	if queued != 0 || !txn.delivered.Load() || Delivering(kept) {
		t.Fatalf("queued %d, delivered %v, delivering %v", queued, txn.delivered.Load(), Delivering(kept))
	}
	if f := OpenFollowUp(kept); f != nil {
		t.Fatal("a follow-up was let in after the commit")
	}
	next := d.WriteTxn()
	next.Commit()
}

// TestCommit_InternalPanicReleasesTheLock: a panic that is not a
// callback's (here work queued during the commit) goes on out of Commit,
// and the lock is released all the same.
func TestCommit_InternalPanicReleasesTheLock(t *testing.T) {
	d := NewDoc()
	txn := d.WriteTxn()
	QueueUnderLock(d, func(*TransactionMut) { panic("queued in the commit") })
	if got := catchPanic(txn.Commit); got != "queued in the commit" {
		t.Fatalf("recovered %v", got)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		next := d.WriteTxn()
		next.Commit()
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the lock is still held")
	}
}
