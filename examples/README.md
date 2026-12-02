# Examples

Runnable examples for embedding and using ygo. Each is a `go run`-able
program with its own README and a test that runs it. `collab-server` and
`offline-first` use SQLite and are modules of their own (`cd` into them to
run them); the others build with the core module alone. `collab-server` and `offline-first` use the
SQLite store, so each is a module of its own: run them from their
directory (`cd examples/collab-server && go run .`). Run `./tools/go-work.sh`
once at the repository root first: they then build against this checkout
(a release tag's checkout does not carry their checksums of that release,
which are committed after its tags; without a workspace, `go mod tidy` in
the example's directory fetches them). `collab-client` is part
of the core module (`go run ./examples/collab-client`).

| Example | What it shows |
|---|---|
| [collab-server](collab-server) | Embed the WebSocket sync server and wire its hooks (`OnConnect`, `ReadOnly`, `OnChange`, `OnLoadDocument`), resource caps, a SQLite store, and a `/stats` endpoint |
| [collab-client](collab-client) | A Go-native sync client: connect, observe remote changes, edit, converge |
| [offline-first](offline-first) | Client-side offline persistence with a `LocalStore`: usable with no network, edits survive restarts and sync up on reconnect |
| [collab-editor](collab-editor) | A collaborative text editor in the browser (yjs, y-websocket, y-codemirror.next from esm.sh, no build step) served by a ygo server |
| [http-sync](http-sync) | Sync over plain HTTP: two Go peers (`client.HTTPSync`) behind a bearer token, plus curl |
| [peer-sync](peer-sync) | Documents that converge with no server: y-protocols messages (package `protocol`) over Go channels, live forwarding with `OnUpdate`, a late peer, an offline one |
| [snapshot-history](snapshot-history) | Snapshots: mark versions, store a few bytes each, read any version back (deleted text included) |
| [cluster](cluster) | Two servers sharing documents and presence through a backplane, as instances behind a load balancer |

The core CRDT API also has runnable, output-verified examples that render
on [pkg.go.dev](https://pkg.go.dev/github.com/Deln0r/ygo#pkg-examples)
(Map, Array, Text, two-document sync, UndoManager).
