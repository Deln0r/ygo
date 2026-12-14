# Scaling out

Several instances of the [server](server.md) behind a load balancer can
serve the same documents: two users connected to different instances
edit one document as if they were on one server, and see each other's
cursors. The instances exchange what their clients send through a
**backplane**, a publish/subscribe transport: each instance publishes
every update applied to a document and its clients' presence, and
applies what the others publish to its own copy, which it sends to its
own clients. Yjs updates can be applied in any order and more than once,
so a backplane only has to deliver each one at least once and never echo
it back to the instance that published it.

## Backplanes

- **In-process**: `backplane.NewMemory()` in the core, a hub for several
  servers in one process (tests, or one process serving several ports).
  Each server takes its own `hub.Conn()`.
- **NATS**: [`server/backplane/nats`](../server/backplane/nats), core NATS
  (at-most-once) or JetStream (resumes after a reconnect or a broker
  restart).
- **Redis**: [`server/backplane/redis`](../server/backplane/redis), Pub/Sub
  or Streams (resumes after a reconnect).

The NATS and Redis adapters are modules of their own, so the core keeps
no dependency on either client library. Their READMEs describe delivery
guarantees, options and limits. Any other transport works through the
three-method `backplane.Backplane` interface.

The example shows live delivery between two instances. It has no store,
which a real cluster needs (below): an instance that loads a document
later gets its state from the store, not from the backplane.

```go
package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/client"
	"github.com/Deln0r/ygo/server"
	"github.com/Deln0r/ygo/server/backplane"
)

func main() {
	hub := backplane.NewMemory()
	defer hub.Close()

	// Two server instances sharing the hub, as two machines share a broker.
	start := func() string {
		srv := server.New(server.Options{Backplane: hub.Conn()})
		ts := httptest.NewServer(srv.Handler())
		return "ws://" + strings.TrimPrefix(ts.URL, "http://")
	}
	urlA, urlB := start(), start()

	connect := func(url string) *client.Client {
		c, err := client.New(client.Options{URL: url, DocName: "plan"})
		if err != nil {
			panic(err)
		}
		if err := c.Connect(context.Background()); err != nil {
			panic(err)
		}
		return c
	}
	a, b := connect(urlA), connect(urlB)
	defer a.Close()
	defer b.Close()
	for !a.Synced() || !b.Synced() {
		time.Sleep(10 * time.Millisecond)
	}

	at, bt := ygo.NewText(a.Doc(), "t"), ygo.NewText(b.Doc(), "t")
	txn := a.Doc().WriteTxn()
	at.Insert(txn, 0, "via instance A")
	txn.Commit()

	read := func() string {
		r := b.Doc().ReadTxn()
		defer r.Close()
		return bt.String()
	}
	for deadline := time.Now().Add(5 * time.Second); read() == "" && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	fmt.Println(read())
}
```

```text
Output:
via instance A
```

## What a cluster needs

- **One shared store.** An update that arrives through the backplane is
  applied in memory only, never stored again: each edit is stored once,
  by the instance its client sent it to. A document an instance loads
  later comes from the store, so every instance must use the same
  [store](persistence.md) (a database all of them reach).
- **The same ygo version** on every instance.
- **Delivery that matches your tolerance.** A backplane that drops a
  message (core NATS, Redis Pub/Sub across a reconnect) leaves an
  instance's copy behind until it reloads the document from the store;
  the JetStream and Streams adapters resume delivery instead.
- **Client IDs for the server's own writes.** `Options.ClientIDBits`
  (32 to 53) widens the IDs the instances draw for their server-side
  writes (seeds keep stable IDs of their own; see
  [seeding](yserve.md#seeding-a-new-document-onseed)).

The `yserve` binary has no backplane option: embed the `server` package
to cluster. [examples/cluster](../examples/cluster) runs two servers
sharing documents and presence through a backplane.
