# Sync: updates, the sync protocol and awareness

Replicas of a document converge by exchanging **updates**. This page
covers the bytes: what an update is, what you can do with one without a
document, what a document does with an update it cannot use yet, the
y-protocols messages that carry updates between peers, and awareness
(presence). The [server](server.md) and the [client](client.md) do all
of this over WebSocket; read on if you carry updates yourself.

## Updates and state vectors

An **update** holds structs (inserted content, with the IDs of their
neighbours) and a delete set (ranges of IDs that were deleted). Applying
an update twice, or applying updates in any order, gives the same
document. Two encodings exist, as in yjs: **V1**, the one y-protocols and
most providers send, and **V2**, a column encoding that is usually
smaller. Every function has both forms (`EncodeStateAsUpdateV2`,
`ApplyUpdateV2`, `EncodeDiffV2`, `MergeUpdatesV2`, ...), and
`ConvertUpdateFormatV1ToV2` / `ConvertUpdateFormatV2ToV1` convert.

A **state vector** lists, per client ID, the clock up to which a replica
has that client's insertions. `EncodeStateVector(d)` writes a
document's; `EncodeDiff(d, sv)` returns the insertions `d` has beyond
`sv`, the whole delete set and what waits in its pending buffer
([Getting started](getting-started.md#catching-up-a-replica)).

## Updates without a document

The update-level utilities of yjs work on bytes, without building a
document: `MergeUpdates` (yjs `Y.mergeUpdates`), `DiffUpdate`
(`Y.diffUpdate`), `EncodeStateVectorFromUpdate`
(`Y.encodeStateVectorFromUpdate`) and `ParseUpdateMeta`
(`Y.parseUpdateMeta`). A server can keep a log of updates and hand a
client what it lacks without loading the document.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	var log [][]byte
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 7})
	d.OnUpdate(func(u []byte, _ any) { log = append(log, u) })
	t := ygo.NewText(d, "t")
	for _, s := range []string{"a", "b", "c"} {
		txn := d.WriteTxn()
		t.Insert(txn, t.Length(), s)
		txn.Commit()
	}

	merged, err := ygo.MergeUpdates(log) // one update for the whole log
	if err != nil {
		panic(err)
	}
	sv, err := ygo.EncodeStateVectorFromUpdate(log[0]) // a client that has the first change
	if err != nil {
		panic(err)
	}
	rest, err := ygo.DiffUpdate(merged, sv) // what that client lacks
	if err != nil {
		panic(err)
	}
	meta, err := ygo.ParseUpdateMeta(rest)
	if err != nil {
		panic(err)
	}
	fmt.Println(meta.From[7], meta.To[7])

	replica := ygo.NewDoc()
	if err := ygo.ApplyUpdate(replica, merged); err != nil {
		panic(err)
	}
	fmt.Println(ygo.NewText(replica, "t").String())
}
```

```text
Output:
1 3
abc
```

## Updates that arrive early

An update can depend on content the replica does not have yet: a struct
inserted next to one it never received. Such structs (and deletes of
unknown IDs) wait in the document's **pending buffer** until the update
they depend on arrives, then integrate, as in yjs. `HasPending` and
`Pending` report what waits, `MissingSV` is the state vector to ask a
peer with for what is missing, and `PendingUpdate` returns the waiting
content as one update (`EncodeDiff` and `EncodeStateAsUpdate` include it
too, as yjs's encoders do).

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	src := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
	t := ygo.NewText(src, "t")
	txn := src.WriteTxn()
	t.Insert(txn, 0, "first ")
	txn.Commit()
	first := ygo.EncodeStateAsUpdate(src)
	sv := ygo.EncodeStateVector(src)
	txn = src.WriteTxn()
	t.Insert(txn, t.Length(), "second")
	txn.Commit()
	second, err := ygo.EncodeDiff(src, sv)
	if err != nil {
		panic(err)
	}

	r := ygo.NewDoc()
	rt := ygo.NewText(r, "t")
	if err := ygo.ApplyUpdate(r, second); err != nil { // arrives before "first"
		panic(err)
	}
	fmt.Printf("%q %v %v\n", rt.String(), ygo.HasPending(r), ygo.Pending(r).MissingFor)
	if err := ygo.ApplyUpdate(r, first); err != nil {
		panic(err)
	}
	fmt.Printf("%q %v\n", rt.String(), ygo.HasPending(r))
}
```

