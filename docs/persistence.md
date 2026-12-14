# Persistence

A document is kept as a **log of updates**: every change is appended as
the update bytes it produced, and the log is compacted now and then into
one update that holds the whole state. Package [`persist`](../persist)
defines that contract (`persist.Store`); the [server](server.md) and the
[client](client.md)'s offline store write through it, and
[`persist/sqlite`](../persist/sqlite) implements it on SQLite.

## The Store contract

```text
StoreUpdate(ctx, docName, update)   append one update to docName's log
GetUpdates(ctx, docName)            every update of docName, in order
Flush(ctx, docName)                 replace the log with one update holding the same state
DocumentExists(ctx, docName)        whether docName has any update
ListDocuments(ctx)                  the documents that have updates
ClearDocument(ctx, docName)         remove docName's log
Close()                             release the store
```

The bytes are opaque to the store's log: what goes in through
`StoreUpdate` comes out of `GetUpdates` unchanged, and appending and
reading never decode them (V1 updates today). Compaction does: `Flush`
replays the log into one update (the SQLite store through
`persist.MergeUpdates`). `Flush` is atomic: a reader sees the old log or the
compacted update, never a mix, and nothing is lost. A store must be safe
for concurrent use. The full method contracts are in the package
documentation.

The helpers build on any store, and they do decode: `persist.LoadDoc`
replays a document's log into a `Doc`, `GetStateVector` and `GetDiff`
answer a peer by replaying the log the same way, and
`persist.MergeUpdates` compacts a list of updates into one (decoding and
re-encoding it; a `Flush` implementation can use it). It refuses a log
whose updates depend on changes the log does not hold
(`ErrIncompleteLog`).

```go
package main

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/persist"
)

// memStore is a persist.Store kept in memory: the contract in a few lines.
type memStore struct {
	mu   sync.Mutex
	logs map[string][][]byte
}

func (s *memStore) StoreUpdate(_ context.Context, name string, u []byte) error {
	if len(u) == 0 {
		return persist.ErrEmptyUpdate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs[name] = append(s.logs[name], append([]byte(nil), u...))
	return nil
}

func (s *memStore) GetUpdates(_ context.Context, name string) ([][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.logs[name]...), nil
}

func (s *memStore) Flush(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.logs[name]) < 2 {
		return nil
	}
	merged, err := persist.MergeUpdates(s.logs[name])
	if err != nil {
		return err
	}
	s.logs[name] = [][]byte{merged}
	return nil
}

func (s *memStore) DocumentExists(_ context.Context, name string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.logs[name]) > 0, nil
}

func (s *memStore) ListDocuments(context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for n := range s.logs {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, nil
}

func (s *memStore) ClearDocument(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.logs, name)
	return nil
}

func (s *memStore) Close() error { return nil }

func main() {
	ctx := context.Background()
	var store persist.Store = &memStore{logs: map[string][][]byte{}}

	// Every change of a document goes to the store as it is committed.
	d := ygo.NewDoc()
	t := ygo.NewText(d, "t")
	d.OnUpdate(func(u []byte, _ any) {
		if err := store.StoreUpdate(ctx, "notes", u); err != nil {
			panic(err)
		}
	})
	for _, s := range []string{"a", "b", "c"} {
		txn := d.WriteTxn()
		t.Insert(txn, t.Length(), s)
		txn.Commit()
	}

	if err := store.Flush(ctx, "notes"); err != nil {
		panic(err)
	}
	log, _ := store.GetUpdates(ctx, "notes")

	loaded, err := persist.LoadDoc(ctx, store, "notes", ygo.Options{})
	if err != nil {
		panic(err)
	}
	fmt.Println(len(log), ygo.NewText(loaded, "t").String())
}
```

```text
Output:
1 abc
```

## SQLite

[`persist/sqlite`](../persist/sqlite) is the pure-Go store (on
`modernc.org/sqlite`, no CGO) that `yserve`, the examples and the mobile
SDK use. It is a module of its own, which needs Go 1.26 and builds where
`modernc.org/sqlite` does (not on wasm, AIX, DragonFly, illumos, Plan 9,
Solaris, MIPS, big-endian ppc64 Linux, NetBSD other than amd64, or
OpenBSD other than amd64 and arm64). On disk it runs every connection in
WAL mode with a busy timeout, which needs a local filesystem and a
writable directory. One process per database file: SQLite serializes
writes at the file lock.

Open it with `sqlite.Open(path)` (package
`github.com/Deln0r/ygo/persist/sqlite`) and pass it where a
`persist.Store` goes:

```go
package main

import (
	"github.com/Deln0r/ygo/persist"
	"github.com/Deln0r/ygo/server"
)

// newServer serves documents kept in store, which in a real program
// comes from sqlite.Open("ygo.db").
func newServer(store persist.Store) *server.Server {
	return server.New(server.Options{Store: store})
}

func main() { _ = newServer }
```

## Versions

A store can also keep **versions**: named copies of a document's whole
state, kept apart from its live log, so compacting or clearing the log
does not touch them and pruning them does not touch the log. That is
`persist.VersionStore` (`SaveVersion`, `ListVersions`, `GetVersionState`,
`DeleteVersion`, `RestoreVersion`); `persist/sqlite` implements it. The
helpers `persist.SaveVersion`, `LoadVersion` and `PruneVersions` work on
any such store, and the server's `VersionInterval` / `KeepVersions` take
a version of every changed document periodically
([document history in yserve](yserve.md#document-history-versioning)).
For marks kept by the application itself, see
[snapshots](history.md#snapshots-and-time-travel).

## Writing a store

Implement the seven methods above; a store that also keeps versions
implements `persist.VersionStore` as well. Keep each method's contract,
above all the atomic `Flush`: the server compacts a document's log when
its last connection leaves and, with `FlushEvery`, while it is open. A
store is shared by every server instance of a [cluster](scaling.md),
which needs a store all of them reach (a database server rather than a
SQLite file).
