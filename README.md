# Ygo

[![Listed in the Yjs docs](https://img.shields.io/badge/Yjs%20docs-listed%20port-7c3aed.svg)](https://docs.yjs.dev/ecosystem/ports-to-other-languages)
[![CI](https://github.com/Deln0r/ygo/actions/workflows/test.yml/badge.svg)](https://github.com/Deln0r/ygo/actions/workflows/test.yml)
[![Coverage](https://coveralls.io/repos/github/Deln0r/ygo/badge.svg?branch=main)](https://coveralls.io/github/Deln0r/ygo?branch=main)
[![Go Reference](https://pkg.go.dev/badge/github.com/Deln0r/ygo.svg)](https://pkg.go.dev/github.com/Deln0r/ygo)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go Version](https://img.shields.io/badge/go-1.23%2B-00ADD8.svg)](go.mod)
[![Yjs Protocol](https://img.shields.io/badge/Yjs%20protocol-V1%20%2B%20V2-7c3aed.svg)](https://github.com/yjs/yjs)
[![Live Demo](https://img.shields.io/badge/live%20demo-ygo.deln0r.com-22c55e.svg)](https://ygo.deln0r.com)
[![Codeberg Mirror](https://img.shields.io/badge/codeberg-mirror-2185d0?logo=codeberg&logoColor=white)](https://codeberg.org/Deln0r/ygo)

Pure-Go port of [Yjs](https://github.com/yjs/yjs), the CRDT framework for collaborative applications, listed on the [ports page](https://docs.yjs.dev/ecosystem/ports-to-other-languages) of the Yjs documentation.

Ygo speaks the **Yjs V1 and V2 wire formats** byte for byte, apart from whole-number floats set from Go and a lone surrogate in a V1 embed or format value (see [Values](docs/shared-types.md#values)). The encoding is verified in both directions through **1029 cross-language fixture scenarios** generated from `yjs@13.6.33`. The bundled WebSocket server speaks the `y-websocket` protocol: JavaScript clients using `y-websocket` connect to it directly, and the Go client connects to the reference `y-websocket` server. Since 1.37.0 the server also serves `@hocuspocus/provider` 2.15, 3.4 and 4.8, and the Go client connects to Hocuspocus servers of those versions (see [Hocuspocus setup](docs/yserve.md#coming-from-hocuspocus)). No CGO; `gomobile bind` produces an Android AAR and an iOS xcframework, both built in CI.

## Highlights

- **Byte-level wire compatibility, verified in both directions.** 1029 cross-language fixture scenarios (generated from `yjs@13.6.33`) cover the V1 and V2 update formats, snapshots, subdocuments, undo, observers, relative positions, GC, awareness, the sync protocol, and the Any values JavaScript has and Go does not (undefined, BigInt, -0), JS to Go and Go to JS, plus 56 lib0 primitive vectors. The suite runs in CI on every push to `main` and every pull request, so a regression in either direction fails the build. The exceptions are the Any values listed under [Values](docs/shared-types.md#values).
- **Pure Go, no CGO.** The CRDT core, the sync client and the server compile with `CGO_ENABLED=0` for all 47 targets in `go tool dist list`, `js/wasm` and `wasip1/wasm` included. The core module needs Go 1.23. The SQLite-backed store in [`persist/sqlite`](persist/sqlite), and with it `yserve` and the mobile SDK, is a module of its own that needs Go 1.26, and builds only where `modernc.org/sqlite` does: not on wasm, AIX, DragonFly, illumos, Plan 9, Solaris, MIPS or big-endian ppc64 Linux, NetBSD other than amd64, or OpenBSD other than amd64 and arm64. Elsewhere, supply your own [`persist.Store`](persist) (it is a seven-method interface). `gomobile bind` produces an Android AAR and an iOS xcframework (both built in CI on every push to `main` and every pull request; the Swift tests run on an iOS simulator) carrying a full mobile SDK: editable Text / Map, undo, cursors, and a built-in background sync client (WebSocket + reconnect), so a Swift / Kotlin app only renders UI. No V8, no embedded JavaScript engine, no Rust FFI bridge.
- **Embeddable sync client, offline-first.** The [`client`](client) package is a Go-native `y-websocket` provider, and with `Options.Hocuspocus` a Hocuspocus one: handshake, incremental updates, awareness, reconnect with backoff, and a liveness check that redials a connection which went silent. With a `LocalStore` it persists the document to disk (pure-Go SQLite), loads it before any network so the app works offline, and syncs edits made offline up on reconnect. The building block for bots, CLI tools, server-side agents, and the mobile SDK (`EnableOfflineStore`).
- **The Yjs shared types.** Map, Array, Text (rich-text formatting, Quill deltas, embeds), XML types, Awareness, UndoManager, Snapshots / time-travel, and Subdocuments (options, Load, lifecycle events as yjs). Not implemented: the legacy `XmlHook`.
- **Change observers.** `Map.Observe` / `Array.Observe` / `Text.Observe` deliver Quill-style deltas of exactly what changed, `XmlFragment.Observe` / `XmlElement.Observe` an `XmlEvent` with the child delta and the attribute changes; `ObserveDeep` on every type bubbles events from nested types with their path. Semantic parity with yjs's YMapEvent / YArrayEvent / YTextEvent / YXmlEvent. On mobile, `ObserveChanges` hands a native editor the delta as JSON.
- **One update per transaction.** `Doc.OnUpdate` / `OnUpdateV2` hand you each committed transaction as an update holding just its changes, the bytes yjs emits on `doc.on('update')` (known exceptions in the status table), with the transaction's origin; an append costs under 30 bytes however long the history. `ApplyUpdateWithOrigin` tags a peer's update so an echo guard and the UndoManager can tell it apart, and `EncodeDiff` catches a peer up from its own clock.
- **Compact encoding.** Commit-time block squash collapses per-character edits into single items (about 1 byte per character in V1), and garbage collection frees deleted content at commit. On a 260k-edit real-world trace a document with a random client ID takes 311 KB in V1 and 160 KB in V2, the same as yjs: both draw 32-bit client IDs. With the same client ID, ygo and yjs produce documents of identical size in both formats.
- **Forward-looking wire handling.** ygo handles 53-bit client IDs throughout (byte-verified above 2^32), the confirmed wire-level change in the `yjs@14` release candidate, and decodes Skip structs in the update stream as no-op gaps (part of the wire format since yjs v13.5). Full attribution / IdMap support waits for the v14 format to stabilize.
- **Sync over HTTP too.** [`HTTPSyncHandler`](docs/yserve.md#sync-over-http) serves the server's own documents to clients that pull and push with plain requests (scripts, serverless functions, networks that drop WebSockets), next to the WebSocket clients of the same document: an HTTP write reaches them at once. Pulls are the bytes yjs's encoder writes (checked against yjs with `fetch` in CI), V1 or V2, with `ETag` / 304 polling; `client.HTTPSync` is the Go side.
- **Ready-to-run server: [yserve](docs/yserve.md).** A self-hosted Yjs server in one binary, with no Node and no Redis. `y-websocket` clients connect unchanged (CI runs y-websocket 2.1 and 3.1 against it), and SQLite persistence and periodic document versioning are built in. With `-webhook-url` it sends a receiver written for Hocuspocus's webhook extension its change, connect, disconnect and create requests. The document is the URL path, slashes included; behind a proxy that keeps a path prefix, pass it as `-path-prefix`. It also embeds as a plain `http.Handler` inside an existing Go backend.
- **Scales horizontally, as a library.** Several instances of the [`server`](server) package behind a load balancer converge on the same document through a pluggable [backplane](server/backplane): edits and live cursors both cross instances, so two users on different servers collaborate as if on one. An in-process hub ships in the core; opt-in [NATS](server/backplane/nats) and [Redis](server/backplane/redis) adapters (separate modules, so neither is in the core's dependencies) span machines, each with a durable mode that resumes delivery across a broker reconnect or restart (JetStream, Redis Streams). Clustered instances share one `Store` and run the same ygo version; each edit is stored once, by the instance its client sent it to (reearth/ygo's `PersistLocalOnly`, here always on). The `yserve` binary has no backplane option.
- **Federated transport over Matrix.** An opt-in [Matrix transport](integration/matrix) (a separate module, so mautrix stays out of a build that only wants the CRDT) turns an ordinary unencrypted Matrix room into the sync channel: peers publish updates as `dev.ygo.update` room events and merge what they read back, with no ygo server involved. A room is an append-only log with no ordering or exactly-once guarantee, which is exactly what Yjs updates tolerate. Room content is treated as untrusted — validated on both sides, decoded one event at a time so one bad event cannot break a whole page, encrypted rooms refused rather than silently written in the clear — though, as the module README spells out, Yjs updates do not authenticate deletes, so room membership is write access to the document. Exercised in CI against a real Dendrite on every push to `main` and every pull request. Its limits are documented rather than papered over.
- **EU-sovereign mirror** on [codeberg.org/Deln0r/ygo](https://codeberg.org/Deln0r/ygo), auto-synced from GitHub on every push for adopters who prefer or require EU-hosted code infrastructure.

**Live demo:** open [ygo.deln0r.com](https://ygo.deln0r.com) in two browser tabs and start typing. The page runs a stock `y-websocket` client in JavaScript against a pure-Go server.

## Quick start

```bash
go get github.com/Deln0r/ygo                  # Go 1.23 or later
go get github.com/Deln0r/ygo/persist/sqlite   # the SQLite store, a module of its own (Go 1.26)
```

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	src := ygo.NewDoc()
	m := ygo.NewMap(src, "settings")

	txn := src.WriteTxn()
	m.Set(txn, "theme", "dark")
	m.Set(txn, "lang", "go")
	txn.Commit()

	// The document's state as update bytes: what Y.encodeStateAsUpdate writes.
	update := ygo.EncodeStateAsUpdate(src)

	// Another replica applies them, as Y.applyUpdate would.
	dst := ygo.NewDoc()
	if err := ygo.ApplyUpdate(dst, update); err != nil {
		panic(err)
	}
	fmt.Println(ygo.NewMap(dst, "settings").Get("theme"))
}
```

```text
Output:
dark
```

For a collaborative server backend, see [yserve](docs/yserve.md), a stand-alone WebSocket server for `y-websocket` clients with SQLite persistence and document versioning, in one binary:

```bash
# CGO_ENABLED=0 makes the binary fully static on Linux
CGO_ENABLED=0 go install github.com/Deln0r/ygo/cmd/yserve@latest
yserve -addr :1234 -store data.db -version-interval 10m
```

## Documentation

The guides are in [docs/](docs/README.md):

- [Getting started](docs/getting-started.md): documents, transactions, two replicas that converge, sending each change.
- [Shared types](docs/shared-types.md) (Map, Array, Text, XML, values), [events](docs/events.md), [undo and snapshots](docs/history.md), [subdocuments](docs/subdocuments.md).
- [Sync](docs/sync.md): updates, the sync protocol, awareness; [the Go client](docs/client.md).
- [yserve](docs/yserve.md), [the server package](docs/server.md), [persistence](docs/persistence.md), [scaling out](docs/scaling.md), [logging](docs/logging.md).
- [Compatibility with yjs](docs/compatibility.md): what is checked byte for byte and the known differences.
- [Mobile SDK](gomobile/README.md), [Matrix transport](integration/matrix/README.md).

The API reference is on [pkg.go.dev](https://pkg.go.dev/github.com/Deln0r/ygo). The [CHANGELOG](CHANGELOG.md) has an upgrade-impact note on every release that changes what a running deployment does; [BENCHMARKS.md](BENCHMARKS.md), [DESIGN.md](DESIGN.md), [docs/tech-debt.md](docs/tech-debt.md) and [CONTRIBUTING.md](CONTRIBUTING.md) cover the rest.

## Status

**Stable CRDT core, with known gaps.** The CRDT engine, the V1 and V2 wire formats, and the type set above are validated bidirectionally against `yjs@13.6.33` and exercised in CI on every push to `main`. The public API is considered stable for the v1.x line; changes follow semantic versioning, with new functionality as minor releases and breaking changes deferred to a future major.

### Known gaps

- **Hocuspocus extensions.** Token refresh on an established server key (`onTokenSync`), server-initiated token requests and Redis cluster opcodes are not implemented. Close and reopen a key to change its token or scope; see [server setup](docs/yserve.md#coming-from-hocuspocus).
- **Message size.** The server reads client messages up to 4 MiB by default. A larger one (the first sync of a larger document) closes the connection with 1009, and the client reconnects and resends it in a loop. Raise `ReadLimit` (`yserve -read-limit`) above your largest document.

The state of each layer, and how each is checked against yjs, is in
[Compatibility](docs/compatibility.md#status-by-layer).

## Goals

1. **Binary protocol compatibility** with [Yjs](https://github.com/yjs/yjs) v13.x in both V1 and V2 wire formats. Byte-for-byte. JS clients sync with Go servers and vice versa, bidirectionally verified.
2. **Idiomatic Go API.** Callbacks for events, explicit transactions, `error` returns.
3. **Pure Go.** No CGO. `gomobile bind` works for iOS and Android.
4. **Pluggable persistence** with `modernc.org/sqlite` reference implementation.
5. **Performance within 2× of [yrs](https://github.com/y-crdt/y-crdt)** on `dmonad/crdt-benchmarks` B1-B4. Measured against yrs 0.28.2 on one machine, both engines replaying the same operations: editing is within 2× except B3 (489 documents each sending their change to another, about 2.1 times), and on the B4 trace ygo is 57 times faster in one transaction and 7 times with a transaction per edit; encoding and parsing take 1 to 3.2 times yrs's time, over 2 on about half the workloads. On B4, ygo takes 0.7 times yjs's time. See [Benchmarks](#benchmarks).

## Non-goals

- C-FFI surface. [Yrs](https://github.com/y-crdt/y-crdt) already provides this; Ygo's unique value is pure-Go native binaries.
- Drop-in replacement for the Node.js Yjs runtime. Ygo is the Go port; use `yjs` itself if you want a JavaScript runtime.
- Loro, Automerge, RGA, or other CRDT designs. Ygo implements the Yjs wire format, period.

## How is this different from Hocuspocus / y-websocket / y-leveldb?

| Project | Runtime | What it provides | Relationship to Ygo |
|---|---|---|---|
| `yjs` (npm) | Node / browser | The reference CRDT implementation | Ygo's wire-format target |
| `y-websocket` | Node | Reference WebSocket server | [yserve](docs/yserve.md) is a Go-native equivalent |
| `Hocuspocus` | Node | Production WebSocket server with auth, persistence, extensions | The Go client syncs with it (servers 2.15, 3.4, 4.8; `client.Options.Hocuspocus`); yserve serves providers 2.15, 3.4 and 4.8 through its base endpoint |
| `yrs` | Rust | Reference Rust port | Ygo's executable spec for porting decisions |
| `y-leveldb`, `y-indexeddb` | Node / browser | Persistence backends | Ygo's `persist/sqlite` is a Go-native equivalent |
| **Ygo** | **Go** | **CRDT engine + WS server + persistence in one monorepo, pure-Go for native mobile** | **This project** |

If you run a `y-websocket` deployment and want to move the server side to Go (no Node runtime, one binary), ygo is an option; read the [known gaps](#known-gaps) first. Hocuspocus providers can connect to ygo's Hocuspocus endpoint; server extensions and authentication hooks need to be ported to Go. If you're starting fresh and your team is comfortable with Node, Hocuspocus is the mature choice.

## Benchmarks

See [BENCHMARKS.md](BENCHMARKS.md) for the full table and a same-machine comparison with [reearth/ygo](https://github.com/reearth/ygo) v1.55.0, another Go port. B4 (259,778-edit real-world LaTeX paper trace) on one Apple M3, measured on 2026-11-11 with ygo 1.38.0 on Go 1.26.3 and yjs 13.6.33 on Node 26.6, all edits in one transaction with client ID 1, fastest of three interleaved runs:

| Metric | Ygo | yjs |
|---|---|---|
| Apply all edits | 0.88 s | 1.22 s |
| Encoded doc size, V1 | 223 KB | 223 KB |
| Encoded doc size, V2 | 160 KB | 160 KB |
| Encode V1 / V2 | 0.55 ms / 0.94 ms | 1.7 ms / 1.6 ms |

**How to read this:**

- **All edits in one transaction** take 0.7 times yjs's time. **A transaction per edit** with a random client ID and an update handler, which is closer to real use, takes 0.70-0.73 s against 1.02-1.09 s (since 1.49.0; it took 2.1 s).
- **Document sizes match yjs**, with a random client ID too: both draw 32-bit IDs, and the V1 document takes 311 KB and the V2 160 KB in both.

Against native yrs 0.28.2 on the same machine, both replaying the same operations and reaching the same documents (checked in CI): B4 in one transaction takes ygo 0.91 s against yrs's 52 s, and with a transaction per edit 0.55 s against 3.74 s; the per-workload table, including where ygo is slower, is in [BENCHMARKS.md](BENCHMARKS.md#same-machine-comparison-with-yrs).

## Roadmap

Shipped since v1.0 (June 2026): a sync server with connection lifecycle hooks, read-only viewers, resource caps and a stats snapshot, horizontal scaling across instances with cross-cluster cursors, an offline-first Go client, WAL-backed SQLite persistence, continuous fuzzing, the yjs update-level utilities, and per-transaction update events with origins (1.22.0). See the [CHANGELOG](CHANGELOG.md), the [releases](https://github.com/Deln0r/ygo/releases), and [examples/](examples).

Open: the [known gaps](#known-gaps) above, an external security audit, and yjs v14 wire features (attribution / IdMap) once v14 reaches GA.

## Examples

Runnable examples in [examples/](examples):

- [collab-server](examples/collab-server) — embed the WebSocket sync server and wire its hooks (`OnConnect`, `ReadOnly`, `OnChange`, `OnLoadDocument`), resource caps, a SQLite store, and a `/stats` endpoint.
- [collab-client](examples/collab-client) — a Go-native sync client: connect, observe remote changes, edit, converge.
- [offline-first](examples/offline-first) — client-side offline persistence with a `LocalStore`: usable with no network, edits survive restarts and sync up on reconnect.
- [collab-editor](examples/collab-editor) — a collaborative text editor in the browser (the stock yjs, y-websocket and y-codemirror.next from esm.sh, no build step) served by a ygo server.
- [http-sync](examples/http-sync) — sync over plain HTTP: two Go peers behind a bearer token, plus curl.
- [peer-sync](examples/peer-sync) — documents that converge with no server: y-protocols messages over channels, live forwarding, a late peer, an offline one.
- [snapshot-history](examples/snapshot-history) — mark versions with snapshots and read any one back, deleted text included.
- [cluster](examples/cluster) — two servers sharing documents and presence through a backplane.

The core CRDT API also has output-verified [runnable examples on pkg.go.dev](https://pkg.go.dev/github.com/Deln0r/ygo#pkg-examples) (Map, Array, Text, two-document sync, per-transaction updates, UndoManager).

Each example is a module of its own (`cd examples/collab-server && go run .`); `collab-client` is part of the core module (`go run ./examples/collab-client`).

## License

MIT. See [LICENSE](LICENSE).

## Acknowledgements

- [Kevin Jahns (dmonad)](https://github.com/dmonad) for [Yjs](https://github.com/yjs/yjs) and the YATA algorithm.
- [Bartosz Sypytkowski](https://www.bartoszsypytkowski.com/) for [yrs](https://github.com/y-crdt/y-crdt) and the [architecture deep dive](https://www.bartoszsypytkowski.com/yrs-architecture/).
