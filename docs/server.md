# The server

Package [`server`](../server) is a WebSocket sync server for ygo
documents, mounted as an `http.Handler` in your own Go program. It
speaks the y-websocket protocol, so `y-websocket` clients connect to it
unchanged, and the Hocuspocus protocol, for `@hocuspocus/provider` 2, 3
and 4. The [`yserve`](yserve.md) binary is this package behind command
line flags; read [yserve](yserve.md) to run a server without writing
Go, this page to embed one.

## Mounting it

`server.New` takes `Options` (the zero value is a working in-memory
server) and gives three handlers:

- `Handler()` serves y-websocket clients. The document is named by the
  URL path below the `ServeMux` pattern it is mounted on, slashes
  included: mounted at `/collab/`, `/collab/team-a/doc` is
  `team-a/doc`. `DocNameFn` names documents another way (behind another
  router, or a proxy that keeps a prefix). At a path with no document
  name it serves Hocuspocus too.
- `HocuspocusHandler()` serves Hocuspocus providers, which open one
  socket for many documents and name each document in their frames.
  Mount it on an exact path (`/collab`) next to `Handler()` on
  `/collab/`.
- `HTTPSyncHandler()` serves the same documents to clients that pull and
  push with plain requests ([sync over HTTP](yserve.md#sync-over-http)).

```go
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo/server"
)

func main() {
	srv := server.New(server.Options{
		OnConnect: func(connID, docName string, r *http.Request) error {
			if r.URL.Query().Get("token") != "secret" {
				return errors.New("no valid token")
			}
			return nil
		},
	})
	mux := http.NewServeMux()
	mux.Handle("/collab/", srv.Handler())
	ts := httptest.NewServer(mux)
	defer ts.Close()
	defer srv.Shutdown(context.Background())

	url := "ws://" + strings.TrimPrefix(ts.URL, "http://") + "/collab/team/doc"
	try := func(u string) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, _, err := websocket.Dial(ctx, u, nil)
		if err != nil {
			fmt.Println("dial:", err)
			return
		}
		defer c.CloseNow()
		_, _, err = c.Read(ctx) // the server's first sync message, or the close
		fmt.Println(websocket.CloseStatus(err) == websocket.StatusPolicyViolation)
	}
	try(url)                   // refused: closed with 1008 (policy violation)
	try(url + "?token=secret") // admitted: the server sends its sync step 1
}
```

```text
Output:
true
false
```

## Who may connect

Authentication is yours: the server calls your hooks and does what they
decide. There are three paths, one per kind of client.

- **y-websocket connections: `OnConnect`** (or `OnConnectContext`, which
  also attaches a value to the connection that its changes carry). It
  gets the upgrade request, so it can check a header, a cookie, a query
  token or the TLS state; an error closes the connection with 1008.
  `ReadOnly(docName, r)` makes a connection a viewer: its edits are
  dropped, it still receives updates and sends presence
  ([read-only connections](yserve.md#read-only-connections)).
- **Hocuspocus keys: `OnAuthenticateRequest`, `OnAuthenticate` or
  `OnAuthenticateContext`** check the token a provider sends for each
  document, and grant read-write or read-only; a denial sends
  `PermissionDenied` and keeps the socket for another try. `OnConnect`
  then runs once per key. The details, including the limits on what a
  socket may queue before it authenticates, are under
  [Coming from Hocuspocus](yserve.md#coming-from-hocuspocus).
- **HTTP sync requests: `OnHTTPRequest`** runs for every request, with
  whether it writes. The WebSocket hooks do not cover HTTP: without this
  hook `HTTPSyncHandler` refuses everything (403). Likewise a check on
  HTTP does not cover the WebSocket endpoint; `yserve`'s HTTP token is an
  example: it guards HTTP only.

`OriginPatterns` lists the browser origins allowed to open a WebSocket;
the default refuses every cross-origin browser connection, and `"*"`
allows all (development only).

## Hooks

| Hook | When it runs |
|---|---|
| `OnConnect` / `OnConnectContext` | a connection (or Hocuspocus key) is admitted to its document, before its sync |
| `OnDisconnect` / `OnDisconnectContext` | an admitted connection leaves |
| `OnLoadDocument` / `OnLoadDocumentContext` | a document is first loaded into memory, after the store's history: return an update to apply (it is not stored and re-applies on every load, so it must be the same bytes each time) |
| `OnSeed` | an admitted connection opened a document: return content for roots still empty ([seeding](yserve.md#seeding-a-new-document-onseed)) |
| `OnChange` / `OnChangeFrom` | an update was applied to a document; `OnChangeFrom` says who sent it ([who sent a change](yserve.md#who-sent-a-change)) |
| `OnServerWrite` | before each of the server's own writes (`Apply`, `ApplyUpdate`, seeds): an error refuses it |
| `OnStateless` | a Hocuspocus stateless message arrived |

Hooks run on the server's goroutines, concurrently across connections:
keep them fast. `OnLoadDocument` runs under the server's document
registry lock, which stalls every connection's admission while it runs:
it must not call back into the server (`Stats`, `Close`, opening a
document) or it deadlocks. `OnServerWrite` runs on the goroutine of the
call that writes. Package [`server/webhook`](../server/webhook) builds on
them to send a receiver written for Hocuspocus's webhook extension its
requests ([webhooks](yserve.md#webhooks-package-serverwebhook)).

## Documents in memory and in storage

A document is loaded when its first connection arrives: its history
from the `Store` when one is set (any [`persist.Store`](persistence.md)),
then the update `OnLoadDocument` returns, if that hook is set. Every applied update is appended to
the store. When the last connection leaves, the document's log is
compacted into one update and the document leaves memory; with
`DocIdleTimeout` it stays warm for that long, so a reconnect (a page
reload) is a map lookup. `FlushEvery` compacts after every N stored
updates as well. `VersionInterval` and `KeepVersions` keep periodic
named versions when the store keeps versions
([document history](yserve.md#document-history-versioning)). Without a
store, a document is lost once it leaves memory, and it stays in memory
while it has connections, while `DocIdleTimeout` keeps it after the last
one, or while an open `Document` holds it; a document a server write
changed stays until `CloseDocument` or `Close`, so the write is not
lost.

The server can change a document itself, resident or not: `Apply`,
`ApplyUpdate` and `OpenDocument`
([changing documents from the server](yserve.md#changing-documents-from-the-server)).
`Stats()` reports resident documents, idle ones and connections per
document.

## Limits

| Option | Default | What it bounds |
|---|---|---|
| `ReadLimit` | 4 MiB | one message from a client; a first sync of a larger document closes with 1009, so raise it above your largest document |
| `MaxConnsPerDoc` | 4096 (a negative value: none) | connections to one document |
| `MaxConns`, `MaxDocs` | none | connections, and documents resident at once; a client past a cap is refused |
| `MaxSendQueue`, `MaxSendQueueBytes`, `WriteTimeout` | see godoc | a client that falls behind its room is closed |
| `MaxAwarenessClients`, `MaxForeignAwarenessClients`, `AwarenessTimeout` | see godoc | presence entries per document |
| `IdleTimeout`, `AuthTimeout` | 60 s | a silent Hocuspocus socket, and one that never authenticates |

## Deployment

- **Behind a reverse proxy**, pass the WebSocket upgrade through
  (`Upgrade` and `Connection` headers) and give idle connections a
  timeout above 30 seconds: clients renew their presence every 15
  seconds, the Go client pings after 15 seconds of silence, and a
  y-websocket client that hears nothing for 30 seconds reconnects. TLS
  usually ends at the proxy; clients then dial `wss://`.
- **A path prefix** the proxy keeps (`/ws/doc`) is handled by mounting on
  a `ServeMux` at that prefix, or by `DocNameFn`
  ([yserve's `-path-prefix`](yserve.md#flags) does the same).
- **Stopping**: `Shutdown(ctx)` refuses new connections, closes the open
  ones with 1001 so clients reconnect elsewhere, runs their disconnect
  hooks and flushes every document
  ([stopping the server](yserve.md#stopping-the-server)). `Close` stops
  the server's work but leaves open connections working.
- **Several instances** behind a load balancer converge on the same
  documents through a backplane: see [Scaling](scaling.md).
- **Logs** go through `log/slog` (`Options.Logger`); every line and what
  is never logged is in [logging](logging.md).

[examples/collab-server](../examples/collab-server) wires the hooks,
limits, a SQLite store and a `/stats` endpoint;
[examples/collab-editor](../examples/collab-editor) serves a browser
editor using the stock yjs packages.
