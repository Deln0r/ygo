package ygo_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"

	ygo "github.com/Deln0r/ygo"
)

// catch runs f and returns what it panicked with, or nil.
func catch(f func()) (v any) {
	defer func() { v = recover() }()
	f()
	return nil
}

// usable fails t unless d takes a write transaction and a read
// transaction within a second: a panic in a commit callback used to leave
// the write lock held for good (Б21).
func usable(t *testing.T, d *ygo.Doc) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		// An after-transaction handler runs on an empty transaction too and
		// may panic again; that is not what this checks.
		_ = catch(func() {
			txn := d.WriteTxn()
			txn.Commit()
		})
		r := d.ReadTxn()
		r.Close()
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the document is still locked after the panic")
	}
}

func typeInto(d *ygo.Doc, name, s string) {
	txt := ygo.NewText(d, name)
	txn := d.WriteTxn()
	_ = txt.Insert(txn, txt.Length(), s)
	txn.Commit()
}

// editBoth types s into text "t" and sets m.k to s, in one transaction.
func editBoth(d *ygo.Doc, s string) {
	txt, m := ygo.NewText(d, "t"), ygo.NewMap(d, "m")
	txn := d.WriteTxn()
	_ = txt.Insert(txn, txt.Length(), s)
	m.Set(txn, "k", s)
	txn.Commit()
}

type sentinel struct{ name string }

// TestPanic_EveryCallbackKind: a panic from any callback of a commit goes
// on to the caller, unwrapped, and the document is free afterwards (Б21),
// for a local transaction and an applied update alike.
func TestPanic_EveryCallbackKind(t *testing.T) {
	kinds := map[string]func(d *ygo.Doc, v any){
		"observer": func(d *ygo.Doc, v any) {
			ygo.NewText(d, "t").Observe(func(*ygo.TextEvent) { panic(v) })
		},
		"deep observer": func(d *ygo.Doc, v any) {
			ygo.NewMap(d, "m").ObserveDeep(func([]any) { panic(v) })
		},
		"after transaction": func(d *ygo.Doc, v any) {
			d.OnAfterTransaction(func(*ygo.TransactionMut) { panic(v) })
		},
		"update": func(d *ygo.Doc, v any) { d.OnUpdate(func([]byte, any) { panic(v) }) },
		"update v2": func(d *ygo.Doc, v any) {
			d.OnUpdateV2(func([]byte, any) { panic(v) })
		},
	}
	for name, register := range kinds {
		for _, remote := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/remote=%v", name, remote), func(t *testing.T) {
				d := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
				v := &sentinel{name}
				register(d, v)
				var got any
				if remote {
					src := ygo.NewDocWithOptions(ygo.Options{ClientID: 2})
					editBoth(src, "hi")
					got = catch(func() { _ = ygo.ApplyUpdate(d, ygo.EncodeStateAsUpdate(src)) })
				} else {
					got = catch(func() { editBoth(d, "hi") })
				}
				if got != v {
					t.Fatalf("recovered %v, want the callback's own value", got)
				}
				usable(t, d)
				text := ygo.NewText(d, "t") // before the read transaction: it takes the lock
				r := d.ReadTxn()
				after := text.String()
				r.Close()
				if s := after; s != "hi" {
					t.Errorf("text %q after the panic, want %q", s, "hi")
				}
			})
		}
	}
}

// TestPanic_SubdocsHandler: the subdocs event is a callback of the commit
// too.
func TestPanic_SubdocsHandler(t *testing.T) {
	d := ygo.NewDoc()
	v := &sentinel{"subdocs"}
	d.OnSubdocs(func(ygo.SubdocsEvent) { panic(v) })
	m := ygo.NewMap(d, "m")
	got := catch(func() {
		txn := d.WriteTxn()
		m.SetDoc(txn, "sub")
		txn.Commit()
	})
	if got != v {
		t.Fatalf("recovered %v", got)
	}
	usable(t, d)
}

