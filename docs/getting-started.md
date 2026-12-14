# Getting started

This page takes you from an empty program to two documents that exchange
their changes. It assumes you know Go; it does not assume you know Yjs.

## Install

```bash
go get github.com/Deln0r/ygo                  # the core, Go 1.23 or later
go get github.com/Deln0r/ygo/persist/sqlite   # the SQLite store, a module of its own (Go 1.26)
```

The core module has one dependency, `github.com/coder/websocket`, used by
the server and the client. `persist/sqlite` (and with it the `yserve`
binary and the mobile SDK) is a separate module because it pulls in a
pure-Go SQLite build.

## Documents, shared types and transactions

A **document** (`*ygo.Doc`) holds named **shared types**: a `Map`, an
`Array`, a `Text` or an XML tree, each identified by its name in the
document (a *root*). Every change happens inside a **write transaction**:
open it with `WriteTxn`, make the changes, and `Commit`. Committing is
what makes the changes visible to observers and turns them into an update
for other replicas.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	d := ygo.NewDoc()
	settings := ygo.NewMap(d, "settings") // a handle to the root named "settings"

	txn := d.WriteTxn()
	settings.Set(txn, "theme", "dark")
	settings.Set(txn, "fontSize", int64(14))
	txn.Commit()

	fmt.Println(settings.Get("theme"), settings.Get("fontSize"), settings.Len())
}
```

```text
Output:
dark 14 2
```

Two rules keep a program out of trouble:

- **Make handles before opening a transaction.** `NewMap`, `NewArray`,
  `NewText` and the XML constructors take the document's write lock to
  find the root; called inside an open transaction on the same document
  they block forever. Inside a transaction, use `MapIn`, `ArrayIn`,
  `TextIn` and the other `*In` forms, which take the transaction instead.
- **Read under a transaction when another goroutine writes.** The read
  methods (`Get`, `String`, `ToSlice`, ...) take no lock. That is fine in
  a single goroutine; when a sync client applies remote updates in the
  background, read inside `d.ReadTxn()` ... `Close()`.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	d := ygo.NewDoc()
	notes := ygo.NewText(d, "notes") // before the transaction

	txn := d.WriteTxn()
	notes.Insert(txn, 0, "hello")
	// A root first used inside the transaction: MapIn, not NewMap.
	ygo.MapIn(txn, "meta").Set(txn, "author", "ada")
	txn.Commit()

	meta := ygo.NewMap(d, "meta") // outside any transaction again

	rtxn := d.ReadTxn()
	fmt.Println(notes.String(), meta.Get("author"))
	rtxn.Close()
}
```

```text
Output:
hello ada
```

## Two documents that converge

Each replica of a document is a `Doc` of its own. A replica's state goes
to another as an **update**: bytes in the Yjs V1 format (V2 is also
supported), the same bytes `Y.encodeStateAsUpdate` writes in JavaScript.
Applying updates in any order, any number of times, gives every replica
the same content.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	a := ygo.NewDoc()
	at := ygo.NewText(a, "t")
	b := ygo.NewDoc()
	bt := ygo.NewText(b, "t")

	// Each replica edits on its own...
	txn := a.WriteTxn()
	at.Insert(txn, 0, "hello")
	txn.Commit()
	txn = b.WriteTxn()
	bt.Insert(txn, 0, "world")
	txn.Commit()

	// ...then they exchange their state.
	if err := ygo.ApplyUpdate(b, ygo.EncodeStateAsUpdate(a)); err != nil {
		panic(err)
	}
	if err := ygo.ApplyUpdate(a, ygo.EncodeStateAsUpdate(b)); err != nil {
		panic(err)
	}
	fmt.Println(at.String() == bt.String(), len(at.String()))
}
```

```text
Output:
true 10
```

Which of the two words comes first is decided by the client IDs of the
replicas (below), the same way on every replica.

## Sending each change

Sending the whole state after every edit does not scale. `Doc.OnUpdate`
hands you each committed transaction as an update holding just that
transaction's changes (the bytes of yjs's `doc.on('update')`); forward
those, and apply what peers send:

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	a := ygo.NewDoc()
	at := ygo.NewText(a, "t")
	b := ygo.NewDoc()
	bt := ygo.NewText(b, "t")

	a.OnUpdate(func(update []byte, origin any) {
		// A network send in a real program; here, the other replica.
		if err := ygo.ApplyUpdate(b, update); err != nil {
			panic(err)
		}
	})

	for _, s := range []string{"one ", "two ", "three"} {
		txn := a.WriteTxn()
		at.Insert(txn, at.Length(), s)
		txn.Commit()
	}
	fmt.Println(bt.String())
}
```

```text
Output:
one two three
```

The handler runs at the end of the commit, with the document locked: it
must not open a transaction on the same document. A replica that also
receives updates applies them with an origin so its handler can skip
them instead of echoing them back; see [Events](events.md#origins).

## Catching up a replica

A **state vector** lists, for every client that wrote to a document, the
clock up to which the replica has its insertions (each insertion moves
its writer's clock on by its length). A replica that was away sends its
state vector; `EncodeDiff` answers with the insertions written after
those clocks, plus all of the document's deletions (a deletion does not
move the state vector, so the whole delete set goes along):

```go
package main

import (
	"fmt"
	"strings"

	"github.com/Deln0r/ygo"
)

func main() {
	server := ygo.NewDoc()
	st := ygo.NewText(server, "t")
	txn := server.WriteTxn()
	st.Insert(txn, 0, strings.Repeat("old ", 1000))
	txn.Commit()

	offline := ygo.NewDoc()
	ot := ygo.NewText(offline, "t")
	if err := ygo.ApplyUpdate(offline, ygo.EncodeStateAsUpdate(server)); err != nil {
		panic(err)
	}

	// The server moves on while the replica is away.
	txn = server.WriteTxn()
	st.Insert(txn, st.Length(), "and new")
	txn.Commit()

	diff, err := ygo.EncodeDiff(server, ygo.EncodeStateVector(offline))
	if err != nil {
		panic(err)
	}
	full := ygo.EncodeStateAsUpdate(server)
	if err := ygo.ApplyUpdate(offline, diff); err != nil {
		panic(err)
	}
	fmt.Println(strings.HasSuffix(ot.String(), "old and new"), ot.Length())
	fmt.Println(len(diff) < 30, len(full) > 4000)
}
```

```text
Output:
true 4007
true true
```

This exchange (state vector one way, the difference back, both ways at
once) is the Yjs sync protocol; the [server](server.md) and the
[client](client.md) run it for you, and [Sync](sync.md) describes it.

## Client IDs

Every replica writes under a **client ID**. By default a document draws a
random 32-bit ID, as yjs does. `Options.ClientID` fixes it (for tests;
two replicas must never write under one ID), and `Options.ClientIDBits`
draws wider random IDs, up to 53 bits as yrs does (JavaScript reads
integers exactly up to 2^53). When an update shows that another replica
writes under the document's ID, the document takes a new one at the end
of that transaction, as yjs does.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 42})
	fmt.Println(d.ClientID())

	wide := ygo.NewDocWithOptions(ygo.Options{ClientIDBits: 53})
	fmt.Println(wide.ClientIDBits())
}
```

```text
Output:
42
53
```

## Next

- [Shared types](shared-types.md): Map, Array, Text, XML and what values they hold.
- [Events](events.md): observing changes and updates, origins.
- [Sync](sync.md): updates, state vectors, the sync protocol and awareness.
- [Server](server.md) and [client](client.md): syncing over WebSocket.
