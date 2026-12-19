# ygo documentation

ygo is a Go port of [Yjs](https://github.com/yjs/yjs): the same shared
types, the same update bytes, the same sync protocol, so Go programs and
JavaScript (or any other Yjs) peers edit one document together. The
[README](../README.md) gives the overview; these guides cover each task.
The API reference is on
[pkg.go.dev](https://pkg.go.dev/github.com/Deln0r/ygo).

## Using the CRDT in a Go program

- [Getting started](getting-started.md): install, documents and
  transactions, two replicas that converge, sending each change.
- [Shared types](shared-types.md): Map, Array, Text (formatting, deltas,
  embeds), XML, positions that move with the text, and what values a
  document holds.
- [Events](events.md): observing changes, updates for other replicas,
  origins, what a callback may do.
- [History](history.md): undo and redo, snapshots and time travel, who
  wrote what.
- [Subdocuments](subdocuments.md): documents nested in documents, synced
  on their own.

## Syncing

- [Sync](sync.md): updates and state vectors, the update utilities,
  updates that arrive early, the y-protocols messages, awareness.
- [The Go client](client.md): a y-websocket or Hocuspocus provider in Go,
  offline-first with a local store, sync over HTTP.
- [Compatibility with yjs](compatibility.md): what is checked byte for
  byte, the known differences, the state of each layer.

## Running a server

- [yserve](yserve.md): the server in one binary, its flags, document
  history, coming from y-sweet or Hocuspocus, sync over HTTP.
- [The server package](server.md): embedding the server in a Go program,
  hooks, documents in memory and in storage, limits, deployment.
- [Persistence](persistence.md): the store contract, SQLite, versions.
- [Scaling out](scaling.md): several instances on one document through
  NATS or Redis.
- [Logging](logging.md): every log line of the server and the client.

### Common questions

- **Who may connect?** [Authentication](server.md#who-may-connect): hooks
  for WebSocket connections, Hocuspocus tokens and HTTP requests, and
  [read-only connections](yserve.md#read-only-connections).
- **Moving from another server?**
  [From Hocuspocus](yserve.md#coming-from-hocuspocus) (providers,
  hooks, webhooks) and [from y-sweet](yserve.md#migrating-from-y-sweet).
- **Behind a proxy, on a path prefix, with TLS?**
  [Deployment](server.md#deployment) and
  [yserve's flags](yserve.md#flags).
- **Browsers on another origin?** `OriginPatterns` for WebSockets
  ([server](server.md#who-may-connect)) and `-origins` for HTTP sync
  ([yserve](yserve.md#sync-over-http-in-yserve)).

## Other platforms and transports

- [Mobile SDK](../gomobile/README.md): iOS and Android bindings with a
  built-in sync client.
- [Matrix transport](../integration/matrix/README.md): a Matrix room as
  the sync channel, no ygo server involved.
- [Examples](../examples/README.md): runnable programs, from a server
  with hooks to a browser editor.

## About the project

- [Features in detail](features.md): how far each part goes, what it needs
  and where it stops; goals and non-goals.
- [Design](../DESIGN.md), [benchmarks](../BENCHMARKS.md) and the
  [changelog](../CHANGELOG.md), with an upgrade note on every release
  that changes what a running deployment does.
- [Known limitations and deferred work](tech-debt.md).
- [Port notes](yrs-port-notes/): how each layer of yrs, the Rust port,
  maps to Go; [Yjs architecture notes](yjs-architecture-notes.md).
- [Contributing](../CONTRIBUTING.md): sign-off (DCO), no CLA.
