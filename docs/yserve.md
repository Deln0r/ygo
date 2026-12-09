# yserve — self-hosted Yjs server in a single binary

yserve is a self-hosted Yjs sync backend in one binary. It speaks the
`y-websocket` protocol, so `y-websocket` clients connect to it unchanged
(checked with y-websocket 2.1 and 3.1). SQLite persistence and periodic
document versioning are built in.

Hocuspocus server support shipped in 1.37.0. Providers 2.15.3,
3.4.4 and 4.8.0 connect to the base URL, with the document name in their
configuration. See [Coming from Hocuspocus](#coming-from-hocuspocus).

**No Node. No Redis. No CGO.** Pure Go from the WebSocket accept loop
down to the SQLite pages (via `modernc.org/sqlite`), which is why the
Docker image is `FROM scratch` and the binary cross-compiles to the
targets `modernc.org/sqlite` supports (not wasm, AIX, DragonFly,
illumos, Plan 9, Solaris and some BSD and Linux ports).

## Quick start

```bash
CGO_ENABLED=0 go install github.com/Deln0r/ygo/cmd/yserve@latest   # fully static on Linux
yserve -addr :8080 -store data.db
```

or with Docker:

```bash
docker build -t yserve https://github.com/Deln0r/ygo.git
docker run -p 8080:8080 -v yserve-data:/data yserve
```

Point a `y-websocket` client at it:

```js
import * as Y from 'yjs'
import { WebsocketProvider } from 'y-websocket'

const doc = new Y.Doc()
const provider = new WebsocketProvider('ws://localhost:8080', 'my-document', doc)
```

Documents are addressed by the URL path, every segment kept, as in
y-websocket's reference server: `ws://localhost:8080/team-a/doc` is the
document `team-a/doc`. Behind a proxy that forwards a path prefix, pass it
as `-path-prefix`, so that with `-path-prefix /ws/`
`ws://host/ws/team-a/doc` is `team-a/doc` again.

## Limits

- **Hocuspocus.** Token refresh on an established key, server-initiated
  token requests and Redis cluster opcodes are not implemented. Close and
  reopen a key to change its token or scope. The Go backplane interface
  provides document and presence relaying between ygo instances.
- **Message size.** A client message larger than `-read-limit` (4 MiB
  by default) closes the connection with 1009, and the client
  reconnects and resends it in a loop. The first sync of a large
  document is one message. Set `-read-limit` above your largest
  document.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `-addr` | `:8080` | listen address |
| `-store` | (empty) | SQLite database path; empty = in-memory only |
| `-version-interval` | `0` (off) | capture a version of each changed document at this interval; requires `-store` |
| `-keep-versions` | `10` | keep at most N versions per document (0 = keep all) |
| `-path-prefix` | `/` | URL path the documents live under; the rest of the path is the document name |
| `-read-limit` | `0` (4 MiB) | max WebSocket frame the server reads per client, and max HTTP sync update; raise for large documents, `-1` = unlimited |
| `-awareness-timeout` | `0` (30s) | evict a presence entry after it is silent this long |
| `-max-awareness-clients` | `0` (4096) | cap distinct presence clients per room; `-1` = unlimited |
| `-max-conns-per-doc` | `0` (4096) | cap simultaneous WebSocket connections per document; `-1` = unlimited. A previously uncapped deployment serving a room with more than 4096 concurrent connections must set `-1` to preserve that behavior after upgrade. |
| `-max-docs` | `0` (unlimited) | cap distinct documents held in memory at once; guards against a peer opening many fabricated docNames. Defaults to unlimited because a global cap can break a large multi-tenant server. A connection that would exceed it is refused with WebSocket code 1013 (try again later), an HTTP sync request with 503; already-resident rooms are always admitted. |
| `-max-conns` | `0` (unlimited) | cap the total simultaneous WebSocket connections and HTTP sync requests across all documents; a server-wide ceiling complementing `-max-conns-per-doc`. Defaults to unlimited (a total-connection count scales with deployment size). A connection that would exceed it is refused with WebSocket code 1013 (try again later) before its room is created, an HTTP sync request with 503; established connections keep working. |
| `-write-timeout` | `0` (10s) | close a client once a write to it has waited this long (a client that does not read sees the connection drop, not a close code), or once a message has waited this long in its send queue (1013, "send queue stalled"): the client has fallen behind its room and resyncs when it reconnects |
| `-max-send-queue` | `0` (4096) | close a client when another of its room's messages arrives while this many wait in its queue (the one being written is not counted): with 1013, "send queue full", if it still reads, otherwise by `-write-timeout`; `-1` = unlimited. Each client has its own queue, so a slow one never delays the others |
| `-max-send-queue-bytes` | `0` (16 MiB, or 4x `-read-limit` when larger) | the same bound in bytes; a backlog threshold, not a message size limit; `-1` = unlimited |
| `-doc-idle-timeout` | `0` (unload at once); `1m` with `-http-sync` when not given | keep a document no client holds resident this long, counted from its last connection, write or load (HTTP reads do not extend it), so a reconnect or a poll within it reuses the copy and its `ETag`; an explicit `0` keeps unloading at once |
| `-max-idle-docs` | `0` (unlimited) | cap the documents kept resident with no connection; the oldest is unloaded first. Resident documents count toward `-max-docs` |
| `-origins` | (not given) | comma-separated browser origins allowed, as host patterns (`app.example.com`, `*.example.com`, with the port when it is not the default: `localhost:5173`) or `scheme://host` patterns. Not given: any origin for WebSocket (as before) and no CORS for HTTP sync. Given: those origins (and the server's own host) only, for WebSocket and HTTP, and HTTP sync answers CORS for them; given but naming none refuses to start |
| `-http-sync` | off | also serve sync over HTTP at the document URLs: a WebSocket request goes to the WebSocket handler, any other to HTTP sync (see [Sync over HTTP in yserve](#sync-over-http-in-yserve)) |
| `-http-sync-token` | (empty) | require `Authorization: Bearer <token>` for HTTP sync; with `-http-sync`, the `YSERVE_HTTP_SYNC_TOKEN` environment variable is read when the flag is not given. A token that is empty, begins with `-` (an unset variable before another flag) or holds anything but visible ASCII refuses to start. The WebSocket endpoint takes no token |
| `-http-sync-read-only` | off | refuse HTTP sync writes (POST, 403); WebSocket writes are unaffected |
| `-http-sync-open` | off | allow HTTP sync writes without a token on a non-loopback address, for when authentication happens in front of yserve. Without a token, `-http-sync-read-only` or this flag, writable HTTP sync starts only on a loopback address (`127.0.0.1`, `[::1]`, `localhost`) |
| `-webhook-url` | off | send the requests of Hocuspocus's webhook extension to this http or https URL (see "Webhooks in yserve" below). A URL with a user name or password is refused |
| `-webhook-events` | `change` | comma-separated: `change`, `connect`, `disconnect`, `create`, `update` |
| `-webhook-debounce` | 0 (2s) | pause after a change before its request; negative sends at every change |
| `-webhook-debounce-max-wait` | 0 (10s) | a change that comes this long after the first change still waiting sends their request at once, as Hocuspocus's `debounceMaxWait` does; a lone change waits `-webhook-debounce` |
| `-webhook-timeout` | 0 (10s) | time limit of each request |
| `-webhook-retries` | 0 (3) | times a failed change, update or disconnect request is sent again; `-1` sends once, as Hocuspocus does |
| `-webhook-request-headers` | off | send the client's request headers (cookies and `Authorization` included) in payloads, as Hocuspocus 2 and 3 did |
| `-webhook-close-timeout` | `10s` | at shutdown, how long the webhook may take to send what it holds |
| `-log-format` | `text` | `text` or `json` (`log/slog`) |
| `-log-level` | `info` | `debug`, `info`, `warn` or `error`; [docs/logging.md](logging.md) lists the server's lines and levels |

## Document history (versioning)

With `-version-interval 10m`, every document that changed in the last
ten minutes is captured as a named version, independent of the live
update log: log compaction never touches history, and pruning history
never touches live state. Restore is atomic.

Versions are managed programmatically via the
[`persist`](https://pkg.go.dev/github.com/Deln0r/ygo/persist) package:

```go
store, _ := sqlite.Open("data.db")
infos, _ := store.ListVersions(ctx, "my-document")          // metadata
docAt, _ := persist.LoadVersion(ctx, store, "my-document",  // inspect
    infos[0].ID, ygo.Options{})
_ = store.RestoreVersion(ctx, "my-document", infos[0].ID)   // roll back
```

## Protocol coverage

yserve serves y-websocket Sync, Awareness and QueryAwareness, and
Hocuspocus document-prefixed Sync, Awareness, Auth, Stateless, Close and
SyncStatus frames. Both protocols can edit the same document. Hocuspocus
keys are authenticated before the document is loaded; an unknown or denied
key cannot receive the room's broadcasts. For y-websocket clients, check
the upgrade request with `OnConnect`.

The CRDT engine underneath is byte-for-byte wire-compatible with
`yjs@13.6.33`, apart from a few Any values, verified by the cross-language fixture suite in CI (the count lives in README.md, where a CI check keeps it honest)
(see the [main README](../README.md)).

## Migrating from y-sweet

[y-sweet](https://github.com/jamsocket/y-sweet) self-hosters: note
that y-sweet speaks its own protocol and token scheme, so the move is
a client-side change from `@y-sweet/client` to `y-websocket`. Server-side,
documents transfer as regular Yjs updates: export each doc's state
(`Y.encodeStateAsUpdate` through any y-sweet client) and replay it
into yserve, or write the update blobs straight into the SQLite store
via the `persist` API.

## Coming from Hocuspocus

Point the provider at the base URL, without appending the document name:

```js
import * as Y from 'yjs'
import { HocuspocusProvider } from '@hocuspocus/provider'

const provider = new HocuspocusProvider({
  url: 'ws://localhost:8080',
  name: 'my-document',
  document: new Y.Doc(),
})
```

With `-path-prefix /ws/`, use `ws://localhost:8080/ws`. Providers strip
trailing slashes. When embedding the server, mount
`srv.HocuspocusHandler()` on an exact path such as `/collab`, and
`srv.Handler()` on `/collab/` for y-websocket documents.

Use `Options.OnAuthenticateRequest(r, docName, token)` to check a token
with request headers or cookies and return its read-only permission.
`OnAuthenticate(docName, token)` is the fallback; `ReadOnly` can impose
an additional restriction. These hooks run once for each newly admitted
key, as do `OnConnect` and `OnDisconnect`. A denied token gets
PermissionDenied, drops the key's pending frames, and leaves the socket
open for another attempt. With neither auth hook, a key can sync without
a token, including provider 2's no-token mode.

Multiple keys share one socket and send queue. `MaxConns` counts sockets,
including those with no admitted keys; `MaxConnsPerDoc` and
`Stats.Connections` count document keys. Pre-authentication buffering is
limited to 1000 messages, 5 MiB and 100 pending keys across the socket;
exceeding a limit closes it with 4205. `AuthTimeout` gives the socket
60 seconds to admit its first key, regardless of inbound traffic.
`IdleTimeout` closes a silent socket after 60 seconds with 4408. Both
are configurable through `server.Options`.

`Server.SendStateless(docName, payload)` broadcasts to the document's
Hocuspocus peers. A provider's CLOSE removes only its key; a socket error
or send-queue overflow disconnects all its keys. Provider 4's
`sessionAwareness` keys share document content while retaining their
individual routing keys and permissions.

Hocuspocus extensions are JavaScript; port them to Go callbacks and the
`persist.Store` interface when moving the server.

### Webhooks in yserve

Since 1.67.1, `-webhook-url` points yserve at a receiver written for Hocuspocus's webhook extension (`@hocuspocus/extension-webhook`; the package is described under "Webhooks" below):

```sh
YSERVE_WEBHOOK_SECRET=... yserve -store ygo.db -webhook-url https://app.example/hooks/yjs -webhook-events change,connect,disconnect,create
```

- **Signing.** Every request is signed (`X-Hocuspocus-Signature-256`) with the key in `YSERVE_WEBHOOK_SECRET`. There is no flag for it, because a flag shows in `ps`. Without the variable the key is empty: the requests still carry a signature, but the receiver cannot tell them from anyone else's, and yserve warns at start.
- **Request headers.** Payloads carry `requestHeaders: {}`, as Hocuspocus 4 sends them, so a client's cookies and `Authorization` (an HTTP sync token) do not reach the receiver. `-webhook-request-headers` sends them, as Hocuspocus 2 and 3 did. The upgrade URL's query parameters are always sent, in `requestParameters`, as every Hocuspocus version does.
- **connect.** A receiver that refuses (an answer other than 2xx) closes the client's WebSocket or Hocuspocus key with "Forbidden". HTTP sync requests do not send `connect`: guard them with `-http-sync-token`.
- **create.** When a client opens a document that is not in memory, the receiver is asked for its content, and each empty root its answer names is seeded from ProseMirror JSON. The request runs beside the client's first sync. So the client can see the document empty first, and then gets the seed as an update. A root the client writes first is not seeded. The seed is stored (with `-store`) and reported as a change. Only WebSocket and Hocuspocus connections seed, not HTTP sync.
- **Retries.** A failed change, update or disconnect request is sent again up to 3 times, so a receiver can get one twice; `-webhook-retries -1` sends once, as Hocuspocus does. A connect request is never sent again: the client is waiting on it.
- **Logs.** The receiver is logged by its origin only. A failed request's line names the kind of failure, never the URL (docs/logging.md).
- **Shutdown.** On SIGTERM yserve stops taking requests and closes every connection still open with 1001, as Hocuspocus's `destroy()` does (since 1.68.1; `Server.Shutdown`), so their disconnect requests are sent. Then, within `-webhook-close-timeout`, it sends the change and update requests still waiting for their debounce, and waits for those in flight. If the timeout cuts them, yserve exits 1.

## Embedding in your own Go backend

yserve is a thin flag-parsing wrapper around
[`server`](https://pkg.go.dev/github.com/Deln0r/ygo/server), which
mounts as a standard `http.Handler`:

```go
srv := server.New(server.Options{
    Store:           store,             // any persist.Store
    OriginPatterns:  []string{"app.example.com"},
    OnConnect:       checkRequest,      // reject at the upgrade
    VersionInterval: 10 * time.Minute,  // built-in history
    KeepVersions:    10,
})
mux.Handle("/collab/", srv.Handler())
```

This is the deployment shape a sidecar process cannot give you: the
sync server lives inside your existing Go monolith, sharing its
lifecycle, metrics, and auth.

### Read-only connections

`Options.ReadOnly` grants viewer access from the upgrade request. When
it returns true for a connection, the server drops that connection's
document updates (they reach neither the document nor other peers),
while still delivering updates to it and still accepting its awareness
(so a viewer sees edits and shows a cursor):

```go
srv := server.New(server.Options{
    ReadOnly: func(docName string, r *http.Request) bool {
        return r.URL.Query().Get("mode") == "view" // or a JWT claim, header, ...
    },
})
```

It is library-only by design: a per-request predicate cannot be a CLI
flag, so yserve exposes no equivalent option. A rejected edit is dropped
silently, so it remains in the client's local document; a read-only
client should disable editing in its UI (and reload or re-sync if it
edited anyway) to avoid diverging from the server. Server-side
enforcement is the backstop, not the client's only guard.

### Who sent a change

`OnChange(docName, update)` does not say who sent the update. `OnChangeFrom` gets a `server.Change` with the sender: the connection and its socket, its upgrade request, a value the application attached to the connection, or the origin of an HTTP sync POST or a server-side write. Attach the value with `OnConnectContext` (OnConnect returning it) or, for a Hocuspocus key whose token comes in the protocol, `OnAuthenticateContext`, which also renews it when the provider sends a new token:

```go
srv := server.New(server.Options{
    Store: store,
    // An authentication middleware in front of srv.Handler() put the user
    // in the request's context; carry it with the connection.
    OnConnectContext: func(ci server.ConnectInfo) (any, error) {
        user, ok := userFrom(ci.Request.Context())
        if !ok {
            return nil, errors.New("not signed in")
        }
        return user, nil
    },
    // Hocuspocus providers send their token in the protocol.
    OnAuthenticateContext: func(ai server.AuthenticateInfo) (server.AuthResult, error) {
        user, err := checkToken(ai.Token, ai.DocName)
        if err != nil {
            return server.AuthResult{}, err
        }
        return server.AuthResult{Context: user, ReadOnly: !user.CanWrite(ai.DocName)}, nil
    },
    OnChangeFrom: func(c server.Change) {
        // Sent by, not authored by: a client that reconnects re-sends items
        // other users made while it was away.
        audit.Record(c.DocName, c.Source, c.Context, len(c.Update))
    },
})
```

Since 1.62.0 a change is what an update changed in the server's document, and that is what the server sends on everywhere (connections, Store, Backplane, both hooks):

- An update the document already held is not a change. The SyncStep2 every client sends when it connects (its whole delete set, or two zero bytes) and an update delivered twice are not sent, stored, published or reported. A write made on the server's side (`ApplyUpdate`, an HTTP sync POST) is the exception for the Store: it is stored as received even then, and returns the Store's error, because its caller is told the write was stored.
- An update the document held in part is reported as the part it did not hold, so `len(c.Update)` is the size of the change, not of the message.
- The bytes are reported as given when the document had none of them (an edit just made, the usual update) or when part of them waits for content the server lacks.
- After an update that changed formatted text the server's document may run yjs's format cleanup. That deletion is reported as a change of its own with `Source` `SourceServer` and no connection fields: the server made it.

A renewed token that `OnAuthenticateContext` refuses closes that document key (PermissionDenied, then CLOSE). Frames that arrive for the key afterwards are dropped until the key is admitted again (a token accepted and `OnConnectContext` passed) or the client closes it. The provider keeps its document, so once it is authenticated again its sync sends the edits it made before the refusal, under the new token. `Change.Context` is nil for HTTP sync and server writes; read `Change.Request` (HTTP) or `Change.Origin` (`*server.ServerOrigin`) there. An update an instance received from the Backplane fires neither hook: it fired on the instance its client wrote to.

### Who wrote what (package attribution, Experimental)

Package [`attribution`](../attribution) (since 1.60.0) keeps, beside a document, which user inserted and deleted each item, in yjs 14's format (`IdMap`, here a `ContentMap` of inserts and deletes). With `OnChangeFrom` the server can stamp each change with its sender as it arrives. It follows the yjs 14 beta (14.0.0-16) and may change when yjs 14 is final; see the package documentation.

```go
type record struct {
    mu   sync.Mutex
    seen attribution.ContentMap // load the saved one (DecodeContentMap) on first use
}
var records sync.Map // document name -> *record

OnChangeFrom: func(c server.Change) {
    user, ok := c.Context.(*User)
    if !ok {
        // An HTTP sync POST, a server write, or the server's own format
        // cleanup after an update: attribute it as you see fit.
        return
    }
    now := float64(time.Now().UnixMilli()) // a JavaScript timestamp
    ins := []*attribution.Attribute{attribution.MustAttribute("insert", user.ID), attribution.MustAttribute("insertedAt", now)}
    del := []*attribution.Attribute{attribution.MustAttribute("delete", user.ID), attribution.MustAttribute("deletedAt", now)}
    v, _ := records.LoadOrStore(c.DocName, &record{})
    r := v.(*record)
    r.mu.Lock() // OnChangeFrom runs on each connection's goroutine
    defer r.mu.Unlock()
    stamp, err := attribution.Stamp(r.seen, c.Update, ins, del)
    if err != nil || (stamp.Inserts.IsEmpty() && stamp.Deletes.IsEmpty()) {
        return
    }
    r.seen = attribution.MergeContentMaps(r.seen, stamp)
    saveAttribution(c.DocName, attribution.EncodeContentMap(r.seen))
},
```

`Stamp` attributes only the IDs the record has not seen: a client that reconnects sends items others made while it was away, and those keep the stamp they have. Since 1.62.0 the server reports only what an update changed, so an update delivered twice is not reported at all, and items the server already had are not in `c.Update`; content that waited for a missing update is reported twice, as given when it arrives and again with the update that releases it, and keeps its first stamp. So the record says whose change carrying each item was stamped first, which for a live edit is its author. The order is the order of the `OnChangeFrom` calls. The server makes that call for a change only after it has broadcast the update and then stored it, flushed it when `FlushEvery` says so, published it on the Backplane and called `OnChange`, and any of these can take time: if alice's change waits there while bob reconnects with her edit, which he already received, bob's change can be stamped first and the items become bob's. Nothing in the server orders the stamps more strictly than that. The record and the update are stored separately, not in one write: a crash between the two loses the stamp of that change. `Stamp` refuses what ygo's update utilities refuse (legacy `ContentJSON`, a V2 string cut inside a surrogate pair). A renderer reads a range's attributes with `IdMap.Slice` and turns them into yjs's JSON form with `attribution.Attribution`.

### Webhooks (package server/webhook)

Since 1.63.0 the server can send its document events to an HTTP endpoint in the format of Hocuspocus's webhook extension (`@hocuspocus/extension-webhook`), so a receiver written for Hocuspocus works unchanged:

```go
wh, err := webhook.New(webhook.Config{
    URL:    "https://api.example.com/collab",
    Secret: os.Getenv("WEBHOOK_SECRET"),
    Events: []webhook.Event{webhook.Connect, webhook.Change, webhook.Disconnect},
})
if err != nil {
    log.Fatal(err)
}
srv := server.New(wh.Options(server.Options{Store: store}))
// On shutdown: stop taking connections (http.Server.Shutdown), close each
// document with force so its connections leave through the hooks, close
// the server, then the webhook, which sends what is waiting:
//   for _, d := range srv.Stats().Docs { srv.CloseDocument(ctx, d.Name, true) }
//   srv.Close(ctx); wh.Close(ctx)
```

Each request is a POST of `{"event": ..., "payload": {...}}` signed with `X-Hocuspocus-Signature-256: sha256=<hex HMAC-SHA256 of the body>`; `webhook.VerifySignature` checks it in a Go receiver.

- `change` carries the document, by default as Hocuspocus's TiptapTransformer writes it (`{"default": {"type": "doc", "content": [...]}}`, one entry per root), with the context and request of the connection that made the last change. It goes once a document's changes have paused for `Debounce` (2 s), at the latest `DebounceMaxWait` (10 s) after the first. The document is read when the request goes, from the copy the change was made to, so a document whose last client left meanwhile is still sent. `Transformer` writes another form.
- `connect` goes while a connection is admitted. An answer that is not 2xx, or longer than 1 MiB, refuses it (y-websocket: close 1008; Hocuspocus: PermissionDenied "Forbidden"). A JSON object answer becomes the connection's context, merged with what your own `OnConnectContext` returns (your keys win).
- `disconnect` goes when a connection leaves, with its context.
- `update` (ygo's own) carries the V1 updates of a change window, merged into one, base64.
- `create` (since 1.66.0) goes when a document becomes resident and its first WebSocket or Hocuspocus connection is admitted (after `connect` and your hooks accepted it). The answer seeds the document: for each key of a JSON object answer (or each index of an array), a root that is still empty gets the value's ProseMirror JSON, read against the StarterKit schema as Hocuspocus's TiptapTransformer reads it (`Schema` for another, `ToYdoc` for another conversion). A failed request or a field that does not convert is logged; the document goes on.

Where it departs from Hocuspocus 4: `requestHeaders` holds the upgrade request's headers as Hocuspocus 2 and 3 sent them, cookies included (Hocuspocus 4 sends `{}`; `NoRequestHeaders` does too); a failed request (network, timeout, 429, 5xx) is sent again after 1, 2 and 4 seconds, the same bytes, unless a newer change of the document waits (a failed update is sent again before the updates behind it); a document's requests go one at a time, and after a failure its next one waits too; the format cleanup the server's document runs after a change does not replace that change's context in the window. `create` runs beside the first connection's sync, not before it: a client that syncs while the request runs sees the document empty and gets the seed as an update, and a root a client writes first is not seeded. The seed is stored and reported to `OnChange` (Hocuspocus stores it with the next change and reports none), its items take a client ID derived from their bytes (Hocuspocus draws a random one), so two instances seeding one document from the same answer hold one copy, and HTTP sync does not seed. In a cluster each instance sends the changes its own clients, writes and cleanups made, with its copy of the document; two instances' requests reach the receiver in any order.

### Seeding a new document (`OnSeed`)

Since 1.66.0 `Options.OnSeed` fills a document that became resident, once per residency, when its first WebSocket or Hocuspocus connection is admitted (after `OnConnectContext` / authentication accepted it, so a refused client never seeds). It gets the connection's request and context and a read-only view of the document, runs on a goroutine of its own outside the server's locks, and returns one V1 update per root:

```go
srv := server.New(server.Options{
    OnSeed: func(ctx context.Context, info server.SeedInfo) ([]server.Seed, error) {
        content, err := loadTemplate(ctx, info.DocName) // a V1 update of a document holding root "default"
        if err != nil {
            return nil, err
        }
        return []server.Seed{{Root: "default", Update: content}}, nil
    },
})
```

Each seed is applied as a server write (stored, sent, published, reported to `OnChange`, passed to `OnServerWrite` as `Op: "seed"`) only if its root is still empty, and only to the same residency: a result that comes after the document was let go, or after `Close` began, is dropped. Connections do not wait for it. Unlike `OnLoadDocument`, the seed is stored, so it need not be deterministic; for two instances of a cluster seeding one new document, give its items IDs that do not change between them (package `server/webhook` derives them from the bytes) or they hold both copies.

An error or panic of the hook, and a seed that does not decode, are logged (`seed failed`); a hook that panics during a seed's write (`OnServerWrite`, `OnChange`, the Store, the Backplane), or a Store whose `Flush` panics when the seeds let the document go, is logged as `panic applying a seed`, and the next seed goes on. The webhook's `create` wraps an application `OnSeed`: the webhook's seeds come first, and the application's hook reads the document with them in it (`DocRef.Seeded`, a private copy), as Hocuspocus's configured hook sees what its extensions loaded.

### Changing documents from the server

Since 1.52.0 server code can change a document the way a client does. The
write is applied to the server's copy, queued to every connection of the
document (y-websocket and Hocuspocus, read-only viewers included), stored,
published on the Backplane and reported to `OnChange`:

```go
// One transaction; roots through the *In accessors.
update, err := srv.Apply(ctx, "doc-42", func(txn *ygo.TransactionMut) error {
    ygo.MapIn(txn, "meta").Set(txn, "status", "published")
    return nil
})

// An update from elsewhere (a job, another system): checked, applied, sent.
err = srv.ApplyUpdate(ctx, "doc-42", update)

// Hold a document open across several writes and reads.
d, err := srv.OpenDocument(ctx, "doc-42")
state, _ := d.State() // the server's copy as one V1 update
d.Close()

// Take a document out of the server: refused while clients are connected
// unless forced, which closes with 1001 its y-websocket connections and the
// Hocuspocus sockets holding it (their other documents reconnect). It waits
// for every open Document on it to be closed, so do not call it while
// holding one.
err = srv.CloseDocument(ctx, "doc-42", true)
```

- A document no client holds is loaded for the call as a connection would load
  it (Store, then `OnLoadDocument`, counted against `MaxDocs`), then evicted or
  parked as after a last disconnect. On a server without a Store, a document a
  server write changed stays resident until `CloseDocument` or `Close`, so the
  write is not lost.
- `ApplyUpdate` applies the update to the server's document as well as sending
  it, so a client that connects later gets it in its sync. What is sent is what
  the update changed: nothing, and no error, when the document already held it.
  The Store is given the bytes as received either way, since the caller is told
  the write was stored: a write that changes nothing can still return
  `ErrNotStored` (HTTP sync answers 500). After `ErrNotStored`, call it again
  with the same update: while the Store lacks something the document holds, a
  server write (`Apply` included, also one that changes nothing) stores the
  whole document besides its own bytes, and returns nil only once that
  succeeded.
- The transaction of each write has a new `*server.ServerOrigin` as its origin.
  `fn` runs under the document's write lock: it must not call the server for the
  same document or wait on its clients. Edits made before `fn` returns an error
  or panics are committed and sent all the same.
- `Options.OnServerWrite` sees each write before it happens and can refuse it
  (`ErrWriteRefused`).
- `Close` waits, within its context, for open Documents and writes in progress,
  and the document API (Documents opened before it included) returns
  `ErrServerClosed` after it. It also drops documents retained without a Store.
- A forced `CloseDocument` closes a whole Hocuspocus socket, because only the
  socket's own read loop may release its documents (a frame it is handling
  could otherwise land on the closed copy); the provider reconnects and
  re-attaches the socket's other documents. Closing one document with a CLOSE
  message, as Hocuspocus's `closeConnections` does, is not offered: provider
  2.15 throws on it, and providers 3.4 and 4.8 stop syncing that document until
  the application detaches and re-attaches it.
- Do not call `CloseDocument` from a hook for a document the hook's own
  connection holds (any document of a Hocuspocus socket, or a y-websocket
  connection's own document in `OnConnect`): it waits for that connection to
  be released, which happens after the hook returns, so it returns only when
  its context ends. Call it on its own goroutine.
- A Store error after the write was applied and sent comes back wrapped in
  `ErrNotStored`.

### Stopping the server

Since 1.68.0 `Server.Shutdown(ctx)` stops a server as Hocuspocus's `destroy()` does:

```go
httpSrv.Shutdown(ctx) // stop taking requests (hijacked WebSockets stay open)
if err := srv.Shutdown(ctx); err != nil {
    log.Print(err) // a ctx that ended first, or server.ErrFlushFailed
}
```

It refuses new WebSocket and Hocuspocus connections, new keys and HTTP sync requests (503), closes every open WebSocket with 1001, waits for their disconnect hooks (a webhook sends their `disconnect` requests) and for the HTTP sync requests running, then does what `Close` does: seeds, server operations, outboxes, flushes, the Backplane. When ctx ends first it returns, and the rest goes on; a later call returns the result. A final flush that failed is `server.ErrFlushFailed`. `Close` alone still leaves open connections working, for a process that keeps running.

A document load in progress (the Store's, and `OnLoadDocumentContext`, since 1.69.0) is told to stop when Shutdown begins: if it then fails, its connection is refused (1001), its HTTP request answered 503, its `OpenDocument` given `ErrServerClosed`; if it succeeds anyway, its connection is refused at admission. `OnLoadDocument`, which takes no context, and a hook that ignores its context are waited for. For a cluster, `Options.ClientIDBits` (32 to 53) widens the client IDs the server's own writes draw, as yrs's 53-bit ones.

### Sync over HTTP

Since 1.54.0 `HTTPSyncHandler` serves the server's documents to clients that
pull and push updates with plain requests: cron jobs, serverless functions,
clients behind proxies that drop WebSockets, scripts. It serves the same
documents as the WebSocket handlers, so an HTTP write reaches the WebSocket
clients of the document at once, and their edits are in the next pull.

```go
srv := server.New(server.Options{
    Store: store,
    // Required: the WebSocket hooks do not cover HTTP requests.
    OnHTTPRequest: func(r *http.Request, docName string, write bool) error {
        if !validToken(r.Header.Get("Authorization"), docName, write) {
            return &server.HTTPError{Status: http.StatusUnauthorized, Message: "bad token"}
        }
        return nil
    },
    DocIdleTimeout: time.Minute, // keeps polled documents resident (ETags)
})
mux.Handle("/collab/", srv.Handler())
mux.Handle("/sync/", srv.HTTPSyncHandler()) // /sync/<doc>
```

- `GET /sync/<doc>?sv=<base64 state vector>` returns the document's update
  for a client at that state vector (the whole document without `sv`), with
  its pending updates, the bytes a sync step 2 carries; `v=2` returns V2. The
  `Ygo-State-Vector` header is the server's state vector (base64) at that
  moment.
- `POST /sync/<doc>` with `Content-Type: application/octet-stream` and one V1
  update as the body applies it as a client's update: every connection gets
  it, the Store stores it, the Backplane publishes it, `OnChange` sees it; the
  transaction's origin is a `*server.HTTPOrigin`. With `?sv=`, the response
  is 200 with the document's update for that state vector after the write
  (push and pull in one request), else 204.
- Every response carries an `ETag` naming the document's revision. A GET
  with `If-None-Match` set to the last one returns 304 with no body when the
  document has not changed since. A tag belongs to one loaded copy of the
  document: without `DocIdleTimeout`, a document no client holds is loaded
  for each request and every poll is a 200.
- `sv` is base64, standard or URL-safe, padded or not.

From JavaScript, with yjs and `fetch`:

```js
const b64 = (u8) => btoa(String.fromCharCode(...u8))
const unb64 = (s) => Uint8Array.from(atob(s), (c) => c.charCodeAt(0))

const sv = b64(Y.encodeStateVector(doc))
const res = await fetch(`/sync/doc-42?sv=${encodeURIComponent(sv)}`)
Y.applyUpdate(doc, new Uint8Array(await res.arrayBuffer()))
const serverSV = unb64(res.headers.get('Ygo-State-Vector'))
await fetch('/sync/doc-42', {
  method: 'POST',
  headers: { 'Content-Type': 'application/octet-stream' },
  body: Y.encodeStateAsUpdate(doc, serverSV),
})
```

From Go, `client.HTTPSync` does both and remembers what it last sent and
received:

```go
s := &client.HTTPSync{URL: "https://example.com/sync/doc-42", Header: authHeader}
defer s.Close()
changed, err := s.Sync(ctx, d) // pull, then push only what the server lacks
```

- `OnHTTPRequest` runs for every request before its body is read or its
  document loaded; without it every request is 403. `ReadOnly` applies:
  a read-only request may GET but not POST.
- A browser's `Origin` must be the request's host or match `OriginPatterns`,
  as for WebSocket upgrades, and POST needs `application/octet-stream`,
  which a cross-site form cannot send. CORS headers are not set: wrap the
  handler in your CORS middleware to serve other origins (expose
  `Ygo-State-Vector` and `ETag` to their scripts).
- A POST body is limited by `ReadLimit` (413), each request holds one of
  `MaxConns` from before its body is read until it ends (a POST refused
  before then closes the connection), and `MaxDocs` applies (503 with
  `Retry-After`).
  A GET of a document that is not resident and holds nothing does not keep
  it resident, so made-up names do not fill `MaxDocs`.
- Names are taken as for WebSocket requests (`DocNameFn`); HTTP refuses an
  empty name, invalid UTF-8, control characters and names over 1,024 bytes.
- POST takes V1 only; convert V2 first (`ygo.ConvertUpdateFormatV2ToV1`).
- A Store error after the update was applied and sent is a 500 that says so.
  Updates are idempotent, so a retry is safe, but `OnChange` sees it again.

### Sync over HTTP in yserve

`yserve -http-sync` serves HTTP sync at the documents' own URLs: a WebSocket
request goes to the WebSocket handler (y-websocket or Hocuspocus), any other
request to `HTTPSyncHandler`, so `ws://host/team/doc` and
`http://host/team/doc` are one document. Under `-path-prefix /ws/` that is
`http://host/ws/team/doc`; the bare prefix (`/ws`) stays the Hocuspocus
endpoint. A request carrying `Sec-WebSocket-Key` or `Sec-WebSocket-Version`
counts as WebSocket even when a proxy dropped its `Upgrade` header, so it
gets the WebSocket handler's answer, not a document.

```sh
YSERVE_HTTP_SYNC_TOKEN=... yserve -store ygo.db -http-sync
curl -H "Authorization: Bearer $YSERVE_HTTP_SYNC_TOKEN" http://localhost:8080/team/doc
```

- **The token guards HTTP only.** The WebSocket endpoint on the same URLs
  takes no token, so anyone who can reach the server can still read and write
  over WebSocket; yserve says so at start. Put yserve behind something that
  authenticates both, or embed the `server` package with your own hooks.
- **HTTP writes need a token by default.** Writable HTTP sync without a
  token serves only on a loopback address (`-addr 127.0.0.1:8080`), judged by
  the address the listener actually bound, so a hosts file that maps
  `localhost` elsewhere is refused too. On any other address yserve refuses
  to start unless it has a token, `-http-sync-read-only`, or
  `-http-sync-open` (authentication happens in front of it: a proxy, a
  private network). This covers HTTP sync only: the WebSocket endpoint on the
  same URLs still takes anonymous writes, and the default `-addr` is still
  every interface. Without a token yserve warns that HTTP sync is open. A
  token given empty (flag or environment) refuses to start.
- **In a container** the loopback exemption does not help: a port published
  with `-p` reaches the container's interface, not its loopback. Give yserve
  a token there, or `-http-sync-open` behind an authenticating proxy. On a
  host, a loopback bind behind a proxy on the same host is as open as that
  proxy.
- **Without `-store`** a document written over HTTP stays in memory, and
  holds a `-max-docs` slot, until the server stops (a write is never
  dropped), so anonymous writers could fill the server: writable HTTP sync
  without `-store` needs a token (or `-http-sync-read-only`).
- **Limits.** `-max-docs` and `-max-conns` apply to HTTP requests too
  (503 with `Retry-After`). A request has 10 seconds to send its headers,
  and a request body that sends nothing for 30 seconds is refused with 408
  (a slow but steady upload goes through; the response is not timed). A
  refused request closes its connection without waiting for its body.
- **Browsers** need `-origins`: then HTTP sync answers the CORS preflight
  (methods GET and POST; headers `Authorization`, `Content-Type`,
  `If-None-Match`) and exposes `ETag` and `Ygo-State-Vector`. Without it,
  HTTP sync is for scripts and servers, not browser pages on another origin.
- **Paths.** Under a prefix the router redirects paths with `//` or dot
  segments; at the root `team//doc` is its own document. `prefix/` alone is
  not a document over HTTP (400).

## Operational notes

- **Single-writer storage.** SQLite serializes writes at the file
  lock; run one yserve per database file. Horizontal multi-node relay
  is not available in this binary: embed the `server` package with a
  backplane, or put a sticky-session load balancer in front and shard
  documents by path.
- **Graceful shutdown.** On SIGINT/SIGTERM (since 1.68.1) yserve stops
  accepting connections, closes the WebSockets still open with 1001
  (going away) so clients reconnect elsewhere, waits for their disconnect
  hooks, and flushes every open document's update log into a single
  compacted snapshot before exit. Each step has its own budget: 5 seconds
  for HTTP requests to end, 10 for the server's `Shutdown`, then
  `-webhook-close-timeout` for the webhook. A step that runs out exits 1;
  what it had not finished (a slow close handshake or flush, a disconnect
  hook still running) may not complete, and its webhook requests may not
  be sent.
- **`ygo-server`** is the deprecated former name of this binary; it
  still builds and runs and takes the log flags, but other new flags land
  in yserve only.
- **Logs.** Lines go to stderr through `log/slog` (`-log-format`,
  `-log-level`); what still goes through the standard `log` package
  (net/http, coder/websocket) is logged at Warn, and a recovered handler
  panic at Error with its stack.