```text
Output:
"" true [1]
"first second" false
```

## The sync protocol

Peers exchange updates in **y-protocols** messages, the format every
Yjs provider speaks:

- **step 1** carries the sender's state vector: "this is what I have";
- **step 2** answers it with an update holding what the asker lacks;
- **update** carries one live change.

Each side sends a step 1 when a connection opens and answers the other's
with a step 2; after that both send their changes as updates. Package
[`protocol`](../protocol) reads and writes these messages, the
y-websocket envelope that puts sync, awareness and auth messages on one
connection, and the Hocuspocus framing, for applications that carry them
over a transport of their own (a WebRTC data channel, a message bus, a
test pipe). Sync messages carry V1 updates. Over a byte stream, which
has no message boundaries, frame each message with `WriteRecord` /
`ReadRecord`.

```go
package main

import (
	"errors"
	"fmt"
	"log"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/protocol"
)

func main() {
	a := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
	b := ygo.NewDocWithOptions(ygo.Options{ClientID: 2})
	for d, s := range map[*ygo.Doc]string{a: "from a. ", b: "from b. "} {
		t := ygo.NewText(d, "notes")
		txn := d.WriteTxn()
		t.Insert(txn, 0, s)
		txn.Commit()
	}

	// What a peer does with each message it receives; returns the reply.
	receive := func(d *ygo.Doc, msg []byte) []byte {
		m, _, err := protocol.Read(msg)
		if err != nil {
			log.Fatal(err) // not a message: drop the connection
		}
		if m.Type != protocol.MessageSync {
			return nil // awareness and the rest: not shown here
		}
		reply, err := protocol.HandleSync(d, m.Sync, "peer")
		if errors.Is(err, protocol.ErrApply) {
			log.Print(err) // y-protocols logs these and goes on
		} else if err != nil {
			log.Fatal(err)
		}
		if reply == nil {
			return nil
		}
		return protocol.EncodeSyncMessage(reply)
	}
	// a's step 1 goes to b, b's step 2 comes back to a; then the other way.
	for _, p := range [][2]*ygo.Doc{{a, b}, {b, a}} {
		step2 := receive(p[1], protocol.EncodeSyncMessage(protocol.StartSync(p[0])))
		receive(p[0], step2)
	}

	ta, tb := ygo.NewText(a, "notes"), ygo.NewText(b, "notes")
	fmt.Println(ta.String() == tb.String(), ta.Length())
}
```

```text
Output:
true 16
```

`Doc.OnUpdate` then gives each local change to send, as
`protocol.EncodeSyncMessage(protocol.EncodeUpdate(update))`. `OnUpdate` runs with the document's write lock
held: stage the bytes there and send them from another goroutine, or a
peer that applies to the same document from its callback deadlocks.
[examples/peer-sync](../examples/peer-sync) runs peers over channels
with live forwarding, a late peer and an offline one.

To keep a replica in sync with a ygo server over plain HTTP requests
instead of a socket, see [sync over HTTP](yserve.md#sync-over-http)
(`client.HTTPSync` on the Go side).

## Awareness

**Awareness** is the presence channel next to a document: each client
publishes a small JSON state (a name, a cursor, a selection), and peers
see who is there. It is not part of the document's history: a state is
replaced by its owner's next one, and dropped when its owner removes it
or stops renewing it for the timeout (30 seconds by default). An
`Awareness` starts no timer of its own: a program that holds one renews
its local state (`RenewLocalState`) and drops outdated peers
(`SweepOutdated`) periodically, as the server and the Go client do. The
wire format is y-protocols' awareness message.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	alice := ygo.NewAwareness(1)
	bob := ygo.NewAwareness(2)

	if err := alice.SetLocalStateJSON(map[string]any{"name": "Alice", "cursor": 4}); err != nil {
		panic(err)
	}
	// alice sends her state; bob applies it.
	if _, err := bob.Apply(alice.EncodeLive(), "network"); err != nil {
		panic(err)
	}
	fmt.Println(string(bob.States()[1]))
}
```

```text
Output:
{"cursor":4,"name":"Alice"}
```

Awareness is independent of any document: pass the document's client ID
when you create it (`ygo.NewAwareness(d.ClientID())`). The server relays
awareness between the clients of a document, and across instances when
[scaled out](scaling.md); the [Go client](client.md) publishes yours
(`SetAwarenessState`) and renews it.