// TestPanic_TheOthersStillRun: after one callback panics, every other
// observer and handler of the commit runs (Б22), in yjs's order, and the
// update and the document are the ones a run without the panic gives.
func TestPanic_TheOthersStillRun(t *testing.T) {
	build := func(panicking bool) (log []string, update []byte, state []byte) {
		d := ygo.NewDocWithOptions(ygo.Options{ClientID: 7})
		a, b, m := ygo.NewText(d, "a"), ygo.NewText(d, "b"), ygo.NewMap(d, "m")
		a.Observe(func(*ygo.TextEvent) {
			log = append(log, "a1")
			if panicking {
				panic("a1")
			}
		})
		a.Observe(func(*ygo.TextEvent) { log = append(log, "a2") })
		b.Observe(func(*ygo.TextEvent) { log = append(log, "b") })
		m.Observe(func(*ygo.MapEvent) {
			log = append(log, "m")
			if panicking {
				panic("m")
			}
		})
		m.ObserveDeep(func([]any) { log = append(log, "m deep") })
		d.OnAfterTransaction(func(*ygo.TransactionMut) {
			log = append(log, "after1")
			if panicking {
				panic("after1")
			}
		})
		d.OnAfterTransaction(func(*ygo.TransactionMut) { log = append(log, "after2") })
		d.OnUpdate(func(u []byte, _ any) {
			log = append(log, "update1")
			update = append([]byte(nil), u...)
			if panicking {
				panic("update1")
			}
		})
		d.OnUpdate(func([]byte, any) { log = append(log, "update2") })
		got := catch(func() {
			txn := d.WriteTxn()
			_ = a.Insert(txn, 0, "x")
			_ = b.Insert(txn, 0, "y")
			m.Set(txn, "k", "v")
			txn.Commit()
		})
		if panicking && got != "update1" {
			panic(fmt.Sprintf("recovered %v, want the last panic", got))
		}
		return log, update, ygo.EncodeStateAsUpdate(d)
	}
	wantLog, wantUpdate, wantState := build(false)
	log, update, state := build(true)
	if fmt.Sprint(log) != fmt.Sprint(wantLog) {
		t.Errorf("calls %v\nwant  %v", log, wantLog)
	}
	if !bytes.Equal(update, wantUpdate) || !bytes.Equal(state, wantState) {
		t.Errorf("the update or the state differs from the run without panics")
	}
}

// TestPanic_FormatCleanupAsYjs: the cleanup after a remote update runs as
// yjs 13.6.33 runs it when observers throw (checked in yjs with the same
// documents): a text whose own observer panicked does not ask for it, even
// when a second listener of that text returned; a panicking
// after-transaction handler does not cancel it (yjs: the same for a deep
// observer); of two panics, the last goes on.
func TestPanic_FormatCleanupAsYjs(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(d *ygo.Doc, txt *ygo.Text, log *[]string)
		cleanup   bool
		recovered any
		calls     string
	}{
		{"no observer", func(*ygo.Doc, *ygo.Text, *[]string) {}, true, nil, ""},
		{"observer panics", func(_ *ygo.Doc, txt *ygo.Text, _ *[]string) {
			txt.Observe(func(*ygo.TextEvent) { panic("o1") })
		}, false, "o1", ""},
		{"first of two panics", func(_ *ygo.Doc, txt *ygo.Text, log *[]string) {
			txt.Observe(func(*ygo.TextEvent) { panic("o1") })
			txt.Observe(func(*ygo.TextEvent) { *log = append(*log, "second") })
		}, false, "o1", "[second]"},
		{"after transaction panics", func(d *ygo.Doc, txt *ygo.Text, log *[]string) {
			txt.Observe(func(*ygo.TextEvent) { *log = append(*log, "shallow") })
			d.OnAfterTransaction(func(*ygo.TransactionMut) { panic("after") })
		}, true, "after", "[shallow shallow]"},
		{"two panic, the last goes on", func(d *ygo.Doc, txt *ygo.Text, _ *[]string) {
			txt.Observe(func(*ygo.TextEvent) { panic("first") })
			d.OnAfterTransaction(func(*ygo.TransactionMut) { panic("last") })
		}, false, "last", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, ta, diff := boldBoth(t)
			var log []string
			c.setup(a, ta, &log)
			var updates []string
			a.OnUpdate(func(u []byte, o any) {
				if o == nil {
					updates = append(updates, fmt.Sprintf("cleanup %x", u))
				} else {
					updates = append(updates, "remote")
				}
			})
			got := catch(func() { _ = ygo.ApplyUpdateWithOrigin(a, diff, "remote") })
			if got != c.recovered {
				t.Errorf("recovered %v, want %v", got, c.recovered)
			}
			want := "[remote]"
			if c.cleanup {
				want = "[remote cleanup " + cleanupUpdate + "]"
			}
			if fmt.Sprint(updates) != want {
				t.Errorf("updates %v, want %s", updates, want)
			}
			if c.calls != "" && fmt.Sprint(log) != c.calls {
				t.Errorf("calls %v, want %s", log, c.calls)
			}
			usable(t, a)
		})
	}
}

