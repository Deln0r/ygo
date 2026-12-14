# The Go client

Package [`client`](../client) keeps a local document in sync with a
server over WebSocket: the Go counterpart of y-websocket's
`WebsocketProvider`, and, with `Options.Hocuspocus`, of Hocuspocus's
provider. It runs the sync handshake, sends local changes as they are
committed, applies the server's, exchanges awareness, and reconnects
with backoff until closed. It serves bots, command-line tools,
server-side agents, and the [mobile SDK](../gomobile/README.md), which
wraps it.

## Connecting

`New` takes the server URL and the document name; `Connect` starts the
connection loop and returns at once. For y-websocket servers (the ygo
server, `yserve`, the reference y-websocket server) the document name is
appended to the URL as its path.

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
)

func main() {
	// A ygo server on a local port, for the example.
	srv := server.New(server.Options{})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	url := "ws://" + strings.TrimPrefix(ts.URL, "http://")

	connect := func() *client.Client {
		c, err := client.New(client.Options{URL: url, DocName: "notes"})
		if err != nil {
			panic(err)
		}
		if err := c.Connect(context.Background()); err != nil {
			panic(err)
		}
		return c
	}
	a, b := connect(), connect()
	defer a.Close()
	defer b.Close()

	at := ygo.NewText(a.Doc(), "body") // handles before any transaction
	bt := ygo.NewText(b.Doc(), "body")
	txn := a.Doc().WriteTxn()
	at.Insert(txn, 0, "written on a")
	txn.Commit()

	// b applies the change on its own goroutine: read under a transaction.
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
written on a
```

`Options.Doc` syncs a document you already have; without it the client
makes one (`c.Doc()`). `OnSynced` reports each completed handshake
(`true`) and the loss of a synced connection (`false`); `Synced` reads
the same state.
`Close` stops the loop and closes the connection.

## Concurrency

While connected, the client commits the server's updates on its own
goroutines. So:

- read the document under `Doc.ReadTxn()`, as above: the read methods of
  the shared types take no lock;
- make shared-type handles (`ygo.NewText(c.Doc(), ...)`) outside any open
  transaction;
- keep `OnSynced`, `OnError` and the other callbacks fast, and do not
  call blocking `Client` methods from them; to close from one, use
  `go c.Close()`. `OnError` and `OnSynced` can run at the same time on
  different goroutines.

Local edits made while disconnected are not lost: each handshake diffs
against the server's state vector, so they go up, and what was missed
comes down.

## Hocuspocus servers

With `Hocuspocus: true` the client speaks the Hocuspocus protocol, for
`@hocuspocus/server` 2, 3 and 4 and for the ygo server's base endpoint.
The URL is dialed as given (the base URL, not the document's), and the
document name goes in every frame. `Token` (or `TokenFunc`, asked on each
connection and whenever the server asks again) is what the server's
`onAuthenticate` receives; `OnAuthenticated` reports the scope it
granted (`Scope`), a denied token ends in `ErrPermissionDenied`, and
`Unsynced` counts the updates the server has not yet confirmed.
`SendStateless` and `OnStateless` carry Hocuspocus's stateless messages.

```go
package main

import (
	"context"
	"log"

	"github.com/Deln0r/ygo/client"
)

func main() {
	c, err := client.New(client.Options{
		URL:        "wss://collab.example.com", // the server's base URL
		DocName:    "team/notes",
		Hocuspocus: true,
		Token:      "a token the server's onAuthenticate accepts",
		OnAuthenticated: func(scope string) {
			log.Println("authenticated:", scope)
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		log.Fatal(err)
	}
	defer c.Close()
	select {} // the application runs here
}
```

## Presence

The client publishes this replica's awareness state and keeps a view of
the others'. `SetAwarenessState` sets the local state (JSON, as
y-protocols uses) and sends it; `RemoveAwarenessState` clears it;
`c.Awareness()` gives the full [awareness](sync.md#awareness) view.
The client renews its state before peers time it out
(`AwarenessTimeout`, 30 seconds by default, the y-protocols value; do not
raise it above 30 seconds when JavaScript peers are in the room) and
drops a peer it has not heard from for `PeerTimeout`.

## Reconnecting and dead connections

The client reconnects after a jittered wait (half the current backoff
plus a random part of the other half) that grows from `MinBackoff` to
`MaxBackoff` (250 ms and 10 s by default). After a denied token, or a
`TokenFunc` that fails when a new connection authenticates, it waits at
least 30 seconds (or `MaxBackoff`, if longer), so it does not run the
server's `onAuthenticate` at the reconnect rate; a refresh the server
asks for that fails is reported (`OnError`, or the logger) and the
connection stays. A connection that died without
closing (a phone that changed networks, a NAT that dropped the mapping, a
server that hangs) is noticed by the liveness check: after
`LivenessTimeout` (30 seconds by default, as y-websocket) with nothing
read, no write progress and no answer to a ping, the client drops it,
`OnError` receives `ErrServerSilent` (or the read error, when the ping's
own write blocked and the connection closed first), and it reconnects.
Progress counts bytes, so a slow transfer is not cut. A negative
`LivenessTimeout` turns the check off; it is also off on js/wasm, where
the browser's WebSocket has no ping, and when `http.DefaultTransport` is
not an `*http.Transport`.

## Working offline

With `Options.LocalStore` the client is **offline-first**: `Connect`
loads the document from the store before any network, every change
(local or from the server) is stored, and the next handshake sends what
was edited offline. Any [`persist.Store`](persistence.md) works; the
pure-Go SQLite store in `persist/sqlite` is the usual one on a device.

```go
package main

import (
	"context"

	"github.com/Deln0r/ygo/client"
	"github.com/Deln0r/ygo/persist"
)

// connectOffline syncs "notes" with the server when it can reach it and
// keeps it in store, which on a device comes from
// sqlite.Open("notes.db") (github.com/Deln0r/ygo/persist/sqlite).
func connectOffline(store persist.Store) (*client.Client, error) {
	c, err := client.New(client.Options{
		URL:        "wss://collab.example.com",
		DocName:    "notes",
		LocalStore: store,
	})
	if err != nil {
		return nil, err
	}
	// The document is loaded from store before Connect returns.
	return c, c.Connect(context.Background())
}

func main() { _ = connectOffline }
```

[examples/offline-first](../examples/offline-first) appends to a shared
list with no server reachable and syncs it when one is.

## Over HTTP instead of a socket

`client.HTTPSync` syncs a document with a ygo server's
[HTTP endpoint](yserve.md#sync-over-http) by plain requests, for
programs that cannot keep a WebSocket open (scripts, serverless
functions, networks that drop WebSockets): each `Sync` pulls what the
server has and pushes what the document has, with an `ETag` so a pull of
an unchanged document costs a 304. [examples/http-sync](../examples/http-sync)
shows two peers and curl.
