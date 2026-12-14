# History: undo, snapshots and attribution

## Undo and redo

An `UndoManager` watches one or more shared types and records the changes
made to them as steps you can undo and redo. Undoing a step deletes what
it inserted and brings back what it deleted, as a new transaction that
syncs to other replicas like any edit.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	d := ygo.NewDoc()
	t := ygo.NewText(d, "body")
	um := ygo.NewUndoManagerWithOptions(d, ygo.UndoManagerOptions{CaptureTimeout: -1}, t)
	defer um.Close()

	for _, s := range []string{"one", " two"} {
		txn := d.WriteTxn()
		t.Insert(txn, t.Length(), s)
		txn.Commit()
	}
	fmt.Println(t.String())

	um.Undo()
	fmt.Println(t.String())
	um.Redo()
	fmt.Println(t.String(), um.CanUndo(), um.CanRedo())
}
```

```text
Output:
one two
one
one two true false
```

- **Scope.** Only changes under the watched types (and the types nested
  in them) are recorded.
- **Tracked origins.** Only transactions whose [origin](events.md#origins)
  is tracked are recorded. The default tracks the nil origin, which
  local edits carry, but so does plain `ApplyUpdate`, exactly as in yjs:
  apply remote updates with `ygo.ApplyUpdateWithOrigin(d, update,
  origin)` to keep them out of the history, or track your own origin only
  (`um.AddTrackedOrigin(mine)`, `um.RemoveTrackedOrigin(nil)`).
  `UndoManagerOptions.TrackedOrigins` sets the whole set at once.
- **Grouping.** Edits made within the capture timeout of the previous
  one (500 ms by default, as in yjs) collapse into one step; `StopCapturing`
  forces a boundary, and a negative `CaptureTimeout` makes every
  transaction a step of its own.
- `Clear` empties both stacks; `Close` unregisters the manager from the
  document: it captures nothing more, and `Undo` and `Redo` return
  false.

The semantics match `yjs@13.6.33`'s `UndoManager`, checked by
cross-language conformance fixtures, with two known differences:
`UndoManagerOptions.IgnoreRemoteMapChanges` is accepted but has no effect
yet, and undo cuts merged structs only at the ranges in its scope, so the
layout after undoing over several scopes can differ from yjs's
([Compatibility](compatibility.md#known-differences)). A deleted
subdocument reference comes back with a new handle, as in yjs.

## Snapshots and time travel

A **snapshot** marks a moment in a document's history: its state vector
and the set of deleted items at that point. `RestoreSnapshot` rebuilds
the document as it was at that moment. The content a snapshot points to
must still be there, so the source document needs garbage collection
off (`Options.DisableGC`): with it on, deleted content is freed at commit
and an older snapshot cannot be rebuilt.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	d := ygo.NewDocWithOptions(ygo.Options{DisableGC: true})
	t := ygo.NewText(d, "t")

	txn := d.WriteTxn()
	t.Insert(txn, 0, "world!")
	txn.Commit()

	snap := ygo.CreateSnapshot(d)     // mark this moment
	saved := ygo.EncodeSnapshot(snap) // bytes to keep, as Y.encodeSnapshot writes them

	txn = d.WriteTxn()
	t.Insert(txn, 0, "hello ")
	t.Delete(txn, 11, 1) // the "!"
	txn.Commit()

	marked, err := ygo.DecodeSnapshot(saved)
	if err != nil {
		panic(err)
	}
	then, err := ygo.RestoreSnapshot(d, marked)
	if err != nil {
		panic(err)
	}
	fmt.Println(t.String())
	fmt.Println(ygo.NewText(then, "t").String())
}
```

```text
Output:
hello world
world!
```

`EncodeSnapshot` / `DecodeSnapshot` are byte-compatible with
`yjs@13.6.33`'s `Y.encodeSnapshot` / `Y.decodeSnapshot`, checked by
cross-language fixtures (multi-client delete sets included), and
`RestoreSnapshot` mirrors `Y.createDocFromSnapshot`. `EqualSnapshots`
compares two. [examples/snapshot-history](../examples/snapshot-history)
keeps a list of versions and reads any one back.

For versions kept by the server instead of the application, see
[document history in yserve](yserve.md#document-history-versioning) and
the version store of [persistence](persistence.md#versions).

## Who wrote what

Package [`attribution`](../attribution) (Experimental) keeps track of who
inserted and deleted which content, beside the document, as yjs 14 does
(maps from item IDs to attributes such as an author and a time). It
follows a yjs 14 beta and changes when yjs 14 is final; its wire formats
are checked byte for byte against yjs 14.0.0-16.
[Who wrote what](yserve.md#who-wrote-what-package-attribution-experimental)
shows it in a server.
