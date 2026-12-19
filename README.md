# Ygo

[![Listed in the Yjs docs](https://img.shields.io/badge/Yjs%20docs-listed%20port-7c3aed.svg)](https://docs.yjs.dev/ecosystem/ports-to-other-languages)
[![CI](https://github.com/Deln0r/ygo/actions/workflows/test.yml/badge.svg)](https://github.com/Deln0r/ygo/actions/workflows/test.yml)
[![Coverage](https://coveralls.io/repos/github/Deln0r/ygo/badge.svg?branch=main)](https://coveralls.io/github/Deln0r/ygo?branch=main)
[![Go Reference](https://pkg.go.dev/badge/github.com/Deln0r/ygo.svg)](https://pkg.go.dev/github.com/Deln0r/ygo)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Live Demo](https://img.shields.io/badge/live%20demo-ygo.deln0r.com-22c55e.svg)](https://ygo.deln0r.com)

Ygo is [Yjs](https://github.com/yjs/yjs) for Go: the same shared types, the same update bytes and the same sync protocols, in pure Go, with no CGO and no Node. Go programs and JavaScript editors built on Yjs edit one document together.

- **Run a sync server.** [yserve](docs/yserve.md) is one binary with SQLite storage and document versions. `y-websocket` clients and Hocuspocus providers connect to it. The same server [embeds in a Go program](docs/server.md) as an `http.Handler`.
- **Work with documents from Go.** Bots, agents and backends join a document through the [client](docs/client.md), which also works offline, or read and change the updates you already store.
- **Edit on mobile.** The [SDK](gomobile/README.md) for iOS and Android has the shared types, undo, cursors and background sync.

Try the [live demo](https://ygo.deln0r.com) in two browser tabs: a stock JavaScript `y-websocket` client talking to a Go server. Ygo is listed on the [ports page](https://docs.yjs.dev/ecosystem/ports-to-other-languages) of the Yjs documentation.

## Used by

Projects whose public code uses ygo:

- [Orbit](https://github.com/coollabsio/orbit), a self-hosted team workspace: collaborative docs in its Go server, on a patched copy of v1.61.0.
- [FeatherWings](https://github.com/MythicalLTD/FeatherWings), the node daemon of the FeatherPanel game server panel: collaborative file editing.
- [FydeOS Notes server](https://github.com/FydeOS/fydeos-notes-server), the self-hosted backend of a notes and whiteboard app: its Yjs documents.
- [molecule](https://github.com/molecule-dev/molecule), building blocks for web and mobile apps: the Yjs collaboration package for Go backends.
- [greydoc](https://github.com/GreyhavenHQ/greydoc), a collaborative Markdown editor in one Go binary.
- [stache](https://github.com/1984vc/stache), a file workspace for people and AI agents: live editing of shared notes.
- [Katzenpost's pigeonhole protocols](https://github.com/katzenpost/pigeonhole_protocols), a group chat over a mixnet: polls kept as Yjs documents.

Using ygo too? Open a pull request that adds your project.

## Quick start

### A server for Yjs clients

```bash
CGO_ENABLED=0 go install github.com/Deln0r/ygo/cmd/yserve@latest   # Go 1.26 or later
yserve -addr :1234 -store data.db -version-interval 10m
```

Point any `y-websocket` client at it:

```js
import * as Y from 'yjs'
import { WebsocketProvider } from 'y-websocket'

const doc = new Y.Doc()
const provider = new WebsocketProvider('ws://localhost:1234', 'my-document', doc)
```

yserve has no login of its own for these clients: anyone who can reach the address can read and edit. Put authentication in front of it, or embed the server package, which has [hooks for it](docs/server.md#who-may-connect).

### Documents in a Go program

```bash
go get github.com/Deln0r/ygo   # Go 1.23 or later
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

Next: [getting started](docs/getting-started.md), or a runnable program from [examples/](examples/README.md), from a browser editor to a two-server cluster.

## Features

- **Wire compatibility.** The V1 and V2 formats byte for byte with `yjs@13.6.33`, checked in both directions in CI by 1036 cross-language fixture scenarios. Two exceptions: whole-number floats set from Go, and a lone surrogate in a V1 embed or format value (see [Values](docs/shared-types.md#values)).
- **Shared types.** Map, Array, Text with formatting and Quill deltas, XML, awareness, undo, snapshots and subdocuments. The legacy `XmlHook` is the one type left out.
- **Events.** Observers with the deltas yjs gives, and one update per transaction, with its origin.
- **Server.** Authentication hooks, read-only connections, webhooks, resource limits, document history, and [sync over plain HTTP](docs/yserve.md#sync-over-http).
- **Scaling out.** Several servers share documents and cursors through [NATS or Redis](docs/scaling.md).
- **Storage.** SQLite in pure Go, or your own database behind [`persist.Store`](docs/persistence.md).
- **Platforms.** The core builds with `CGO_ENABLED=0` for every target of `go tool dist list`, WebAssembly included. The SQLite store, yserve and the mobile SDK need Go 1.26.

[Features in detail](docs/features.md) says how far each part goes and where it stops.

## Performance

The B4 trace of `crdt-benchmarks`, 259,778 edits of a real LaTeX paper, applied in one transaction on an Apple M3 (ygo 1.38.0 on Go 1.26.3, yjs 13.6.33 on Node 26.6, measured on 2026-11-11, fastest of three runs):

| Metric | Ygo | yjs |
|---|---|---|
| Apply all edits | 0.88 s | 1.22 s |
| Encoded doc size, V1 | 223 KB | 223 KB |
| Encoded doc size, V2 | 160 KB | 160 KB |
| Encode V1 / V2 | 0.55 ms / 0.94 ms | 1.7 ms / 1.6 ms |

With a transaction per edit, closer to real use, ygo takes 0.70-0.73 s and yjs 1.02-1.09 s. [BENCHMARKS.md](BENCHMARKS.md) has the method, every workload, and same-machine comparisons with [yrs](BENCHMARKS.md#same-machine-comparison-with-yrs), the Rust port, and reearth/ygo, another Go port, with the cases where ygo is slower.

## Which one to use

| Project | Runtime | Relationship to ygo |
|---|---|---|
| `yjs` | Node, browsers | The reference implementation, and the one to use in JavaScript |
| `y-websocket` server | Node | yserve takes its place for the same clients |
| Hocuspocus | Node | Its providers connect to ygo and the Go client connects to its servers (versions 2.15, 3.4 and 4.8); its extensions and hooks have to be ported to Go |
| `yrs` | Rust | The Rust port, with C bindings; ygo follows its design |

If your team is comfortable with Node and starts fresh, Hocuspocus is the mature choice. Ygo is for a Go backend, for a server without a Node runtime, and for Go programs that take part in a document themselves.

## Known gaps

- **Hocuspocus extensions.** Token refresh on an established server key (`onTokenSync`), server-initiated token requests and Redis cluster opcodes are not implemented. Close and reopen a key to change its token or scope; see [server setup](docs/yserve.md#coming-from-hocuspocus).
- **Message size.** The server reads client messages up to 4 MiB by default. A larger one (the first sync of a larger document) closes the connection with 1009, and the client reconnects and resends it in a loop. Raise `ReadLimit` (`yserve -read-limit`) above your largest document.
- **yjs 14.** Its attribution (who wrote what) is in the [`attribution`](docs/history.md) package, experimental while yjs 14 is a prerelease.
- **Security.** There has been no external security audit.

The differences from yjs, and the state of each layer, are in [Compatibility](docs/compatibility.md#known-differences).

## Documentation

- [Getting started](docs/getting-started.md), then [shared types](docs/shared-types.md), [events](docs/events.md), [undo and snapshots](docs/history.md), [subdocuments](docs/subdocuments.md).
- [Sync](docs/sync.md) and [the Go client](docs/client.md).
- [yserve](docs/yserve.md), [the server package](docs/server.md), [persistence](docs/persistence.md), [scaling out](docs/scaling.md), [logging](docs/logging.md).
- [Compatibility with yjs](docs/compatibility.md): what is checked byte for byte and the known differences.
- [Mobile SDK](gomobile/README.md) and [Matrix transport](integration/matrix/README.md).

All guides are in [docs/](docs/README.md), the API reference is on [pkg.go.dev](https://pkg.go.dev/github.com/Deln0r/ygo), and [CONTRIBUTING.md](CONTRIBUTING.md) says how to send a change.

## Status

The public API is stable for the v1.x line and follows semantic versioning: new functionality comes in minor releases, breaking changes wait for a future major. The [CHANGELOG](CHANGELOG.md) has an upgrade note on every release that changes what a running deployment does. The repository is mirrored on [Codeberg](https://codeberg.org/Deln0r/ygo), hosted in the EU.

## License

MIT. See [LICENSE](LICENSE).

## Acknowledgements

- [Kevin Jahns (dmonad)](https://github.com/dmonad) for [Yjs](https://github.com/yjs/yjs) and the YATA algorithm.
- [Bartosz Sypytkowski](https://www.bartoszsypytkowski.com/) for [yrs](https://github.com/y-crdt/y-crdt) and the [architecture deep dive](https://www.bartoszsypytkowski.com/yrs-architecture/).