// TestPanic_AfterTransactionBeforeUndoManager: an after-transaction
// handler that panics does not keep an UndoManager registered after it
// from capturing the transaction (a deliberate departure from yjs, whose
// event emitter stops at the first throwing listener).
func TestPanic_AfterTransactionBeforeUndoManager(t *testing.T) {
	d := ygo.NewDoc()
	d.OnAfterTransaction(func(*ygo.TransactionMut) { panic("early") })
	txt := ygo.NewText(d, "t")
	um := ygo.NewUndoManager(d, txt)
	defer um.Close()
	if got := catch(func() { typeInto(d, "t", "abc") }); got != "early" {
		t.Fatalf("recovered %v", got)
	}
	if !um.CanUndo() {
		t.Fatal("the UndoManager did not capture the transaction")
	}
}

// TestPanic_UndoThenRedo: a panic during an undo's commit leaves the
// manager routing the next steps right: the undone step is on the redo
// stack, a redo works, and a later edit is an undo step (r1 #2).
func TestPanic_UndoThenRedo(t *testing.T) {
	d := ygo.NewDoc()
	txt := ygo.NewText(d, "t")
	um := ygo.NewUndoManager(d, txt)
	defer um.Close()
	typeInto(d, "t", "abc")
	unsub := d.OnUpdate(func([]byte, any) { panic("during undo") })
	if got := catch(func() { um.Undo() }); got != "during undo" {
		t.Fatalf("recovered %v", got)
	}
	unsub()
	usable(t, d)
	if txt.String() != "" || !um.CanRedo() {
		t.Fatalf("after the undo: %q, CanRedo %v", txt.String(), um.CanRedo())
	}
	if !um.Redo() || txt.String() != "abc" {
		t.Fatalf("redo: %q", txt.String())
	}
	// The redo is an undo step again: a flag left set by the panicking
	// undo would route it back onto the redo stack.
	if !um.CanUndo() || um.CanRedo() {
		t.Fatalf("after the redo: CanUndo %v, CanRedo %v", um.CanUndo(), um.CanRedo())
	}
	um.StopCapturing()
	typeInto(d, "t", "d")
	if !um.Undo() || txt.String() != "abc" {
		t.Fatalf("a later edit is not an undo step: %q", txt.String())
	}
	// And the other way: a panic during a redo.
	unsub = d.OnUpdate(func([]byte, any) { panic("during redo") })
	if got := catch(func() { um.Redo() }); got != "during redo" {
		t.Fatalf("recovered %v", got)
	}
	unsub()
	if txt.String() != "abcd" || !um.CanUndo() {
		t.Fatalf("after the redo: %q, CanUndo %v", txt.String(), um.CanUndo())
	}
}

