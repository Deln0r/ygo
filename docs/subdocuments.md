# Subdocuments

A **subdocument** is a document nested inside another, as yjs
`map.set(key, new Y.Doc(opts))` makes one. The parent stores only a
reference: the subdocument's GUID and its options. The subdocument's own
content is a separate document with its own updates, so an application
can sync or load it only when it needs it: a workspace whose parent lists
pages, each page a subdocument opened on demand.

## Adding one

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	parent := ygo.NewDoc()
	pages := ygo.NewMap(parent, "pages")

	page := ygo.NewDocWithOptions(ygo.Options{
		AutoLoad: true,                         // peers load it on arrival
		Meta:     map[string]any{"title": "a"}, // written in the reference
	})
	txn := parent.WriteTxn()
	if err := pages.SetSubdoc(txn, "intro", page); err != nil { // ErrSubdocInUse
		panic(err)
	}
	txn.Commit()

	// The page's content goes into the page's own updates.
	body := ygo.NewText(page, "body")
	txn = page.WriteTxn()
	body.Insert(txn, 0, "welcome")
	txn.Commit()

	fmt.Println(len(ygo.EncodeStateAsUpdate(parent)) < 100, body.String())
}
```

```text
Output:
true welcome
```

A subdocument added to a parent takes the parent's client ID and, if it
has none of its own, the parent's collection ID (yjs's `collectionid`).
`CollectionID` gives it as a string; a peer can write a value of another
type, which `CollectionIDValue` gives as written. A new document is marked to load
unless made with `Options.DeferLoad`; `Doc.Load` marks it later.

## Syncing them

On another replica, the parent's update brings the reference; the
replica gets a handle for it (`Map.GetDoc`, `Array.GetDoc`, or `Get`),
and that handle is an empty document until its own updates are applied.
`Doc.OnSubdocs` reports, for every transaction that changed them, the
references added, removed and loaded: what a sync provider starts and
stops syncing.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	parent := ygo.NewDoc()
	pages := ygo.NewMap(parent, "pages")
	page := ygo.NewDocWithOptions(ygo.Options{AutoLoad: true})
	txn := parent.WriteTxn()
	if err := pages.SetSubdoc(txn, "intro", page); err != nil {
		panic(err)
	}
	txn.Commit()
	pt := ygo.NewText(page, "body")
	txn = page.WriteTxn()
	pt.Insert(txn, 0, "welcome")
	txn.Commit()

	replica := ygo.NewDoc()
	replica.OnSubdocs(func(e ygo.SubdocsEvent) {
		fmt.Println("added", len(e.AddedDocs), "loaded", len(e.LoadedDocs))
	})
	if err := ygo.ApplyUpdate(replica, ygo.EncodeStateAsUpdate(parent)); err != nil {
		panic(err)
	}

	got, ok := ygo.NewMap(replica, "pages").GetDoc(replica, "intro")
	fmt.Println(ok, got.GUID() == page.GUID(), ygo.NewText(got, "body").String() == "")

	// The page's content arrives through its own updates.
	if err := ygo.ApplyUpdate(got, ygo.EncodeStateAsUpdate(page)); err != nil {
		panic(err)
	}
	fmt.Println(ygo.NewText(got, "body").String())
}
```

```text
Output:
added 1 loaded 1
true true true
welcome
```

The replica's handle is marked to load because the reference has
`AutoLoad`; without it, the provider loads it when the application asks
(`Doc.Load`, which makes the parent report it loaded).

`Load` reports where yjs's `load()` does. Inside a write transaction of
the parent it joins it. From a callback of the parent's commit (an
observer, an after-transaction, update, `OnSubdocs` or `OnDestroy`
handler) it is reported in a transaction of its own, which the commit
runs after the transactions queued before the call and before those
queued after it: from an observer or an after-transaction, update or
`OnSubdocs` handler, before the destroy echo of a reference that commit
removed. Anywhere else it is reported at once, or when the parent's lock
is released.
`ShouldLoad` stays false until such an outside report has committed, so
a handler of that report that calls `Load` on the same subdocument gets
a second report, as in yjs; `Load` calls from other goroutines at that
moment are reported once.

## Destroying one

`Doc.Destroy` is yjs's `destroy()`: the handle is marked destroyed, its
own subdocuments are destroyed first, and, while its reference is live,
the reference gets a fresh handle that is not marked to load; the parent
reports the old handle removed and the fresh one added in one
transaction. Then the handle's `OnDestroy` handlers run and every
listener of it is dropped (`ListenerDrops` counts the drops). Its content
stays readable.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	parent := ygo.NewDoc()
	files := ygo.NewMap(parent, "files")
	notes := ygo.NewDocWithOptions(ygo.Options{GUID: "notes-1"})
	txn := parent.WriteTxn()
	if err := files.SetSubdoc(txn, "notes", notes); err != nil {
		panic(err)
	}
	txn.Commit()

	parent.OnSubdocs(func(e ygo.SubdocsEvent) {
		fmt.Println("removed", e.Removed, "added", e.Added)
	})
	notes.OnDestroy(func(d *ygo.Doc) { fmt.Println("destroyed", d.GUID()) })
	notes.Destroy()

	fresh, _ := files.GetDoc(parent, "notes")
	fmt.Println(notes.IsDestroyed(), fresh == notes, fresh.ShouldLoad())
}
```

```text
Output:
removed [notes-1] added [notes-1]
destroyed notes-1
true false false
```

Removing a reference destroys its handle the same way, own subdocuments
included. `Destroy` takes the locks of the parent and of the subdocuments
and waits for them, like `WriteTxn`: call it outside the parent's
transactions and callbacks (yjs allows a destroy there; in ygo it
deadlocks). Handlers that run during a destroy (`OnDestroy`, and the
subdocuments' `OnSubdocs` and update handlers) can run while the parent's
lock is held, as the parent's own `OnSubdocs` handlers do: they must not
open a transaction of the parent.

## As in yjs

Every reference has its own handle (`Doc.GetSubdocs`). A removed
reference is reported twice, as in yjs, which destroys the handle in a
transaction of its own. Undo brings a deleted reference back with a new
handle. The `ContentDoc` wire format and the events are checked against
`yjs@13.6.33` by cross-language fixtures; what still differs is in
[tech-debt](tech-debt.md) ("Subdocument behaviour that still differs
from yjs").

The [server](server.md) knows nothing of subdocuments: a client syncs
each one as a document of its own, under a name the application chooses
(with the [Go client](client.md), one `Client` per document).
