# Events

A document tells you what changed in two ways: **observers** on a shared
type describe the change in terms of that type (keys, a delta), and
**document handlers** hand you each committed transaction, as an update
to send to other replicas or as the transaction itself. Both fire for
local edits and for updates applied from peers.

## Observing a shared type

`Observe` registers a function that runs after every transaction that
changed the type; it returns a function that unsubscribes. The event
describes exactly that transaction's change:

- `MapEvent.Keys`: each changed key with its `Action` (`"add"`,
  `"update"` or `"delete"`) and, for an update or delete, the `OldValue`;
- `ArrayEvent.Delta` and `TextEvent.Delta`: a delta in the Quill format
  (`Retain`, `Delete`, `Insert`; text operations carry their attributes);
- `XmlEvent`: `Delta` for the children, `Keys` for the attributes whose
  value changed, and yjs's raw `ChildListChanged` / `AttributesChanged`.

```go
package main

import (
	"fmt"
	"sort"

	"github.com/Deln0r/ygo"
)

func main() {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "settings")
	t := ygo.NewText(d, "body")

	m.Observe(func(e *ygo.MapEvent) {
		keys := make([]string, 0, len(e.Keys))
		for k := range e.Keys {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Println("map", k, e.Keys[k].Action, e.Keys[k].OldValue)
		}
	})
	t.Observe(func(e *ygo.TextEvent) {
		for _, op := range e.Delta {
			switch {
			case op.Insert != "":
				fmt.Printf("text insert %q\n", op.Insert)
			case op.Delete > 0:
				fmt.Println("text delete", op.Delete)
			default:
				fmt.Println("text retain", op.Retain)
			}
		}
	})

	txn := d.WriteTxn()
	m.Set(txn, "theme", "dark")
	t.Insert(txn, 0, "hello")
	txn.Commit()

	txn = d.WriteTxn()
	m.Set(txn, "theme", "light")
	t.Insert(txn, 5, "!")
	txn.Commit()
}
```

```text
Output:
map theme add <nil>
text insert "hello"
map theme update dark
text retain 5
text insert "!"
```

The events match yjs's `YMapEvent`, `YArrayEvent`, `YTextEvent` and
`YXmlEvent`, checked against output captured from yjs.
`TextEvent.ReadDelta()` reads the delta as yjs's `event.delta` getter
does: it deletes the format markers it finds redundant, in a transaction
of its own, so a receiver that reads deltas ends where a yjs editor
binding ends; the `Delta` field changes nothing. Call it in the observer
itself, during the commit, and pass the result on: a first call after
the commit cleans up nothing and returns `Delta`, and every later call
returns what the first one did.

**Deep observers.** `ObserveDeep` on a Map, an Array, a Text (for the
types a peer embedded in it), an `XmlFragment` or an `XmlElement` also
fires for changes inside the types nested under it. It receives the
transaction's events as a list; each event's `Path` leads from the
observed type to the one that changed (keys and indexes).

## Rules inside a callback

Observers and document handlers run at the end of the commit, while the
document's write lock is held, in commit order. Inside one:

- do not open a transaction (`WriteTxn`, `ReadTxn`) on the same document:
  it would wait for the lock the commit holds;
- do not edit through the transaction being committed;
- do send, queue or record what you need, or schedule work for later.

A callback that panics does not stop the others or the rest of the
commit: every callback runs, the lock is released, and `Commit` then
re-raises the panic. yjs runs a type's observers the same way (through
`callAll`), but stops at the first throwing document listener (`update`,
`afterTransaction`); ygo goes on there too, so that a persistence or
relay handler registered later still gets the change.

## Updates for other replicas

`Doc.OnUpdate` hands you, for every transaction that changed the
document, a V1 update holding exactly that transaction's changes: the
bytes of yjs's `doc.on('update')`, with the exceptions listed under
[Compatibility](compatibility.md#known-differences). `OnUpdateV2` gives
the V2 form. An append costs a few bytes however long the document's
history is, so these are what a sync provider sends and what a store
appends to a log.

A transaction that changed nothing emits no update. An applied update
that changed formatted text can be followed by a second update, origin
nil, from the format cleanup yjs runs after such an update.

## Origins

Every transaction carries an **origin**: any value that identifies where
the change came from. A local edit has the origin nil unless you set
`txn.Origin`; `ApplyUpdateWithOrigin` (and `ApplyUpdateV2WithOrigin`)
apply a peer's update with the origin you give, and the handlers receive
it. A sync provider applies each peer's updates with an origin that
names the peer, and skips those in its handler, so it never sends a
peer's change back to it:

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

type peer struct{ name string }

func main() {
	fromServer := &peer{name: "server"}

	d := ygo.NewDoc()
	t := ygo.NewText(d, "t")
	var sent int
	d.OnUpdate(func(update []byte, origin any) {
		if origin == fromServer {
			return // the server has it: do not send it back
		}
		sent++
	})

	// A local edit: sent.
	txn := d.WriteTxn()
	t.Insert(txn, 0, "local ")
	txn.Commit()

	// An update from the server, applied with its origin: not sent.
	other := ygo.NewDoc()
	ot := ygo.NewText(other, "t")
	txn = other.WriteTxn()
	ot.Insert(txn, 0, "remote")
	txn.Commit()
	if err := ygo.ApplyUpdateWithOrigin(d, ygo.EncodeStateAsUpdate(other), fromServer); err != nil {
		panic(err)
	}

	fmt.Println(sent, len(t.String()))
}
```

```text
Output:
1 12
```

Use a pointer or a value of your own type as the origin, not a bare
string: two packages that both use `"server"` would skip each other's
updates. The [UndoManager](history.md#undo-and-redo) uses origins too:
by default it records only transactions whose origin is nil, which
includes plain `ApplyUpdate`, so apply peers' updates with an origin to
keep them out of the local undo history.

## After every transaction

`Doc.OnAfterTransaction` receives the committed transaction itself
(`*ygo.TransactionMut`): its `Origin`, whether it was `Local`, its
`BeforeState` and `AfterState` (the state vectors at its start and at
Commit; the difference is what it inserted), `DeletedIDs`, and the
changed types. Handlers fire in registration order, before the update
handlers. A handler may register or unsubscribe handlers, itself
included; the change applies from the next transaction.