// TestPanic_PendingReleased: an update whose arrival releases a waiting one
// commits whole even when an observer panics: the document holds both, as
// a replay without the panic does, nothing waits, and applying again
// changes nothing.
func TestPanic_PendingReleased(t *testing.T) {
	src := ygo.NewDocWithOptions(ygo.Options{ClientID: 3})
	typeInto(src, "t", "ab")
	first := ygo.EncodeStateAsUpdate(src)
	sv := ygo.EncodeStateVector(src)
	typeInto(src, "t", "cd")
	second, _ := ygo.EncodeDiff(src, sv)

	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 4})
	if err := ygo.ApplyUpdate(d, second); err != nil {
		t.Fatal(err)
	}
	ygo.NewText(d, "t").Observe(func(*ygo.TextEvent) { panic("observer") })
	if got := catch(func() { _ = ygo.ApplyUpdate(d, first) }); got != "observer" {
		t.Fatalf("recovered %v", got)
	}
	usable(t, d)
	if ygo.HasPending(d) {
		t.Fatal("an update still waits")
	}
	want := ygo.NewDocWithOptions(ygo.Options{ClientID: 4})
	_ = ygo.ApplyUpdate(want, second)
	_ = ygo.ApplyUpdate(want, first)
	if !bytes.Equal(ygo.EncodeStateAsUpdate(d), ygo.EncodeStateAsUpdate(want)) {
		t.Fatal("the state differs from a replay without the panic")
	}
	before := ygo.EncodeStateAsUpdate(d)
	_ = catch(func() { _ = ygo.ApplyUpdate(d, first) })
	if !bytes.Equal(ygo.EncodeStateAsUpdate(d), before) {
		t.Fatal("applying again changed the document")
	}
}

// TestPanic_CommitTwice: a second Commit of a transaction whose first
// panicked does nothing, and does not panic again.
func TestPanic_CommitTwice(t *testing.T) {
	d := ygo.NewDoc()
	d.OnUpdate(func([]byte, any) { panic("once") })
	txt := ygo.NewText(d, "t")
	txn := d.WriteTxn()
	_ = txt.Insert(txn, 0, "x")
	if got := catch(txn.Commit); got != "once" {
		t.Fatalf("recovered %v", got)
	}
	if got := catch(txn.Commit); got != nil {
		t.Fatalf("second Commit panicked with %v", got)
	}
	usable(t, d)
}

// didPanic reports whether f panicked, whatever the value (panic(nil)
// recovers as nil under GODEBUG=panicnil=1).
func didPanic(f func()) (did bool) {
	returned := false
	func() {
		defer func() {
			if !returned {
				recover()
				did = true
			}
		}()
		f()
		returned = true
	}()
	return did
}

// TestPanic_NilPanic: panic(nil) from an observer is a panic too, under
// GODEBUG=panicnil=1, where recover gives nil: Commit raises it, and a
// text whose observer did it does not ask for the format cleanup. Run in a
// child process with that setting.
func TestPanic_NilPanic(t *testing.T) {
	if os.Getenv("YGO_PANICNIL_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPanic_NilPanic$", "-test.count=1")
		cmd.Env = append(os.Environ(), "YGO_PANICNIL_CHILD=1", "GODEBUG=panicnil=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child with GODEBUG=panicnil=1: %v\n%s", err, out)
		}
		return
	}
	d := ygo.NewDoc()
	ygo.NewText(d, "t").Observe(func(*ygo.TextEvent) { panic(nil) })
	if !didPanic(func() { typeInto(d, "t", "x") }) {
		t.Fatal("Commit returned normally after an observer's panic(nil)")
	}
	usable(t, d)

	a, ta, diff := boldBoth(t)
	ta.Observe(func(*ygo.TextEvent) { panic(nil) })
	var updates []string
	a.OnUpdate(func(_ []byte, o any) { updates = append(updates, fmt.Sprint(o)) })
	if !didPanic(func() { _ = ygo.ApplyUpdateWithOrigin(a, diff, "remote") }) {
		t.Fatal("ApplyUpdate returned normally after an observer's panic(nil)")
	}
	if fmt.Sprint(updates) != "[remote]" {
		t.Fatalf("updates %v: a text whose observer panicked asked for the cleanup", updates)
	}
}

// TestPanic_Goexit: runtime.Goexit in an observer ends the goroutine as it
// should (nothing after the edit runs) and leaves the document free.
func TestPanic_Goexit(t *testing.T) {
	d := ygo.NewDoc()
	ygo.NewText(d, "t").Observe(func(*ygo.TextEvent) { runtime.Goexit() })
	done := make(chan struct{})
	after := false
	go func() {
		defer close(done)
		typeInto(d, "t", "x")
		after = true
	}()
	<-done
	if after {
		t.Fatal("the goroutine went on after runtime.Goexit")
	}
	usable(t, d)
}
