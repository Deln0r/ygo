# snapshot-history

Read any saved version of a document back, deleted text included.

```sh
go run ./examples/snapshot-history
```

```
current: "Draft two."
v1 (4-byte snapshot): "Draft one."
v2 (4-byte snapshot): "Draft one. A second sentence."
v3 (8-byte snapshot): "Draft two. A second sentence."
v4 (10-byte snapshot): "Draft two."
v2 on a replica: "Draft one. A second sentence."
a document with GC on: ErrSnapshotGC
```

A snapshot (`ygo.CreateSnapshot`) is a state vector and a delete set: a few bytes that mark a moment. Store `ygo.EncodeSnapshot`'s bytes per save, per hour or per release; later `ygo.DecodeSnapshot` and `ygo.RestoreSnapshot` rebuild that version as a new document, and the live document is not changed. The bytes are the same as yjs's `Y.encodeSnapshot`, and `RestoreSnapshot` matches `Y.createDocFromSnapshot`, so a snapshot taken in a browser can be restored in Go and the other way round.

Things to copy right:

- **Keep the history.** The document must be created with `DisableGC: true`, or deleted content is collected and old versions cannot be rebuilt (`RestoreSnapshot` returns `ygo.ErrSnapshotGC`). A replica that restores must also have GC disabled, and must hold the history (here it receives the whole document).
- **Snapshots grow the document.** With GC off nothing deleted is ever freed; that is the price of history.
- **Server-side versions** are a different tool: the server can store a full copy of a document every interval (`server.Options.VersionInterval` with a `persist.VersionedStore`, such as `persist/sqlite`, or `yserve -version-interval`), independent of GC. Use those for backups and restores, snapshots for reading old states of a live document.
