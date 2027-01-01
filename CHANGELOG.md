# Changelog

All notable changes to ygo are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project has
followed [Semantic Versioning](https://semver.org/spec/v2.0.0.html) since
v1.0.0: new functionality lands as a minor release, breaking changes are
deferred to a future major.

Where upgrading to a release can change what an existing deployment does, the
entry opens with an **Upgrade impact** note. Most releases have none.

Three optional adapters live in nested modules and are versioned independently
of ygo itself: the NATS backplane (`server/backplane/nats`), the Redis
backplane (`server/backplane/redis`) and the Matrix transport
(`integration/matrix`). Their releases are listed at the end of this
file. Since 1.47.0 the SQLite store (`persist/sqlite`), the mobile SDK
(`gomobile`) and the server commands (`cmd/yserve`, `cmd/ygo-server`) are
nested modules too, with the same import paths, tagged with the core's
version number when they change (`persist/sqlite/v1.47.0`); their changes are
listed in the core's entries.

## [Unreleased]

### Infrastructure

- **Dependencies** (Dependabot #41-#45, #47-#51): coder/websocket 1.8.17 in `cmd/yserve` and `gomobile`, nats-server 2.15.4 in the NATS backplane's tests, and @hocuspocus/extension-webhook and @hocuspocus/transformer 4.11.0, tiptap 3.35.3, prosemirror-model 1.26.0 and prosemirror-view 1.45.0 in the webhook fixture generator (the fixtures are unchanged). mautrix 0.34.0 (#46) is not taken: it imports `encoding/json/v2`, which Go 1.26 builds only with `GOEXPERIMENT=jsonv2`, and the Matrix transport needs Go 1.26 (docs/tech-debt.md).

### Documentation

- The README is shorter: what ygo is for, who uses it, and a server and a Go program to start from. The detailed feature list, the goals and the non-goals moved to [docs/features.md](docs/features.md).

## [1.74.0] - 2026-12-16

One release for subdocument Loads, which now report where yjs's `load()` does, and for the server's close of a Hocuspocus socket: `gomobile/v1.74.0` and `cmd/yserve/v1.74.0` require core v1.74.0, so the mobile SDK and the yserve binary carry both.

**Upgrade impact:** two orders of subdocument events change to yjs's, listed under Fixed: a `Load` from an observer or an after-transaction, update or `OnSubdocs` handler of the parent's commit is reported before that commit's destroy echo, where it came after; and a handler of an outside `Load`'s report that calls `Load` on the same subdocument now gets a second report, where it got none. An application that starts a sync per reported load and loads from that handler should check the second report.

### Fixed

- **A `Load` from a callback of the parent's commit was reported after everything else that commit ran.** yjs's `load()` opens its transaction at the call. ygo reported it after every transaction the commit ran after its own, so a `Load` from an observer, or from an after-transaction, update or `OnSubdocs` handler, came after the destroy echo of a reference that commit removed; it now comes in its place, after the transactions queued before the call and before those queued after it. Checked against yjs 13.6.33 by 5 new subdocument event scenarios.
- **A `Load` from a callback of its own report did not report again.** An outside `Load` marks the subdocument (`ShouldLoad`) once its report has committed, as yjs sets `shouldLoad` after its transaction; a `Load` of the same subdocument from a handler of that report found the report on its way and did nothing, and `ShouldLoad` stayed false there. yjs reports it a second time, and marks it at that call. ygo does too now (2 new scenarios); a `Load` from another goroutine at that moment is still reported once.
- **server: a Hocuspocus client could get `Shutdown` or `CloseDocument` as a dropped connection with no close code.** The goroutine that closes the socket with 1001 is not the session's own. When the session finished first (its key's load ended with the shutdown, or it read a frame after the close was decided), its last step cut the socket before the close frame went out, and the client saw the connection drop (a browser reports 1006). A shutdown test saw it in 5 runs out of 3000. The session's last step now waits for that close. A provider reconnected either way.

### Infrastructure

- The subdocument event fixtures add 7 scenarios from yjs 13.6.33 (34 in all): a `Load` from an observer and from an after-transaction, update, 'subdocs' and 'destroy' handler of the parent's commit, and again from a callback of its own report.
- `TestClient_AwarenessBackAfterStaleConnectionEnds` reports what each side holds when the removal it waits for does not come. It failed once in CI's race and coverage step and in none of 750 runs elsewhere (docs/tech-debt.md).

## [1.73.0] - 2026-12-16

One release for subdocuments (`Doc.Destroy` in yjs's order of events, collection IDs of any type), the mobile SDK's change listeners and the JetStream backplane's delivery order: `gomobile/v1.73.0` (which requires core v1.73.0) and `server/backplane/nats/v0.2.4` (its section at the end of this file).

**Upgrade impact (gomobile):** the JSON the change listeners deliver changes in three places, listed under Fixed: a nested shared type is `null` where it was `{}`, a map key whose old value was a stored `null` has `"oldValue":null`, and an undefined embed in a text delta is `{"insert":null}` where it was `{}`.

### Added

- **`Doc.Destroy` and `Doc.OnDestroy`** (yjs `doc.destroy()` and its 'destroy' event): the handle is marked destroyed, its own subdocuments are destroyed first, a live reference gets a fresh handle (not marked to load) that the parent reports added with the old one removed in one transaction, then the OnDestroy handlers run and the listeners are dropped. The order of the 'subdocs' and 'destroy' events of every handle involved and the listener drops are yjs 13.6.33's, checked by 7 new fixture scenarios (a live subdocument holding its own, the root, a second destroy, one already removed, a deferred one, a fresh handle loaded from the parent's 'subdocs' handler, a removal three levels deep where a 'destroy' handler calls Load), each handle's listener drops included. `Destroy` blocks for the locks it needs, like `WriteTxn`: not from inside the parent's transactions or callbacks (docs/subdocuments.md).
- **`Doc.CollectionIDValue`**: a subdocument's collection ID as a peer wrote it, of any type (yjs keeps a reference's `collectionid` as it reads it); `CollectionID` reads one that is not a string as `("", true)`, as before. gomobile gets `Doc.CollectionIDJSON`.
- **gomobile: deep listeners on Text, Map and Array.** `ObserveDeepChanges` takes a `DeepChangeListener` and gives every transaction's events for the type and the shared types nested in it as one JSON array, each event with its `path` and `kind` (the core's `ObserveDeep`, yjs `observeDeep`): changes inside nested maps and arrays reach one listener, and the changes inside a type a peer embedded in a text, which gomobile cannot read otherwise, reach the app at all. The array has the shape the XML deep listener gives. Checked against yjs 13.6.33 on the deep-event fixtures, and against its receivers of concurrent formatting: a deep listener reads a text's change as a yjs binding reads `event.delta`, so the document ends where theirs does.

### Fixed

- **Removing a subdocument's reference destroys the subdocuments it holds**, as yjs's destroy of the removed handle does: they are reported removed in its own 'subdocs' events and their OnDestroy handlers run. The removed handle's OnDestroy handlers run too, before its listeners are dropped.
- **gomobile: a shared type in a listener's value was `{}`.** A Map, Array or Text a peer nested in an array, replaced in a map or embedded in a text reached `ArrayChangeListener`, `MapChangeListener` (as `oldValue`) and `TextChangeListener` as `{}`, which an empty object a peer stored also reads as; it is `null`, as `GetJSON` and the XML listeners give it.
- **gomobile: a map listener left out a stored null `oldValue`.** Replacing or deleting a key whose value was `null` gave `{"action":"update"}`, the form for an undefined value; it gives `"oldValue":null`.
- **gomobile: an undefined embed in a text listener's delta was `{}`**, an op that a Quill consumer skips, shifting the indices after it; it is `{"insert":null}`, as the XML listeners give it, so the item keeps its place. A delta with a null insert is a notification: `ApplyDelta` refuses it, as yjs `applyDelta` does (README).

### Infrastructure

- **The fixture generators and the differential fuzzer's oracle take lib0 0.2.121** (Dependabot #40). The fixtures' bytes are unchanged; their generator labels name the new version.

## [1.72.0] - 2026-12-15

One release for performance (a transaction no longer costs every client the document has seen; array inserts and encoding), the documentation, now in guides under `docs/`, and the dependencies of the nested modules: `persist/sqlite/v1.72.0`, `gomobile/v1.72.0` and `cmd/yserve/v1.72.0` (which require core v1.72.0 and persist/sqlite v1.72.0), `server/backplane/nats/v0.2.3` and `integration/matrix/v0.1.4` (their sections at the end of this file).

### Added

- **ygo against native yrs on the same machine** ([`benchmarks/cross`](benchmarks/cross)): the crdt-benchmarks workloads B1-B4, written as tapes of the operations the Go benchmarks make (same seeds, client IDs and exchanges; byte-identical documents), replayed by a ygo player and a yrs 0.28.2 player. `run.py check` requires both to reach the same canonical documents and each to reach them from the other's V1, V2 and emitted updates (a Unicode tape covers UTF-16 offsets); `run.py bench` times 20 alternating pairs per workload in calibrated batches of at least 10 ms. Results in BENCHMARKS.md: ygo is faster where a transaction carries many edits (B4 in one transaction 0.91 s against 52 s; per edit 0.61 s against 3.66 s) and slower on B1.9, B3, V2 encoding and parsing (1 to 8 times); the gaps are in docs/tech-debt.md.

### Changed

- **The B4 trace is pinned**: `testdata/gen/fetch-b4-trace.mjs` downloads crdt-benchmarks at commit 79fae67 and checks the file's SHA-256 (it read the mutable default branch).
- **coder/websocket 1.8.16 in the modules that need Go 1.26** (`cmd/yserve/v1.72.0` and `gomobile/v1.72.0`; Dependabot #36, #37), **modernc.org/sqlite 1.64.0** in `persist/sqlite/v1.72.0`, and through it in yserve and gomobile (#38), **prosemirror-view 1.44.3** in the fixture generators (#39; fixtures unchanged). The core stays on coder/websocket 1.8.15 (#35 not taken): 1.8.16 declares Go 1.26 and the core builds with Go 1.23 (docs/tech-debt.md). The core's server, client and protocol tests pass against 1.8.16, which the Go 1.26 modules now build it with.
- **Dependencies of the nested modules** (Dependabot #25-#28, #33, #34): the NATS backplane takes nats.go 1.56.0 (and nats-server 2.15.3 in its tests; `server/backplane/nats/v0.2.3`); the Matrix transport takes mautrix 0.33.0 (`integration/matrix/v0.1.4`); the examples require ygo v1.71.1, up from v1.47.0, so they build outside the repository against the current release; the fixture generators and the differential fuzzer's oracle take lib0 0.2.120 (the fixtures' bytes are unchanged; their generator labels name the new version). nats.go 1.56.0 changes `Fetch` and TLS selection; the ordered consumer the JetStream adapter uses is the same as in 1.55.0.

### Performance

- **A transaction no longer costs every client the document has seen.** Each write transaction built two maps of every client's clock, at its start and at Commit, so one `Map.Set` on a document of 489 / 5000 / 50000 clients took 22.7 us / 250 us / 9.4 ms; it takes 1.2 / 1.7 / 2.9 us now (`BenchmarkTxnManyClients`). A server document collects a client ID per session, so this was the cost of every update applied to an old document. The store keeps its state vector as an immutable, sharded snapshot that it hands to transactions; a change copies only the shards it touches, and squash, the update a Commit emits, undo and the change checks read only the clients whose clock moved. `BeforeState` and `AfterState` return the same maps as before, built on first call. B3 (489 documents each sending their change to one): 6.8 ms -> 1.5 ms (Go benchmarks), about 8 times yrs's time -> 2.05 to 2.09.
- **Encoding walks the client lists** instead of building a state vector map per call: B3 encoding V1 94 -> 30 us, about 5 times yrs's time -> 1.7 to 1.9 (2.85 for B3.2, whose values are objects). Client lists no longer reserve 16 cells each up front (a third of the bytes allocated loading a 489-client document): B3 parsing 6% faster.
- **Array inserts check each value once and allocate nothing per value.** The writable check moved every checked value to the heap, and `InsertRange` / `Push` walked the values three times: one `InsertRange` of 6,000 numbers (B1.9) took 113 us and 6,031 allocations, now 14 us and 31; against yrs 7.7 times -> 1.5. The first unsupported value is still the one named, checked on the caller's value before any normalization, and nothing is inserted when one fails.

### Tests

- **The Go client in Hocuspocus mode against the ygo server.** `TestClient_HocuspocusAgainstYgoServer` syncs a client in Hocuspocus mode (the server's base endpoint) with a y-websocket client of the same document, both ways; nothing had checked the client against ygo's own Hocuspocus endpoint.
- **State vector snapshots are checked against the client lists.** Under the `ygoverify` build tag every snapshot a transaction takes is compared with a state vector built from the client lists, and every reader that moved from maps to snapshots (the transaction's update, squash, undo's insertions and their order, event `adds`, the format cleanup, the change checks) also runs the map code it replaced and compares. New tests pin the bytes of updates emitted after a follow-up and a pending release as 79c15a1 wrote them, undo's deletion order across clients, the public state maps read after later transactions and from several goroutines, and the snapshot store (random against a map, re-sharding inside a transaction, ownership after publication, the epoch counter wrapping).
- **A webhook retry test no longer moves its clock too early.** `TestRetries/a newer window during the wait` waited for "one timer set", which the retry's timer satisfies until the lane stops it; moving the fake clock between the lane computing its backoff and setting the backoff's timer left that timer due after the moved clock, and the test timed out (once, in the local gates under load). It now waits for a timer set after the retry's. With both windows widened by sleeps, the old test fails every time and the new one passes.

### Infrastructure

- **CI checks the documentation** (job `docs`): every relative link and anchor in the repository's Markdown resolves (`tools/check-doc-links.py`, offline, with GitHub's heading ids), and every Go sample of README.md and the guides is a gofmt-formatted program that builds, and that runs and prints what the page shows where the page shows output (`TestDocSamples`, with `YGO_DOC_SAMPLES=1`; samples with a server and clients on a local port included). A fragment must name a test that uses what it shows. `check-fixture-counts.mjs` checks the counts in docs/compatibility.md as well as the README's.
- **CI runs the suite with the `ygoverify` tag** (core at the Go floor, the nested modules in the workspace, both backplanes).
- **CI checks ygo against yrs** (job `cross-yrs`): every workload replayed in both engines must reach the same documents. No timing in CI.
- **The mobile CI jobs tidy the binding module before they bind it.** They point gomobile at the checkout's core and persist/sqlite; when the checkout's persist/sqlite needs newer modules than gomobile/go.sum lists (modernc.org/sqlite 1.64.0 here), the Android job's bindings test failed on a missing go.sum entry. Both jobs (and `gomobile/swift/check.sh`) run `go mod tidy` after the replace directives.
- **Dependabot leaves ygo's own modules alone in the released modules.** The release process moves a nested module's requirement of the core (a library keeps the lowest core it works with; gomobile and the commands pin the core they are released with), so the weekly pull requests bumping it, which went stale, stop. The examples still follow the latest release.
- **gomobile: iOS in CI.** A job on macOS 26 binds the package for device and simulator, links the Swift tests in `gomobile/swift` for a device and runs them on an iOS simulator: text, map, XML and subdocument listeners, client IDs, errors thrown to Swift, edits from several threads. It fails unless every test in the Swift sources ran and passed (read from the result bundle). `gomobile/swift/check.sh` runs the same by hand without changing the checkout.

### Documentation

- **Guides in `docs/`, the README as the entry.** The README's usage sections, its status table and the fixture inventory moved into guides indexed by [docs/README.md](docs/README.md): getting started, shared types and values, events and origins, history (undo, snapshots, attribution), subdocuments, sync (the update utilities, early updates, the y-protocols messages, awareness), compatibility with yjs (the checks, every known difference in one list, the status of each layer), the Go client, the server package (who may connect, hooks, documents in memory and in storage, limits, deployment), persistence and scaling out. yserve.md, logging.md and the module READMEs stay where they are. The README went from 365 lines to 184.
- **Statements that were wrong:** the README said the iOS xcframework is built by hand and that the iOS bind does not run in CI (CI binds both, and runs the Swift tests on a simulator, with this release's iOS job); `client.Options.Hocuspocus` said yserve does not serve the Hocuspocus protocol (its base endpoint does since 1.37.0); `Doc.OnUpdate` named an update-event divergence resolved in 1.48.0; the `persist` package named `internal/persist/sqlite` for the `persist/sqlite` module; the status table counted 7 deep and XML event scenarios (9).
- **BENCHMARKS.md: ygo against yrs measured again after the B1.9 and B3 changes** (14 Dec, ygo 540d821; the 13 Dec reports stay in `benchmarks/cross/results`). The gaps left are in docs/tech-debt.md with their causes: B3 apply (per-document allocations), B3.4 and parsing (a boxed value per decoded number), the key order of objects when encoding, V2 encoding.
- **gomobile: a listener's bytes in Swift are valid only during the call.** gobind hands Go's memory to Objective-C without copying, so a Swift app must decode or copy them before the callback returns (README, package doc). Kotlin and Java get a copy.

## [1.71.1] - 2026-12-11

A patch release in three modules: client IDs reachable from Swift and Kotlin (`gomobile/v1.71.1`), a JetStream backplane that stops delivering when it unsubscribes (`server/backplane/nats/v0.2.2`), and a server that stops applying Backplane deliveries to a document it let go.

### Added

- **gomobile: client IDs in Swift and Kotlin** (`gomobile/v1.71.1`, which requires core v1.71.0). gobind binds no uint64, so the client-ID methods were Go-only. `NewDocWithClientID64`, `Doc.ClientID64`, `NewAwarenessWithClientID64`, `Awareness.ClientID64` and `Client.ClientID64` take and return int64 (Kotlin `Long`, Swift `Int64`). A fixed ID must be in [1, 2^53-1] for a document (zero would draw a random ID; a JavaScript peer misreads more than 53 bits) and [0, 2^53-1] for an Awareness; another ID is an error. The getters return -1 for an ID above 2^63-1, which only the Go-only uint64 constructors can make. An app can now skip its own entry in the presence snapshot: its key is `Client.ClientID64` in decimal (for -1, which only a document made by the Go-only constructor can give, the key is `Client.ClientID`). The bindings test checks each form in its own Java class and Objective-C interface.

### Fixed

- **NATS JetStream backplane (`server/backplane/nats/v0.2.2`): no update is admitted after unsubscribe or Close returns.** nats.go can deliver after `ConsumeContext.Stop` returns: a pull subscription unsubscribes later in its cleanup goroutine, and an ordered consumer's reset can start a new one after the stop. The adapter now closes admission itself, before it stops the consumer, also for a subscription that `Close` meets while `Subscribe` is still making its consumer. Deliveries of one subscription are serialized by the adapter, as the Backplane contract promises, also while a reset's new consumer runs beside the old one. Found when `TestJetStream_UnsubStopsDelivery` failed once under load.
- **The Backplane contract says what unsubscribe guarantees:** once unsub returns no further update is admitted; a call admitted just before may still run, because unsub does not wait (so onUpdate may unsubscribe).
- **Server: a copy the server let go takes no more Backplane deliveries.** A delivery the backplane still made after the server evicted, dropped or closed a document applied to that copy: its observers ran, and a format cleanup its commit made was stored, published and reported. Each copy now stops taking deliveries as it leaves the registry, and before every unsubscribe (CloseDocument: before its final flush, while the copy is still registered as closing). A delivery that read the copy's state just before still applies (docs/tech-debt.md).
- **gomobile/README.md named bindings that do not exist** (`GomobileNewDocWithClientID`, `NewDocWithClientID(long)`, `NewAwareness(long)`); it now names the int64 forms.

## [1.71.0] - 2026-12-11

One release for the mobile SDK's XML listeners and subdocuments (`gomobile/v1.71.0`), the core API they need (text attributes, `Doc.ListenerDrops`), and an undo fix the differential fuzzer found.

### Added

- **gomobile: XML change listeners** (`gomobile/v1.71.0`, which requires core v1.71.0). `XmlFragment.ObserveChanges` / `XmlElement.ObserveChanges` (`XmlChangeListener`) and `ObserveDeepChanges` (`XmlDeepChangeListener`) give the core's `XmlEvent` as JSON: the child delta with each inserted child as a snapshot of its subtree (an element's attributes and children, an XmlText's attributes and content as a Quill delta), the attribute `keys` with the value after the transaction, and yjs's `childListChanged` / `attributesChanged`; a deep listener gets every event under the node with its path and kind. `XmlText` gets `SetAttributeJSON` / `GetAttributeJSON` / `AttributesJSON` / `RemoveAttribute`.
- **gomobile: subdocuments.** `NewDocWithOptionsJSON` takes yjs's Doc options as JSON (`guid`, `autoLoad`, `meta`, `collectionid`, `shouldLoad`, `gc`; an unknown key is an error); `Map.SetSubdoc` / `GetSubdoc`, `Array.InsertSubdoc` / `GetSubdoc`; `Doc.ObserveSubdocs` with a `SubdocsEvent` whose `Added(i)` / `Removed(i)` / `Loaded(i)` are the subdocuments; `GUID`, `ShouldLoad`, `AutoLoad`, `MetaJSON`, `CollectionID`, `IsDestroyed`, `Load`, `IsSameDocument`, `SubdocGUIDsJSON`. Every `Doc` the package returns for one document shares its listeners, through a registry that keeps no document alive.
- **gomobile: the bindings are checked.** A test runs gobind and fails when it leaves out anything not listed in `gomobile/bind-skips.txt`, or when a listener or subdocument signature is missing; CI runs it in the Android bind job. It found that the methods with a uint64 (`NewDocWithClientID`, `Doc.ClientID`, `NewAwareness`, the `ClientID` of Awareness and Client) were never bound (docs/tech-debt.md).
- **`Doc.ListenerDrops`:** how many times a destroy dropped a document's listeners (twice for a removed subdocument: the removal and its echo), so code that registered one can tell it must register again; gomobile uses it.
- **Attributes of a text as a whole, as yjs YText.** `Text.GetAttribute`, `Attributes`, `SetAttribute` and `RemoveAttribute` (yjs getAttribute, getAttributes, setAttribute, removeAttribute): keyed values on the text itself, apart from its characters and their formatting, which XmlText uses for a node's attributes. A change reaches observers as `TextEvent.Keys`. 6 scenarios from yjs 13.6.33 (`testdata/text-attr-fixtures.json`) on a root text, a nested text and an XmlText, read from V1 and V2 and written through ygo's API byte for byte.

### Fixed

- **gomobile: a null embed in a text change event is `{"insert":null}`.** `Text.ObserveChanges` wrote `{}` for an embed whose value is null (yjs `insertEmbed(i, null)`), so an editor applying the delta lost an item and its positions drifted.
- **Undo no longer restores pieces cut off while it restores.** A step's deleted items are now collected before any is restored, as yjs fills its `itemsToRedo` set first. Restoring one item can cut another: an item whose earlier restored copy `getItemCleanStart` cuts. ygo walked the deleted clocks while restoring and also brought back the piece cut off that way, so the update differed from yjs's. The differential fuzzer found it (seed 24219046): a format from another peer split a surrogate pair in text a redo had restored, and the next restore wrote the two U+FFFD halves yjs leaves out. The shrunk scenario is in the fuzzer's corpus. 1.69.0 and 1.70.0 have it too.

## [1.70.0] - 2026-12-10

One release for three changes to the core API: subdocuments that behave as in yjs, observers on XML nodes and deep observers on texts, and less allocation when encoding (`gomobile/v1.70.0` too).

**Upgrade impact.** Subdocuments now behave as in yjs, which changes what existing code sees: a locally added subdocument is reported loaded, `Map.Get` / `Array.Get` return a subdocument's `*Doc` instead of nil, a removed reference is reported twice and its handle loses its document listeners, `Subdocs()` lists referenced GUIDs only, and subdocument handles have GC on unless the reference says `gc:false`. Deep observers above XML nested in a Map or Array get `*XmlEvent`. Details under Changed.

### Added

- **Observers on XML nodes and deep observers on texts, as yjs.** `XmlFragment.Observe` / `XmlElement.Observe` take an `XmlEvent` (yjs YXmlEvent): `Delta` for the child list (children as `*XmlElement` / `*XmlText`), `Keys` for the attributes whose value changed, and yjs's raw `ChildListChanged` and `AttributesChanged` (an attribute set and removed in one transaction is in `AttributesChanged`, not in `Keys`). A transaction that changes an element's children and attributes gives one event with both. `XmlFragment.ObserveDeep` / `XmlElement.ObserveDeep` get the events of the node and everything under it, with paths, as y-prosemirror observes its fragment. `Text.ObserveDeep` (and `XmlText.ObserveDeep`) get the events of shared types a peer embedded in the text (`ytext.insertEmbed(i, new Y.Map())`), their path segment being the embed's UTF-16 index. 9 scenarios from yjs 13.6.33 (`testdata/deep-event-fixtures.json`), each checked on a receiver applying the updates as V1 and V2, and the 5 that ygo's API can write also on a writer replaying the edits; the differential fuzzer observes the XML root too, with a corpus scenario that does.

- **Subdocument options and handles, as yjs.** `Options` gains `AutoLoad`, `Meta` (any lib0 value, written in the reference), `CollectionID` (yjs collectionid, not written; a subdocument without one takes its parent's when added) and `DeferLoad` (yjs `shouldLoad: false`), with `Doc.AutoLoad`, `Meta`, `CollectionID` and `IsDestroyed`. `Map.SetSubdoc` and `Array.InsertSubdoc` insert a document made with those options as a reference (yjs `map.set(key, doc)`, `array.insert(i, [doc])`), with the options yjs's ContentDoc writes (gc:false, autoLoad, meta, in that order, meta with the key order of objects a peer wrote); `Array.GetDoc` reads one back; `ErrSubdocInUse` refuses a handle that is or was a reference, or the parent. Every reference has its own handle, as yjs gives each ContentDoc its Doc: two references with one GUID are two subdocuments, and `Doc.GetSubdocs` lists the handles. `SubdocsEvent` gains `AddedDocs`, `RemovedDocs` and `LoadedDocs`, and `SubdocRef` (an XML attribute holding a subdocument) its `Doc`.
- **`Doc.Load` reports to the parent, as yjs `load()`.** On a subdocument with a live reference that is not marked yet, the parent reports it in `OnSubdocs`' Loaded: in the open transaction when called in one's body, in a transaction after the commit's other follow-ups when called from a callback of the commit, otherwise in a transaction of its own, at once or when the lock is next released. Load never blocks. A handler's panic in that transaction comes out of Load (or of the call that released the lock), and the subdocument stays unmarked, as yjs leaves `shouldLoad` false when its transaction throws.
- **Undo restores subdocument references.** Undoing the deletion of a reference (or redoing its insertion) brings it back with a new handle built from the options it was written with (yjs `ContentDoc.copy`), reported added, and loaded when it has autoLoad.
- 20 subdocument scenarios from yjs 13.6.33 (`testdata/subdoc-event-fixtures.json`): the events, the destroy echo of each removed reference included, every subdocument's options after every step, for receivers of V1 and V2 updates in order and in reverse (references waiting in the pending queue first) and, for the 17 that ygo's API can write, a writer, and the bytes.

### Changed

- **Subdocument lifecycle as yjs.** Each change below was a difference recorded in docs/tech-debt.md.
  - A locally added subdocument is marked to load from the start (a new yjs Doc has `shouldLoad` true; `Doc.ShouldLoad` of any document made without `DeferLoad` is true), so its transaction reports it added and loaded. A subdocument added and deleted in one transaction is reported loaded when it was marked, as yjs keeps `subdocsLoaded`.
  - Added subdocuments take the parent's client ID at the end of their transaction (after a remote collision's new ID), as yjs.
  - A removed reference's handle is destroyed after the event (`IsDestroyed`), and its destroy reports it removed once more in a transaction of its own, as yjs's `Doc.destroy` does: handlers see `Removed` twice, and `OnAfterTransaction` sees that transaction. The destroyed handle drops its document listeners (`OnUpdate`, `OnUpdateV2`, `OnAfterTransaction`, `OnSubdocs`), as yjs's destroy drops its listeners; observers of its shared types stay.
  - `Map.Get`, `Array.Get` / `Range` / `ToSlice`, map key `OldValue`s and array deltas give a subdocument's `*Doc` (they gave nil); `Array.Get` also gives XML nodes a peer put in an array (it gave nil).
  - `Doc.Subdocs` lists the GUIDs of referenced subdocuments (once each, in the order they were added); a GUID deleted and re-added in one update, or still held by a second reference, stays listed. `Subdoc(guid)` returns the first referenced handle with that GUID, else a handle cached per GUID that a reference arriving later does not adopt; `PutSubdoc` / `RemoveSubdoc` act on that cache.
  - The handle of a reference a peer sent has GC on unless the reference says `gc:false`, and `SetDoc` makes its subdocument with GC on (it was off in both), as yjs.
  - Options yjs reads from a reference but never writes (`shouldLoad`, `collectionid`) count when the reference integrates in the update that carried it and are dropped when it waits in the pending queue, as yjs re-reads queued structs from their bytes.
- **XML nested in a Map or Array reaches deep observers as `*XmlEvent`.** A deep observer on a Map or Array holding an XmlFragment or XmlElement (only a peer can nest one: ygo has no local API for it) received a `*MapEvent` for an attribute change of that node and an `*ArrayEvent` for a child change, and when both changed in one transaction the child change was lost. It now receives one `*XmlEvent`, as yjs gives a YXmlEvent. A type switch on the events adds a case:

  ```go
  case *ygo.XmlEvent:
  	// e.Keys (attributes), e.Delta (children), e.Path
  ```

### Fixed

- **gomobile** (`gomobile/v1.70.0`): change events give null for a subdocument, as `GetJSON` does (the core gives its handle from 1.70.0). The module requires core v1.69.0.
- **`Text.InsertEmbed` and `ApplyDelta` refuse a shared type as an embed** (`ErrSharedTypeEmbed`) instead of storing it as an empty object; `ToDelta` now gives such types for a text a peer wrote, and yjs refuses to integrate a type that is already in a document.
- **`Text.ToDelta` and `Text.Range` include shared types embedded in the text.** A text holding a type a peer embedded (yjs `insertEmbed(i, new Y.Map())`) counted it in `Length` but left it out of `ToDelta` and `Range`, so the delta of "a", a map, "b" read "ab". The type is now an embed of the delta (`DeltaOp.Embed`, `ChunkEmbed`) as `*Map`, `*Array`, `*Text` or an XML node, as yjs `toDelta` gives it.

### Performance

- **Encoding sorts with `slices` and builds the full-state delete set in one pass.** The delete set of `EncodeStateAsUpdate`, `EncodeDiff` and snapshots is built by walking each client's cells once (a deleted cell continues the previous range or starts one) instead of an `IdSet.Insert` per deleted cell, the client and range sorts of the encoders use `slices.Sort`/`SortFunc` instead of `sort.Slice`, and the encoder of a document with updates waiting starts each client's walk at the cell holding the remote's clock. Bytes are unchanged.

## [1.69.0] - 2026-12-09

One release for three changes: a load `Shutdown` can stop, the server's client ID width, and the mobile SDK's view of what a document cannot integrate yet (`gomobile/v1.69.0`).

### Added

- **`server.Options.OnLoadDocumentContext`:** `OnLoadDocument` with a context; when set it is called instead. The context, also the Store's load's, ends with the caller's (an `OpenDocument` or `Apply` ctx, an HTTP sync request whose client went away) and when `Shutdown` begins. A load that then fails refuses its connection (1001), its HTTP request (503) or its server operation (`ErrServerClosed`), with no load failure logged; one that succeeds anyway goes on (its connection is refused at admission). Before, a load could not be told to stop, and one that never returned kept `Shutdown` from finishing; a hook that ignores its context still does.
- **gomobile: what a document cannot integrate yet** (`gomobile/v1.69.0`): `Doc.PendingJSON()` gives `{"structs":N,"deleteRanges":N,"missingFor":[...]}` as `ygo.Pending` counts them, the clients as decimal strings (a client ID past 2^53 survives a JSON number parser), `[]` when none; `Doc.PendingUpdate()` and `PendingUpdateV2()` give the bytes. The module requires core v1.68.1.
- **`server.Options.ClientIDBits`:** the width of the random client IDs the server's documents draw, 32 (the default) to 53, as `ygo.Options.ClientIDBits` sets it for an application's documents since 1.64.0. The IDs the server's documents draw (its writes and format cleanups, and a new one after a collision) take this width; a cluster of many instances draws fewer equal ones with more bits. Seeds keep their producer's IDs. `New` panics on another value.

### Tests

- A load waiting in `OnLoadDocumentContext`, or in a Store's `GetUpdates`, ends when `Shutdown` begins: the connection is closed with 1001 and not admitted, no document stays, nothing is logged as a load failure. An `OpenDocument` load ends with its ctx, or with `ErrServerClosed` at `Shutdown`; an HTTP sync read, with 503. With both load hooks set, the context one is called. The server's documents draw `ClientIDBits`, with a Store and without, after a reload too. gomobile's pending accessors match the core's, byte for byte, with a client past 2^53, and give zero counts, `[]` and nil for an empty document.
- More load outcomes: a seed that fails after the cancel, a load that ignores it and succeeds, the Backplane subscription let go before the Backplane closes, an HTTP client that goes away, a Hocuspocus key, `ApplyUpdate` and an HTTP POST. A collision keeps the 53-bit width. gomobile's counts and client order ("2" before "10"), and a deletion alone.
- 16 mutation controls, each caught.

### Known and not fixed

- `OnLoadDocument`, without a context, and a hook that ignores its context still hold `Shutdown`; so do a wait for the server's document lock and `persist.LoadDoc` replaying what `GetUpdates` returned.

## [1.68.1] - 2026-12-09

The core is unchanged from 1.68.0; this release is `cmd/yserve/v1.68.1`, which requires it.

### Changed

- **yserve closes the connections still open on SIGINT/SIGTERM** (`cmd/yserve`, `Server.Shutdown`): it stops accepting connections, closes the WebSockets with 1001 (going away) so clients reconnect elsewhere, waits for their disconnect hooks, then flushes. With `-webhook-url` and `-webhook-events disconnect`, the receiver now gets the disconnects of clients connected at shutdown, as Hocuspocus's `destroy()` sends them.

### Tests

- yserve: a client still connected at shutdown is closed with 1001 and its disconnect request reaches the receiver before yserve returns, with exit code 0. 20 mutation controls on yserve's webhook flags and shutdown, each caught.

## [1.68.0] - 2026-12-09

### Added

- **`Server.Shutdown(ctx)`:** stops a server as Hocuspocus's `Server.destroy()` does. It refuses new WebSocket and Hocuspocus connections, new Hocuspocus keys and HTTP sync requests (503), closes every open WebSocket with 1001 (going away), waits for their disconnect hooks and for the HTTP sync requests running, and then does what `Close` does. It returns when that is done, or when ctx ends (the rest goes on; a later call returns the result). A final flush that failed after it began is reported as `ErrFlushFailed`. `Close` keeps its contract: connections still open keep working after it.

### Changed

- **`Close` stops Backplane deliveries before it waits for the documents' outboxes.** A delivery applied later could queue a change after the wait, stored and published after the flush or the Backplane's close. Deliveries already applying are waited for, and later ones are dropped, as they were once the Backplane closed. The background loops are waited for within ctx; one still running is reported in the error instead of holding `Close`.
- **A Backplane whose `Close` panics** is an error of `Close`. Before, the panic left a lock held, and the next `Close` waited for ever.
- **A Store whose `Flush` panics in a final flush** (a document going idle or unloaded, or `Close`'s walk) is logged as a failed flush instead of ending the goroutine that flushed. Before, it ended the connection's release before its disconnect hook, or the process from the idle sweep or `CloseDocument`.

### Tests

- Two instances on one Store and one Backplane: each edit is stored once, by the instance its client sent it to, never again by the instance the Backplane brings it to (what reearth/ygo's `Server.PersistLocalOnly` turns on since its v1.58.0; here it is the only behaviour). An update waiting for one the other instance holds is stored as it came, and the relayed update that releases it stores nothing more. A server loading the document from the Store alone has every edit. One case stores bytes twice and is pinned: a client's update that releases content the Backplane brought is stored with that content (docs/tech-debt.md, "A shared Store gets released content twice").
- `Shutdown`: closes a y-websocket connection, a Hocuspocus socket with two keys and one with none (1001), every disconnect hook run first; refuses upgrades and HTTP sync afterward (503); waits for a handler held in `DocNameFn`, an HTTP request held in `OnHTTPRequest` and a socket held after its accept, and admits none of them; a load across the barrier is refused after it and its document let go, while the caller returns on its ctx and a later call gets the result; a failed or panicking final flush is `ErrFlushFailed` with the disconnect hook still run; concurrent `Shutdown` and `Close` calls, and a `Shutdown` after a `Close` that left a connection working. A Backplane delivery after `Close` is dropped. A plain `Close` whose Backplane panics returns an error.
- 19 mutation controls, each caught.

### Docs

- `Options.Backplane` says what a cluster on one Store needs: every instance with the Store set, no Store of its own per instance, each change stored as it is applied.

### Known and not fixed

- `OnLoadDocument` has no context, so a load that never returns keeps a `Shutdown` from finishing (its caller still returns on its ctx). A Backplane delivery `Close` drops may be stored nowhere. yserve still calls `Close` on SIGTERM until its next release.

## [1.67.1] - 2026-12-08

The core is unchanged from 1.67.0; this release is `cmd/yserve/v1.67.1`, which requires it.

### Added

- **yserve sends webhooks** (`cmd/yserve`): `-webhook-url` points it at a receiver written for Hocuspocus's webhook extension, with `-webhook-events` (change by default; connect, disconnect, create, update), `-webhook-debounce`, `-webhook-debounce-max-wait`, `-webhook-timeout`, `-webhook-retries`, `-webhook-request-headers` and `-webhook-close-timeout`. The signature key comes from `YSERVE_WEBHOOK_SECRET` only, never a flag. A URL with a user name or password is refused, and the receiver is logged by its origin only. A flag error no longer quotes the argument. The flag package's errors did: `yserve ---webhook-url=https://...` printed the URL, and an unset variable before `-http-sync-token` could print the token. Now the error names the flag only, and only when it is one of yserve's. The `-origins`, `-path-prefix`, `-log-level` and `-log-format` errors no longer quote their values either. Request headers are off by default, as in Hocuspocus 4. At shutdown the webhook sends what it holds after the server closes, within `-webhook-close-timeout`. Connections still open then are cut without their disconnect requests (docs/yserve.md, "Webhooks in yserve").

### Tests

- yserve: each misuse of the webhook flags is refused without echoing the URL or the secret. A client's visit reaches a receiver as connect, create (whose answer seeds the client's document), change and disconnect requests, signed with the env secret, with and without request headers. An empty key still signs. A debounced change is sent at shutdown before `run` returns. A receiver that never answers holds the shutdown only until `-webhook-close-timeout`, with exit code 1. A listen failure with a webhook exits 1 and closes the webhook. Flag errors quote no argument; the secret is not read without `-webhook-url` or for `-h`; a client's `Cookie` and `Authorization` reach the receiver only with `-webhook-request-headers`. 19 mutation controls, each caught.

### Known and not fixed

- Connections still open at shutdown are cut when the process exits, and their disconnect requests are not sent; `Server.Shutdown` is its own item (docs/tech-debt.md, "Server.Close leaves live connections open").

## [1.67.0] - 2026-12-08

### Fixed

- **The webhook no longer writes the receiver's URL into errors and logs.** Since 1.63.0 a failed request was logged with net/http's error, which quotes the whole URL, userinfo and query included, and so does a redirect's error and the `Location` it refused. `New` also quoted an invalid URL in its error. Now a request's error names only the kind of failure (`webhook: request timed out`, `connection refused`, `too many redirects`, ... docs/logging.md); it wraps nothing, so the receiver URL appears at no depth of its chain. `errors.Is` still reports `context.Canceled` and `context.DeadlineExceeded`. `New`'s error no longer quotes the URL. The default client stops after 10 redirects, as net/http's does. A connect or create answer that is not JSON is reported without the decoder's text, which quotes the answer.
- **Two `Server.Close` calls at once no longer panic.** Both stopped the versioning loop, the awareness sweep and the idle sweep, so a stop channel was closed twice. The second call now waits for the first's stops, and the Backplane is closed by one call at a time. What `Close` does is otherwise unchanged.

### Tests

- A sentinel credential in the receiver URL's userinfo, path and query goes through every failure kind: a refused connection, a timeout, a cancellation, a 500 answer, a redirect to a URL holding it, a malformed `Location`, a redirect loop, an untrusted certificate, a TLS version the receiver refuses, a custom `Client` whose error quotes it, an answer cut short, an answer whose read error quotes it, and connect and create answers that are not JSON. It also goes through a connect refusal, a create failure, a change request that is refused or answered 500, and a request `Close` cancels. It appears in no text or JSON log line and in no error at any depth of its chain.
- 20 rounds of 16 concurrent `Close` calls while a forced `CloseDocument` admitted before them is in its final flush, under -race, with versioning, both sweeps and a Backplane that reports two `Close` calls at once. A second `Close` still flushes a document a live connection holds.
- 16 mutation controls, each caught.

### Known and not fixed

- `Server.Close` still leaves open connections running (docs/tech-debt.md, "Server.Close leaves live connections open"): a `Server.Shutdown` that closes them first, as Hocuspocus's `destroy()` does, is its own item, with the requirements four plan reviews found.

## [1.66.0] - 2026-12-08

### Added

- **Webhook `create` (`server/webhook`):** when a document becomes resident and its first WebSocket or Hocuspocus connection is admitted, the receiver is asked for its content, as Hocuspocus's webhook extension asks from `onLoadDocument`; each root the answer names that is still empty is seeded from its ProseMirror JSON. `webhook.ProseMirrorToYdoc` is the conversion Hocuspocus's TiptapTransformer makes (prosemirror-model's `Node.fromJSON` against Tiptap's StarterKit schema, `webhook.StarterKitSchema`, or `Config.Schema`, then y-prosemirror's `prosemirrorToYXmlFragment`), byte for byte with the same client ID; `Config.ToYdoc` replaces it. The seed's items take a client ID derived from their bytes, so two instances seeding one document from the same answer hold one copy.
- **`server.Options.OnSeed`:** fills a document once per residency, from the first admitted connection (after its connect and authentication hooks accepted it, with its request and context), on a goroutine of its own; each returned root is applied as a server write if it is still empty, to the same residency only. `Close` ends the seeds and drops what comes after. HTTP sync and server-side opens do not seed.
- **`server.DocRef.Seeded`:** a private copy of a document with seeds applied as the server applies them, for a hook that composes seeds: the webhook gives the application's `OnSeed` the document with its own seeds in it, as Hocuspocus's configured hook sees what its extensions loaded.
- **`DeltaOp.AttributeKeys`:** the order of an insert's attribute keys, as a JavaScript attributes object holds them, which decides the order yjs writes the format markers in (it was ascending, README gap). Events leave it unset; it is omitted from JSON.

### Fixed

- **`Document.Close` and the end of an HTTP sync read count their operation done even when letting the document go panics** (a Store whose `Flush` panics on the final flush). `Server.Close` waited for that operation until its context ended, then returned an error.

### Tests

- 41 more webhook fixture checks (152): 35 ProseMirror documents converted as the TiptapTransformer converts them, and 6 create answers a running Hocuspocus 4 server seeded documents from, compared root by root with ygo's server.
- `OnSeed`: once per residency and never for a refused connection (y-websocket and Hocuspocus), only into empty roots, a result for a document let go dropped, `Close` during a seed, no seed for HTTP sync and server opens, errors and panics logged, a hook that panics during a seed's write, or a Store's `Flush` when the seeds let the document go, logged instead of ending the process (`panic applying a seed`). `ProseMirrorToYdoc` refuses client ID 0, which a ygo document cannot take, and IDs past 2^53-1.
- 46 mutation controls, each caught.

### Known and not fixed

- docs/tech-debt.md, "Webhooks: where they depart from Hocuspocus 4": `create` runs beside the first sync (a client may see the document empty first), the seed is stored and reported to `OnChange`, object-valued node attributes keep no key order.

## [1.65.0] - 2026-12-08

### Added

- **What a document holds that it cannot integrate yet:** `ygo.Pending(d)` (`PendingStats`: the structs and delete ranges queued and the clients they wait on, ascending, as reearth/ygo's `Doc.PendingStats` reports them) and `ygo.PendingUpdate(d)` / `PendingUpdateV2(d)` (the queue as one update: yjs's `pendingStructs.update` and `pendingDs` merged as `mergeUpdatesV2` merges them, an empty update first). The length of the update measures what a peer left waiting, for a server that bounds it. Call them after `ApplyUpdate` returns.

### Tests

- The 84 pending state and pending merge scenarios record yjs's queue after their updates (`testdata/gen/pending-of.mjs`); `PendingUpdate`, `PendingUpdateV2` and `Pending` are checked against it after V1 and V2 replays, byte for byte, with two new scenarios written by hand (touching delete ranges, a zero-length item at clock 0 waiting on another client). A cyclic history no yjs writer produces is pinned where ygo keeps more than yjs.
- `TestHocuspocusAwarenessBackplaneAndSweep` took the first awareness message after the relay for the sweep's removal; on a slow runner another one comes first. A CI flake, fixed in the test.
- 8 mutation controls, each caught.

### Known and not fixed

- docs/tech-debt.md, "What a document cannot integrate yet (1.65.0)": the update is the merged form, not yjs's raw buffers; a cyclic history no yjs writer produces leaves more in ygo's queue; gomobile has no accessor yet.

## [1.64.1] - 2026-12-08

gomobile only (`gomobile/v1.64.1`, which requires the core v1.64.0); the core library is unchanged since 1.64.0.

**Upgrade impact** (`gomobile`): a whole JSON number given to `Map.SetJSON`, `Array.PushJSON` or `InsertJSON` is written as an integer, as yjs writes `JSON.parse` of the same text, where it was a float64: the update bytes change, and JavaScript peers read the same number. `XmlElement.HasAttribute` counts attributes of every type, where it counted strings only. A NaN or infinity in a value renders as `null` in its place, where the whole value was `null` (and a change event lost its whole JSON).

### Added

- **Typed XML attributes in gomobile:** `XmlElement.SetAttributeJSON`, `GetAttributeJSON` and `AttributesAnyJSON` (JSON.stringify of yjs's `getAttributes()`: an undefined value leaves its key out), on the core's `SetAttributeAny` / `GetAttributeAny` / `AttributesAny` (1.64.0).

### Fixed

- **JSON numbers were written as float64.** `encoding/json` reads every number as a float64, and ygo writes a whole float64 as a float64 where lib0 writes a JavaScript integer as a varint. The JSON setters now store a number that is whole and within ±(2^31-1) as an integer, whatever its literal (`1`, `1.0`, `1e0`), as lib0 writes `JSON.parse` of it; `-0` and other numbers stay float64, a literal past the float64 range an infinity. The bytes are yjs's (fixture: `{"a":[1,-0,3000000000,1.5],"n":2,"s":"x"}`). Trailing data after the value is an error.
- **One NaN or infinity made a whole value `null`** in `GetJSON`, `ToJSON` and `AttributesJSON`, and made a change event's JSON empty; it now renders as `null` where it is, as JSON.stringify writes it.

## [1.64.0] - 2026-12-08

**Upgrade impact**: `Map.Set`, `Array.Insert`, `InsertRange` and `Push` panic on a value lib0 Any cannot write (a `[]string`, a `uint64`, a struct, a shared type), before the document changes. Such a value used to be stored and made every later encode of the document panic, so code that passed one already failed; the panic now comes at the call, with an error wrapping `ygo.ErrUnsupportedValue`. A `[]byte` value is written as binary content, so the update bytes of such a write change (JavaScript peers read a `Uint8Array` either way). `XmlElement.ToString` and `XmlFragment.ToString` now write typed attributes and formatted text as yjs's `toString` does.

### Fixed

- **A value lib0 Any cannot write broke the document for good.** `Map.Set(txn, "k", []string{"a"})` (likewise a `uint64`, an `int8`, a struct, a pointer, a `json.RawMessage`, a shared type, or such a value inside a `[]any` or `map[string]any`) stored it, and every later `EncodeStateAsUpdate`, sync step and store write of the document panicked: a server holding it failed on every client. Now the setters check the value first and panic with an error wrapping `ErrUnsupportedValue`, naming the type, before anything changes, where yjs throws "Unexpected content type". An array insert is checked whole first, so none of it lands.
- **A `[]byte` was written as an Any value, where yjs writes binary content.** `map.set(k, new Uint8Array(...))` in yjs writes a `ContentBinary` item; ygo wrote a `ContentAny` holding the bytes, and an array insert packed them with the values around them, where yjs gives each `Uint8Array` an item of its own. Documents read the same in JavaScript; update and state bytes differed. Now they are yjs's. Documents written before keep their items.
- **An empty `[]byte` read back as nil after an undo or a redo**, and so rendered as `null` instead of an empty buffer.
- **`XmlElement.ToString` and `XmlFragment.ToString` left out attributes that are not strings** and wrote formatted text as plain text, sorting attribute names by UTF-8 bytes. They are now yjs's `toString`: values as JavaScript's `String()` writes them (`2`, `true`, `null`, `undefined`, `1,2` for an array, `[object Object]` for an object), names in UTF-16 order, an `XmlText` child with a tag per format (`<bold>hi</bold>`), an attribute named `__proto__` holding an object adding that object's keys, as yjs's prototype does (a format value's own `__proto__` key, which V1 carries as JSON, stays a key), a format or embed value given as JSON text (`json.RawMessage`) as the value it holds, a `null` in an array as nothing (`,1`), and in time linear in the output.
- **`Map.Get` of an XML type read nil**; it reads the `*XmlElement`, `*XmlFragment` or `*XmlText`. gomobile's `GetJSON` and its array and map change events keep reading such a value as `null`.

### Added

- **XML attributes of any type**, as yjs's `setAttribute` / `getAttribute` / `getAttributes` / `hasAttribute` (BlockNote stores `level`, `checked`, `start` and `colwidth` as numbers, booleans, `undefined` and arrays): `XmlElement.SetAttributeAny`, `GetAttributeAny` (an attribute holding a subdocument reads as `ygo.SubdocRef`), `AttributesAny`, `HasAttribute`. `GetAttribute` and `Attributes` stay string-only.
- **`XmlText.ToXMLString`**: yjs's `YXmlText.toString`, formats as tags. `XmlText.ToString` stays the plain text.
- **`Options.ClientIDBits`**: the width of the random client IDs a document draws, 32 (yjs, the default) to 53 (yrs's `ClientID::random`, the most a JavaScript peer reads exactly), used for the first ID and for every new one after another writer's update took it. Update bytes list clients from the highest down, so a 53-bit ID sorts first, as on a yrs server. Subdocuments the document creates or receives draw with the same width. `Doc.ClientIDBits` reads it.
- **`ErrUnsupportedValue`**, **`SubdocRef`**.

### Tests

- 55 fixture scenarios from yjs 13.6.33 (`testdata/gen/gen-typed-attrs.mjs`, counted in the README total, which is now 981): `Uint8Array` map values and array inserts, typed attributes of every kind, overwritten and removed, a BlockNote-like tree, `__proto__` attributes, an element and a subdocument as attribute values, `toString` of typed attributes and formatted text, also where yjs throws, compared with what yjs's own V1 and V2 readers give; read from yjs's V1 and V2 and, for the 45 that ygo's API can write, written through it, byte for byte.
- The differential fuzzer draws bytes as values and typed attribute values (300 seeds per push, 5,000 run for this release).
- Every unsupported kind through every setter, the document unchanged after the panic; the nesting limit on both sides; a NaN read and set again keeping its bits; empty buffers through events, undo, redo and both formats; array indexes after inserts split by bytes; `ClientIDBits` widths, rejections, collisions and subdocuments.

### Known and not fixed

- A Go caller can write `Undefined` and `BigInt` at the top of an array insert, which yjs rejects there (and reads from a peer); a nested shared type or a subdocument is not accepted as an attribute value by `SetAttributeAny` (yjs accepts both); the `server` package opens documents with the default client ID width; a NaN is written with its bits, so Go's `math.NaN()` is not JavaScript's NaN on the wire. docs/tech-debt.md.

## [1.63.0] - 2026-12-08

### Added

- **Webhooks in the format of Hocuspocus's webhook extension (package `server/webhook`).** A receiver written for `@hocuspocus/extension-webhook` (a Laravel, Rails or Node backend that saves documents, authorizes connections, reacts to changes) works with a ygo server unchanged:
  - Every request is a POST of `{"event": ..., "payload": {...}}` with `X-Hocuspocus-Signature-256: sha256=<HMAC-SHA256 of the body>`; `webhook.VerifySignature` checks it in a Go receiver.
  - `change` carries the document as Hocuspocus's default TiptapTransformer writes it (y-prosemirror's `yDocToProsemirrorJSON` of every root, `webhook.ProseMirrorJSON`), read when the request goes from the copy the change was made to, so a document whose last client left is still sent. It goes once changes pause for 2 seconds, at the latest 10 seconds after the first, with the context and request of the connection that made the last change, as the extension's own debounce sends.
  - `connect` goes while a connection is admitted: an answer other than 2xx refuses it (y-websocket close 1008; Hocuspocus PermissionDenied "Forbidden"), a JSON object answer becomes its context, merged with what the application's `OnConnectContext` returns.
  - `disconnect` goes when a connection leaves, with its context.
  - `update` (ygo's own): the V1 updates of a change window, merged into one, base64. Coalesced updates are merged, not replaced, so nothing in a window is lost.
  - Beyond Hocuspocus: a failed request (network, timeout, 429, 5xx) is sent again after 1, 2 and 4 seconds, the same bytes, unless a newer change waits; a document's requests go one at a time, and after a failure its next one waits too; at most 16 MiB of a document's updates wait (merged, then the oldest dropped); `Transformer` writes another form of the document; `Header` adds headers to every request.
  - reearth/ygo's `provider/webhook` has its own format, which a Hocuspocus receiver does not read, and keeps only the last update of a window.
- **`server.Change.Doc`** (`*DocRef`): the copy of the document a change was made to, readable after the hook returns (`State`, `Read`), also after that copy was let go.
- **`Options.OnDisconnectContext(DisconnectInfo)`**: `OnDisconnect` with the connection's upgrade request and its context as it is when it leaves.

### Changed

- **`CloseDocument` and `Close` wait for disconnect hooks:** `CloseDocument` for those of the connections it closed, `Close` for those already running (a connection that left on its own and let its document go first), each at most the close limit (15 seconds) and `Close` within its context. So a shutdown that closes each document with force, the server, then the webhook sends the last disconnects; the package documentation gives the sequence.

### Tests

- 111 webhook fixture checks from the real code (`testdata/gen/gen-webhook.mjs`; CI regenerates them): 86 roots of 72 documents converted by `y-prosemirror@1.3.7`, byte for byte (nested elements, attributes of every value kind in their order, marks set and removed inside runs, overlapping marks, embeds, embedded and formatted types, a ychange attribute, deleted content, several roots, two clients' concurrent edits, an undefined format value in V2, 24 random sessions, and each case where y-prosemirror throws); 5 raw upgrade requests as Node parses their headers (repeats, cookies, bytes outside ASCII) and Hocuspocus 4 their parameters (`+`, bad `%` sequences, malformed UTF-8); 9 requests of `@hocuspocus/extension-webhook@4.10.0` with their signatures; 3 requests of a running Hocuspocus 4 server for one provider session, replayed against a ygo server (the connect request and its signature byte for byte); 8 debounce schedules of the extension's own function on a virtual clock.
- The scheduler on a fake clock: retries and their backoff, a newer change superseding a failing one (also during the wait) where a disconnect does not, a failed update sent again before the next and given up after its retries, the 16 MiB bound, a lane let go after its backoff, a document's requests in order, a window across two copies of a document, Close sending what waits, a two-instance cluster, the shutdown sequence; the server's `Change.Doc` after eviction and `OnDisconnectContext` on both dialects; under the race detector.
- 76 mutation controls, each caught by these tests.

### Known and not fixed

- docs/tech-debt.md, "Webhooks: where they depart from Hocuspocus 4 (1.63.0)": no `create` event yet (seeding a new document from the answer); `requestHeaders` are the request's headers as Hocuspocus 2 and 3 sent them (Hocuspocus 4 sends `{}`; `NoRequestHeaders`), names sorted; roots in name order; the format cleanup after a change keeps that change's context; per instance in a cluster.

## [1.62.0] - 2026-12-08

**Upgrade impact** (`server`): the server sends on what an update changed in its document, not the bytes it received, to the room's connections, the Store, the Backplane, `OnChange` and `OnChangeFrom` alike.
- An update the document already held (a connecting client's SyncStep2, an update delivered twice) is not sent, stored, published or reported. Code that counted `OnChange` calls per client message sees fewer.
- An update the document held in part goes on as the part it did not hold (the bytes `Doc.OnUpdate` reports for the transaction), so `len(update)` is the size of the change, not of the message. The bytes go on as received when the document had none of them (an edit just made, the usual update) or part of them waits for content the server lacks.
- `Document.ApplyUpdate` and an HTTP sync POST of an update the document held reach no connection, instance or hook; the HTTP `ETag` stays. The Store is still given their bytes as received, and they return its error.
- The format cleanup the server's document runs after an update that changed formatted text is sent on as an update of its own, reported with `Source: SourceServer` and no connection fields.

### Changed

- **The server sends on what an update changed, as y-websocket and Hocuspocus forward the document's `update` event.** Until now it queued to every connection, stored, published and reported the bytes it received, whatever they did. Every client answers the server's SyncStep1 with a SyncStep2 that carries its whole delete set, or two zero bytes: each connect went to the whole room and added a row to the Store, and a client with a local copy re-sent a delete set the size of the document's deletion history each time.
  - Nothing goes on for an update the document held, and the document's revision (the HTTP sync `ETag`) does not move. A Backplane message delivered twice is not queued to the local connections again.
  - An update held in part goes on as the transaction's update: also one whose delete set names items the document had deleted already (a reconnecting client's SyncStep2 with one offline edit and a long deletion history adds the edit to the Store, not the history).
  - The usual update, all of it new, goes on as given and nothing is encoded for it: its cost is unchanged (perf smoke 0.98 to 1.02 against 1.61.0 over two runs; a formatted nested text, whose every remote update is followed by a cleanup transaction, costs the same time and allocations).
  - An update that waits for content the server lacks goes on as given, so the Store and the other instances hold the waiting part too; what it releases later goes on in the transaction's update that released it. So does an update whose known block cut an item for good (through a surrogate pair), which no update event reports.
  - reearth/ygo 1.57.0 added the same for an update held whole (`ApplyUpdateV1Held`); it does not trim one held in part.
- **A write made on the server's side is always stored as received** (`Document.ApplyUpdate`, HTTP sync POST), also when the document held it: the caller is told the write was stored, and the store of the write that first brought the content may still be running, or have failed, here or on another instance.
- `Change` and `Options.OnChange` say what `Update` holds in each case. Content that waited in the pending buffer is reported with the update that released it.

### Fixed

- **The format cleanup the server's document ran after an update was never stored or sent.** It runs for every text the document knows as a text: nested ones (a Text under a map key, an XmlText, so every ProseMirror or Tiptap document) and root texts the application named. The deletion reached the Store, the author and the other instances only because every other client sent the same deletion and the server relayed it as given. It now goes everywhere an update goes, from the instance that ran it, also when the update came over the Backplane (from an outbox of the document, not from the Backplane's delivery goroutine).
- **A Store that refused an update is made whole by the next write.** An update whose `StoreUpdate` failed stayed out of the Store unless it arrived again, and a client does not send it again: the server holds it, so a reconnecting client's SyncStep2 leaves it out. While the Store lacks something a resident document holds, every server write now stores the whole document besides its own rows and returns those stores' errors (`ErrNotStored`; HTTP 500; also for a write that changes nothing), so a write repeated after `ErrNotStored` succeeds only once the Store holds all the document does. A connection's update does the same at most once a second.
- `Document.Apply` sends the updates of the follow-up transactions its commit ran (an observer reading an event's delta) after its own; they were dropped.

### Added

- Log lines (docs/logging.md): `document not stored whole` (Error), for the whole-document store after a refused update; `panic sending on an own change` (Error) and `own changes dropped` (Warn), for the changes an instance makes itself after a Backplane message, which a goroutine of the document's own stores, publishes and reports. `Close` waits for those.

### Tests

- Every place an update goes is checked together (connections, Store rows, Backplane publishes, both hooks, the ETag) over y-websocket, Hocuspocus, HTTP sync, `ApplyUpdate`, `Apply` and the Backplane: an update sent twice, an empty and a whole-state SyncStep2, an update held in part, a delete range held in part, a parked update and its release, a release next to an unrelated park, the format cleanup and a receiver's own cleanup update after it, a known block that cuts a surrogate pair (yjs's bytes) and one retried from the pending buffer.
- A document fed only what went on equals the server's, pending buffer included, and so does a replay of the log: 40 random sessions of three writers with repeats, merged pairs, whole states and updates out of order; six connections writing at once under the race detector.
- Store failures: a refused update and its retry over `ApplyUpdate`, HTTP and a connection; a derived update (released content, a cleanup) refused; a refused update that cut a surrogate pair; two callers applying one update at once with the first store failing; a store that panics; a later update stored before the one it builds on (`Flush` answers `ErrIncompleteLog` and keeps the log).
- A cluster: an instance that parks an update while another receives what it waits for; a cleanup made only by the receiving instance, stored and published back with no client echoing; a hook that calls the server while a load drains its Backplane buffer; a publish held up while the delivery goes on; a panicking hook; a document unloaded and loaded again while its cleanup waits for the Store; `Close` with a cleanup still on its way.
- Stock y-websocket clients (2.1, 3.1), Hocuspocus providers and yjs over HTTP pass against the changed server (the CI jobs).
- 62 mutation controls, each caught by these tests.

### Known and not fixed

- docs/tech-debt.md, "What the server sends on for an update (1.62.0)": a parked update sent again goes on again; updates of two connections writing at once can be sent on and stored in another order than they were applied; a copy the Store is behind on is unloaded as it is when no further update arrives; a connection's update that cut a surrogate pair and that the Store refused is not in the whole-document row; no public function applies an update and reports what it changed (a transport on the core forwards from `Doc.OnUpdate`).

## [1.61.0] - 2026-12-04

### Added

- **Rendering with attributions (package `attribution`, Experimental).** What applications show from К9а's data: the text with each insert, delete and format marked by its author.
  - `Render(doc, sharedType, manager, Options)` is yjs 14's `getContent(am, opts)`: a shared type's content (text, array, map, XML) as a delta, with yjs's attribution of formats (who set each format and when), `ItemsToRender`, `RetainInserts`, `RetainDeletes` and `Deep`.
  - Managers: `NoAttributions`, `Twoset(inserts, deletes)`, `StaticDiff(prev, next)` (yjs's `DiffAttributionManager`, computed once, deleted content read back from `prev`) and `SnapshotDiff(prev, next)` (yjs's `createAttributionManagerFromSnapshots`).
  - `DiffDocsToDelta(prev, next, manager)` is yjs's `diffDocsToDelta`: what changed between two versions of a document, deep, keyed by root.
  - Package `attribution/delta`: the part of lib0's delta the renderers emit (inserts, retains, deletes, modifies, attribute sets and unsets, lib0's merging and `done()`), whose JSON is lib0's `toJSON`.
  - reearth/ygo does not have it (their README: `diffDocsToDelta` not implemented). The package documentation lists where ygo departs from yjs: where yjs throws or changes the document while rendering, ygo does neither.

### Tests

- 1318 rendering checks from yjs 14.0.0-16 (`testdata/gen/gen-attribution-render.mjs`): 72 editing sessions of two authors (text with formatting by both, an author formatting twice, object-valued formats set back to an equal value, zero and reversed times, a NaN format value in V2 updates, embeds, packed arrays with deletions, nested types, maps overwritten and deleted, undefined map values, subdocuments, XML with non-string attributes, a hook and an element without a name, more than 50 pieces, and 60 random text, array and map sessions), rendered with garbage collection on and off by `Twoset` (plain, retaining inserts or deletes, deep, rendering only the last update or the deletions) and `NoAttributions`, diffed with `diffDocsToDelta` (the next document collected or not) and rendered between snapshots, each from a fresh document; the parsed JSON is yjs's in every one. In 18 more cases yjs throws; ygo's output there is pinned (`testdata/attribution-render-divergent.json`). A document diffed with itself; one manager of each kind rendering from eight goroutines while the document is edited (race-checked); a populated subdocument in a map and a deleted one recovered from the previous document, with yjs's JSON; a render of a parent never holding its lock while it waits for a subdocument (a child transaction writing the parent goes on); 41 nested XML elements rendering in linear time; an XML attribute holding a shared array and a map value held as string content, from yjs's own updates; lib0's builder rules and that a finished delta cannot be changed. 31 mutation controls each fail one. Writing the fixtures found that a yjs snapshot rendering changes the document it renders.

## [1.60.0] - 2026-12-03

### Added

- **Package `attribution` (Experimental): who inserted and deleted what, in yjs 14's format.** It follows yjs 14.0.0-16, the published beta, byte for byte apart from the exceptions its documentation lists (a `__proto__` key in a decoded value stays a key; updates with legacy `ContentJSON` or a V2 string cut inside a surrogate pair are refused; IDs past JavaScript's exact range are refused; a malformed intern reference is an error), and is outside the v1 promise until yjs 14 is final (`doc.go` says so):
  - `IdSet` and `IdMap` with yjs's operations (`MergeIdSets`, `InsertIntoIdSet`, `DiffIdSet`, `IntersectIdSets`, `IdMapFromIdSet`, `MergeIdMaps`, `InsertIntoIdMap`, `DiffIdMap`, `IntersectIdMaps`, `Slice`, `Delete`), each with yjs's quirks: ranges sorted and merged when read, an `Insert` into a new client taking the source's ranges as held, an intersection concatenating both attribute lists, a diff sharing its source's attributes. `FilterIdMap` is not in yjs (reearth/ygo has it).
  - `Attribute`, compared by pointer and registered once per fact by yjs's 128-bit Rabin fingerprint (lib0's, ported). A value is held as JavaScript holds it (an integer within 31 bits as an int64, any other number as a float64), so it reads the same before and after it is encoded; a decoded object keeps its key order.
  - Encodings: `IdSet.EncodeV1` / `EncodeV2`, `EncodeIdMap` (yjs's `encodeIdMap`), with decoders bounded by their input: counts against the bytes left, each name hashed once however many attributes share it, clocks and range ends past 2^53 and clients past 2^53-1 refused, as ygo's update decoder bounds them; `ContentIds` and `ContentMap`, the insert and delete halves as yjs's main branch pairs them (not in a published yjs).
  - `UpdateIdRanges(V2)` (yjs's `readUpdateIdRanges`): what an update inserts and deletes, read without a document; `InsertSet` and `DeleteSet` of a document.
  - `Stamp`: attributes for the IDs an update adds to a record, the rest keeping the stamp they have; with `OnChangeFrom` a server stamps each change (`docs/yserve.md`, "Who wrote what", says when the first stamped change is not the author's).
  - `Attribution`: yjs's JSON form of an attributed range.
  - From the comparison with reearth/ygo, which has the primitives against the same beta. Rendering with attributions (yjs 14's attribution managers and `diffDocsToDelta`) comes next.

### Tests

- 379 attribution fixture scenarios from yjs 14.0.0-16 (`testdata/gen/gen-attribution.mjs`, counted apart from the 926 of yjs 13.6.33): 309 operation scripts yjs and Go both run, 300 of them random, compared at every check by the V1 and V2 IdSet bytes, `encodeIdMap` and the ranges; canonical and hand-written encodings decoded and written back (repeated clients and definitions, a client without ranges, trailing bytes, truncation, an object value's key order, a float32 tag holding an integer); `readUpdateIdRanges` of V1 and V2 updates with GC structs, Item-GC-Item, Skips first, between and last, repeated delete sections (also in a V2 update written directly, the last section empty) and zero-length ranges, and two updates yjs reads and ygo refuses (legacy ContentJSON, a V2 string cut inside a surrogate pair); documents' insert and delete sets; attribute fingerprints of every value class; projections. The other direction: yjs 14 decodes 8 maps, sets and records ygo built and wrote (values of every kind, overlapping ranges, merges, a stamped record; `testdata/go-attribution-fixtures.json`, `validate-go-attribution.mjs`), reads ygo's ranges and values, and writes the same bytes back. Fuzz targets for both decoders and the update reader; a decoding of 4096 attributes sharing a 64 KiB name hashes the name once; `Stamp` on real documents (a reconnect does not take others' items, a replay stamps nothing, a delete is its sender's). The random scripts found one place where ygo wrote other bytes than yjs before release: ranges held unsorted (an insert into a new client takes them as held) give a negative V2 clock difference, which lib0 writes as one byte, `BITS7 & num`.

## [1.59.0] - 2026-12-03

### Added

- **Who sent a change: `Options.OnChangeFrom`.** `OnChange` gets only the document name and the update; `OnChangeFrom` gets a `server.Change` with what is known of the sender, as Hocuspocus's `onChange` gets its `context` and `socketId`:
  - `Source` (a connection, an HTTP sync POST, or a server write), `ConnID` and `SocketID` (on Hocuspocus the key's connection and the socket its keys share), `Request` (the upgrade request, or the HTTP request), `Context`, and `Origin` (`*HTTPOrigin`, `*ServerOrigin`).
  - `Context` is a value the application attaches to a connection: `OnConnectContext(ConnectInfo) (any, error)` is `OnConnect` returning it, and `OnAuthenticateContext(AuthenticateInfo) (AuthResult, error)` checks a Hocuspocus key's token and returns it with the key's permission.
  - With `OnAuthenticateContext`, a token sent again on an admitted key (a provider renewing it) is checked again: accepted, its context and permission replace the key's, under `Options.ReadOnly`; refused, that key gets PermissionDenied and the document's CLOSE (as Hocuspocus closes the connection when `onTokenSync` throws, so the provider drops its synced state, others' awareness and the updates it had batched), the socket's other keys untouched. Frames that reach the server for that key afterwards are dropped, not queued, until the key is admitted again (a token accepted and the connection hooks passed) or the client closes it, so a frame the refused sender had in flight is never applied under the next token. The provider keeps its document: once authenticated again, its sync sends what the document holds, edits made before the refusal included, as any reconnect does. With the older hooks a renewed token is still only acknowledged.
  - It fires where `OnChange` fires, after it, and names the sender of the bytes, not the author of the items in them. An update received from the Backplane fires neither hook, as before. `docs/yserve.md` ("Who sent a change") has an audit-log example.
  - From the comparison with reearth/ygo, whose `OnPeerUpdate` gets an `Identity`.

### Tests

- `TestChangeFrom_*`: two y-websocket clients each attributed to their own connection, context and request; OnConnectContext refusing and panicking; two Hocuspocus keys of one document on one socket, a renewed token, a renewal as a viewer, a refused renewal closing only its key with PermissionDenied and CLOSE, and the refused sender's in-flight write not applying after the same key is authenticated again, nor after a readmission the connection hook refused; keys of 1 MiB revoked one after another under one connection per document; the gate (frames wait for the token, never apply after a refusal); the ReadOnly ceiling over a renewal; HTTP and server writes with their exact origins; OnChangeFrom alone and after OnChange; a read-only update firing neither; WebSocket, HTTP and server writes at once, each with its own sender. In the Hocuspocus provider end-to-end test, providers 3 and 4 renew with a refused token: each is denied, closed, no longer synced and without the other's awareness, while another provider on the document goes on. 14 mutation controls each fail one.

## [1.58.1] - 2026-12-03

### Fixed

- **A panic in a callback of a commit left the document locked for good.** `Commit` released the document's write lock with a plain statement at its end, so a panic from an observer, an after-transaction handler, an `OnUpdate` / `OnUpdateV2` / `OnSubdocs` handler or the work an UndoManager queues left the lock held: every later transaction, read and encode on that document blocked forever. On a server that is the document and every connection to it. The lock is now released on every exit, a panic from ygo itself included, and opening a transaction whose queued work panics releases it too.
- **A panicking observer stopped the rest of the commit.** The first panic skipped the other observers of the type, the other types' observers, deep observers, after-transaction handlers, garbage collection and merges, the update handlers (so the update never reached a Store, a relay or the peers) and the follow-up transactions. Callbacks now run as yjs runs observers with `callAll`: every one is called, the commit and its follow-ups finish, and `Commit` then panics with the callback's value, unwrapped (the last, if several, as in yjs). A text whose own observer panicked does not ask for the format cleanup after a remote update, as in yjs; one whose deep observer or an after-transaction handler panicked still does (checked against yjs 13.6.33 with throwing observers).
  - Deliberately unlike yjs, after-transaction, update and subdocs handlers also all run when one panics: yjs's event emitter stops at the first throwing listener and leaves its document unable to clean up later transactions. Here an UndoManager or a client registered after a failing handler still sees the transaction.
  - An UndoManager whose undo or redo commit panicked no longer keeps routing its next steps as that undo or redo: the flag is reset as yjs resets it, in a `finally`.
  - A callback's `panic(nil)` counts as a panic under `GODEBUG=panicnil=1` too, and `runtime.Goexit` in a callback ends its goroutine as before, the lock released.
  - The server forwards what it applied before the panic goes on: a client's update (y-websocket and Hocuspocus), `Document.Apply`, `Document.ApplyUpdate`, HTTP sync and a relayed update reach the connections, the Store and the backplane even when an observer the application registered on the server's document panics. A panic before the update was taken (while the transaction opens or the update integrates) is not held: nothing is forwarded.
  - Found by comparing with reearth/ygo, which fixed the same in its 1.57.0.

### Tests

- `TestPanic_*` (every callback kind, local and remote; the others still run, with the same update and state as without the panic; the format cleanup as yjs decides it; an UndoManager after a panicking handler; undo then redo; a released pending update; a second `Commit`), `TestWriteTxn_QueuedWorkPanic`, `TestCommit_QueueClosedAfterACallbackPanic`, `TestCommit_InternalPanicReleasesTheLock`, `TestPanic_NilPanic` (in a child process with `GODEBUG=panicnil=1`, where `panic(nil)` recovers as nil), `TestPanic_Goexit`, `TestApplyUpdateHolding_AcquisitionPanicIsNotHeld`, and on the server `TestServer_PanickingObserverStillForwards`, `TestServer_ServerWritesForwardDespiteAPanic` and `TestServer_AcquisitionPanicForwardsNothing` (an update the document could not take is not forwarded). 15 mutation controls each fail one.

## [1.58.0] - 2026-12-02

### Added

- **Package `protocol`: the y-protocols messages, public.** For applications that carry Yjs updates over a transport of their own (a WebRTC data channel, a message bus, a socket), the messages y-websocket and Hocuspocus clients send, as functions of bytes:
  - sync messages alone (`EncodeSyncStep1`, `EncodeSyncStep2`, `EncodeUpdate`, `ReadSync`) and on a document: `StartSync` (the step 1 a peer opens with) and `HandleSync`, which answers a step 1 with a step 2 carrying the pending updates as `Y.encodeStateAsUpdate` does, and applies a step 2 or an update with the caller's origin, as y-protocols' `readSyncMessage`. A step 1 without a state vector is refused (`ErrMalformed`; y-protocols throws on it), an update that does not apply comes back as `ErrApply` wrapping the cause, for the caller to log and go on as y-protocols does;
  - the y-websocket envelope (`EncodeSyncMessage`, `EncodeAwareness`, `EncodeQueryAwareness`, `Read`): tags compared as whole varuints, a type the package does not know returned with the rest of the message as its payload, payloads copied;
  - both auth dialects, which share message type 2 and not their numbering: y-protocols' permission denied (`EncodePermissionDenied`, `ReadPermissionDenied`) and Hocuspocus' token, token request, permission denied and authenticated (`ReadHocuspocusAuth`);
  - Hocuspocus routing keys (`WithRoutingKey`, `ReadRoutingKey`, `DocumentName`), CLOSE from a provider and from a server, SyncStatus as the per-update acknowledgement it is, Ping and Pong;
  - `WriteRecord` / `ReadRecord`: a length before each message, for byte streams, with a size limit checked before the record is read.

  Checked against y-protocols 1.0.7: 36 fixture scenarios (the bytes it writes, routing keys as lib0 writes them, and what `readSyncMessage` replies, throws, hands its error handler and leaves in the document, including a responder holding pending updates, a V2 update, two updates in one message and sync type 256), the Hocuspocus messages against what the server and client packages write (run against Hocuspocus providers and servers in CI), and a y-protocols peer in Node over stdin and stdout synced both ways with live edits each way (CI requires it in the fixtures job).

### Fixed

- **On 32-bit targets a length past 2^32 was read modulo 2^32.** lib0's readers of length-prefixed byte arrays and strings converted the declared length to `int` before checking it against the bytes left, so on 386 and 32-bit arm (gomobile's Android AAR carries both) a length of 2^32+1 followed by one byte read as that byte, and 2^32 as nothing. Any decoder built on them took such input: an update's strings and buffers, a sync message's payload (a step 1 declared 2^32+1 bytes long was answered with the whole document), awareness, routing keys. The length is now compared before the conversion; JavaScript and 64-bit builds refused the input already. CI runs the core's tests on 386 from now on. Found by the code review of package `protocol`.

### Changed

- **examples/peer-sync sends y-protocols messages** (package `protocol`) instead of bare state vectors and updates; its transcript shows the message sizes (6 and 31 bytes where it showed 3 and 28). Each message in a peer's inbox carries its sender, and a step 1 is answered to that sender through the receiver's own sender goroutine, so the handshake runs through the peers' receive loops (it used to reach into the other document).

### Tests

- 20 mutation controls each fail a test: 19 on package `protocol` and the example, one bringing back the 32-bit length conversion, run in a linux/386 container.
- The core's tests pass on linux/386 (run under emulation before this release; in CI from now on).
- `TestLog_FlushOnUnload` failed now and then under load: the flush of a document parked when its last client left runs after the connection count drops, so the test could make that flush fail instead of the unload's, and the log limiter's one line a second then hid the unload's failure. It now waits for the park's flush to return. Making that flush late reproduces the failure every time without the wait.

## [1.57.1] - 2026-12-02

### Fixed

- **A message tag past 255 was read as its low byte.** The outer message type, the sync sub-type and the Hocuspocus auth sub-type are varuints, and y-protocols, y-websocket and Hocuspocus compare the whole number; ygo narrowed each to a byte first. So a frame of type 256 carrying a SyncStep1 was taken as Sync and answered with a SyncStep2, type 258 as QueryAwareness, a sync sub-type of 256 as step 1 and an auth sub-type of 256 as a token, by the server and by the Go client. Such tags are now unknown: the outer type is ignored as other unknown types are, a sync sub-type is refused (`ErrUnknownSyncSubType`), and an auth sub-type matches none of the three. Found by the plan review of the public y-protocols package.

### Tests

- `TestServer_PingDuringLongWrite` and `TestServer_SlowClientGetsLargeDocument` failed now and then on a busy Linux machine (3 failures in a batch of 20 race runs): their slow client sat behind a loopback TCP proxy, and the kernel held megabytes between the server and the proxy, so the next write, and a pong, waited for that backlog however the server paced its frames. They now run over net.Pipe with a client end that reads at 1 MiB/s, where the server's progress is the client's. Three controls bring back the behaviours the tests were written against (a large message in one frame, WriteTimeout bounding the whole message, a broadcast's wait counted from when it was queued only); each fails them.

## [1.57.0] - 2026-12-02

### Added

- **Five runnable examples**, each with a README and a test that runs it, all on the public API of the core module:
  - [collab-editor](examples/collab-editor): a collaborative text editor in the browser (yjs, y-websocket and the official y-codemirror.next binding from esm.sh, pinned to one yjs, no build step) served by a ygo server.
  - [http-sync](examples/http-sync): two Go peers syncing over plain HTTP (`client.HTTPSync`) behind a bearer token, the three syncs two offline peers need, refused requests that change nothing, and curl.
  - [peer-sync](examples/peer-sync): documents converging with no server: state vectors and updates over Go channels, live forwarding with `OnUpdate` (queued, never applied inside the callback), a late peer synced with every peer it links to, a peer cut off, and shutdown in an order that never sends on a closed channel.
  - [snapshot-history](examples/snapshot-history): snapshots per version, stored as bytes and read back with `RestoreSnapshot`, deleted text included, on a replica too.
  - [cluster](examples/cluster): two servers sharing documents and presence through a backplane, with the Redis and NATS adapters as recipes.
- `tools/check-modules.sh` fails when an example in the core module imports an internal package.

### Tests

- `TestLog_RefusedAtLimits` and `TestLog_RefusalCausesLimitedApart` raced the server: a WebSocket dial returns after the handshake, and the document is admitted after it, so the next dial could take the only document or connection slot first (seen on the 1.57.0 main CI run, where the refusal went to the first document). Both now wait until the first connection holds its document. Holding the first connection right after its handshake reproduces each failure without the wait; with it they pass.
- `TestStateVectorAndMeta_KeepNoKeyOrders` failed now and then (16 to 21 MB against a 16 MB bound, seen on Go 1.23 under load): a metadata scan of its 3.6 MB update allocates 160 MB of short-lived garbage, so at the default GC setting the sampled peak followed how far the collector lagged. The heap is now sampled with the collector at 10%, where the scan peaks at 1 to 5 MB and the mutation that keeps the key orders at 40 to 45 MB, on Go 1.23 and 1.27.

## [1.56.1] - 2026-12-01

Commands only (`cmd/yserve/v1.56.1`); the core library is unchanged since 1.55.0.

**Upgrade impact** (`yserve -http-sync`): writable HTTP sync without a token now serves only on a loopback address, judged by the address the listener bound. On any other address (`-addr :8080`, the default, included) yserve refuses to start unless it has a token (`-http-sync-token` or `YSERVE_HTTP_SYNC_TOKEN`), `-http-sync-read-only`, or the new `-http-sync-open`. 1.56.0 started open with a warning. This covers HTTP sync only: the WebSocket endpoint on the same URLs still takes anonymous writes, as before.

### Added

- `yserve -http-sync-open`: writes over HTTP without a token on a non-loopback address, for when authentication happens in front of yserve. It conflicts with a token (flag or environment) and with `-http-sync-read-only`.

### Changed

- yserve's start-up warnings say what is open: writes on a loopback address, writes under `-http-sync-open`, or reads only; refusals no longer print the `-addr` value.

## [1.56.0] - 2026-12-01

Commands only (`cmd/yserve/v1.56.0`, `cmd/ygo-server/v1.56.0`); the core library is unchanged since 1.55.0.


**Upgrade impact** (`yserve`, `ygo-server`):
- Their log lines go through `log/slog` on stderr, text by default (`time=... level=INFO msg="listening on" addr=[::]:8080` instead of `yserve: listening on :8080`); scripts that read them need updating. What still goes through the standard `log` package is logged at Warn.
- Exit codes: arguments left after the flags (`-flag false` for a boolean, say) are a usage error, exit 2 (they were ignored); so are `-version-interval` without `-store` and a bad `-path-prefix` (they exited 1). A stop whose final flush fails exits 1 (it exited 0).
- Both commands wait at most 10 seconds for a request's headers.

### Added

- **`yserve -http-sync`**: the document URLs also serve sync over HTTP (`HTTPSyncHandler`). A WebSocket request (one with `Sec-WebSocket-Key` or `-Version`, or `Connection: upgrade` with `Upgrade: websocket`) goes to the WebSocket handler, any other request to HTTP sync, so `ws://host/team/doc` and `http://host/team/doc` are one document, under `-path-prefix` too.
  - `-http-sync-token` (or `YSERVE_HTTP_SYNC_TOKEN`, read only with `-http-sync`) requires `Authorization: Bearer <token>` (compared as SHA-256 digests in constant time; 401 with `WWW-Authenticate`, closing the connection). The WebSocket endpoint takes no token; yserve warns at start that the token guards HTTP only, and that HTTP sync is open without one. A token that is empty, begins with `-` or holds anything but visible ASCII refuses to start, and a usage error never prints the arguments after the flags.
  - `-http-sync-read-only` refuses HTTP writes; WebSocket writes are unaffected.
  - Without `-store`, writable HTTP sync needs a token: a document written over HTTP stays in memory, holding a `-max-docs` slot, until the server stops, so anonymous writers could fill it.
  - A request body that sends nothing for 30 seconds is refused with 408 (a slow but steady upload goes through, and the response is not timed); a refused request closes its connection without waiting for its body; a stop gives open requests 5 seconds before cutting them, so the final flush keeps its own 10.
- **`yserve -origins`**: the browser origins allowed for WebSocket and HTTP (default: any, as before; given but naming none refuses to start); HTTP sync then answers CORS for them, exposing `ETag` and `Ygo-State-Vector`.
- **`yserve -doc-idle-timeout` and `-max-idle-docs`** (`DocIdleTimeout`, `MaxIdleDocs`); with `-http-sync` the idle timeout defaults to one minute. The window runs from the document's last connection, write or load, not from reads: a document polled but not edited is reloaded (a new `ETag`) once it passes.
- **`-log-format text|json` and `-log-level`** on `yserve` and `ygo-server`; the server's lines ([docs/logging.md](docs/logging.md)) and a recovered handler panic (through `http.Server.ErrorLog`) go through them.

### Changed

- `yserve` and `ygo-server` require the core at 1.55.0, and bind their listener before they log `listening on`.
- `yserve`'s package doc lists every flag and no longer says Hocuspocus providers cannot connect (they can since 1.37.0).

## [1.55.0] - 2026-12-01

**Upgrade impact**: the server's log lines go through `log/slog`. With no `Options.Logger` and an untouched `slog.Default()` they still reach the standard `log` output, in a new form (`WARN backplane publish failed doc=notes kind=0 err=...` instead of `server: backplane publish for "notes": ...`). New lines at Warn and Error appear by default: documents that fail to load, flushes that fail on idle, unload and close, clients closed for being too slow, refusals at `MaxConns`, `MaxDocs` and `MaxConnsPerDoc`, and on the client without `OnError`, refused updates, failed token refreshes and a local store that fails to load (silent until now). The client's persistence line `client: local persistence: <err>` is now `client error` with `doc` and `err`. A malformed `OriginPatterns` entry gets a Warn at `New`.

### Added

- **`server.Options.Logger *slog.Logger`.** Every server line goes to it (nil: `slog.Default()`, read at each line). Lines a client can cause repeatedly are Debug, or written at most once a second per event with the count of those skipped. Tokens, headers, query strings, Origin values, update bytes and the text of authentication refusals are never logged; document names are cut at 256 bytes, in error text too, and error text at 1,024. No line is written while the server holds its document registry, so a Handler may call back into the server. [docs/logging.md](docs/logging.md) lists every line.
  - Errors: a document that fails to load (Backplane subscription, Store or `OnLoadDocument`, a timeout inside them included, every transport), an update not stored, a failed automatic flush, versions that fail to save (one line per sweep).
  - Warnings: a flush that fails when a document goes idle, is unloaded or the server closes (`Close` used to report only the first), backplane publishes and foreign updates that fail, clients closed for being too slow, refusals at a limit (until now only `Stats().SlowClientsClosed` showed any of these).
  - Debug: connections opened and closed (with how and how long), frames that end a connection, Hocuspocus documents reset and updates acknowledged without being applied, authentication and handshake refusals (Origin, not a WebSocket request, a request body).
- **`client.Options.Logger`** gets what `OnError` would when it is nil: persistence errors, refused updates and failed token refreshes at Warn, dial and connection errors at Debug, the client's URLs without credentials or query. Until now only persistence errors were logged.

### Fixed

- `HTTPSyncHandler` answered 503 "request ended" when the Store or a hook timed out while the request was still live; it answers 503 "the document load timed out" and logs it.

### Changed

- The `server/backplane` contract names the payload framing the server uses (one kind byte, 0 a document update and 1 presence, then the bytes) and promises publish order per kind, which is what the server relies on: an adapter may keep the two kinds apart, as the Redis Streams adapter does.

## [1.54.0] - 2026-11-24

**Upgrade impact**: on a server without a Store, a server write (`Apply`, `ApplyUpdate`) that adds nothing to the document no longer keeps it resident; one that adds something still does.

### Added

- **Sync over HTTP: `Server.HTTPSyncHandler`**, serving the server's own documents, the ones its WebSocket clients edit.
  - `GET <doc>?sv=<base64>` returns the document's update for a client at that state vector, pending updates included, the bytes a sync step 2 carries; `v=2` returns V2.
  - `POST <doc>` applies one V1 update as a client's update is applied: queued to every connection, stored, published, reported to `OnChange`, in a transaction whose origin is a `*HTTPOrigin`. With `sv`, the response is the document's update for that state vector after the write.
  - Responses carry the server's state vector (`Ygo-State-Vector`) and an `ETag` naming the document's revision; `If-None-Match` with the current one is 304.
  - `Options.OnHTTPRequest` decides who may read and write (required; an `*HTTPError` chooses the status), `ReadOnly` refuses writes, a browser `Origin` must be the host or match `OriginPatterns` (as for WebSocket upgrades, a pattern with `://` against scheme and host), POST needs `application/octet-stream`, bodies are limited by `ReadLimit`, each request holds one of `MaxConns` from before its body is read (a POST refused before then closes the connection), and reads of made-up names do not keep documents resident.
- **`client.HTTPSync`**: a Go client for it. `Sync` pulls, then pushes only when the document changed locally since the last push, holds a pending buffer other than the one last pushed, or holds structs the server lacks; it polls with the last `ETag`, and starts afresh for another document or URL.

### Fixed

- `CloseDocument`'s doc comment said a Hocuspocus document gets the protocol's CLOSE and its socket stays; the socket is closed, as `docs/yserve.md` says.

### Tests

- GET against what a y-websocket client's sync step 2 carries at the same state vector, for every form of `sv`; V2; refused parameters.
- POST reaching y-websocket and Hocuspocus clients and another instance's client, stored once, `OnChange` once; push and pull in one request.
- ETags across an insert, a delete-only change, an update that only waits, a reload, and a parked document polled with 304.
- Refusals before any load (no hook, `OnHTTPRequest`, `HTTPError` status, `ReadOnly`, `Origin` with and without a scheme), media type, body size, trailing bytes, names, `MaxDocs` and `MaxConns`, a POST past `MaxConns` answered before its body arrives; made-up names not kept resident, also when two reads overlap; a parked document left parked without a flush, and `MaxIdleDocs` applied when a read of one ends; a Store error; a panicking `OnChange` letting the document go; concurrent HTTP and WebSocket writers.
- `client.HTTPSync`: two documents converge, an idle sync is one 304 and no POST, an empty document's first sync is one GET, a delete is pushed, a deletion waiting for an unseen item is pushed (also when the pull is a 304, and when it arrives while a pull is in flight and the pull integrates it) and holds once the item arrives, what was pulled is not pushed back, a new document or URL starts afresh, a refused push (a delete) is retried.
- CI: yjs documents synced over HTTP with `fetch` (`testdata/e2e/http-sync.mjs`) next to a y-websocket client: pulls equal yjs's `encodeStateAsUpdate(V2)` byte for byte, live delivery both ways, 304 polling, a delete-only push.
- 30 mutation controls each fail a test.

## [1.53.0] - 2026-11-24

**Upgrade impact**: `EncodeStateVectorFromUpdate` now gives yjs's bytes for every update. For updates yjs's encoder writes the result is unchanged. It differs where the old version merged, sorted or stopped where yjs does not:
- a client whose structs come in two runs, as a merged update can hold them, is now written once per run that counts from 0;
- clients are written in the order the update holds them;
- a gap between two sections of one client no longer stops the count;
- a Skip as the very first struct counts its length, as in yjs;
- the update's delete set is no longer read, so an update without one, or with a damaged one, still gives its state vector;
- its doc comment no longer calls the result a safe state vector for `DiffUpdate`: a leading Skip counts, as in yjs, though applying the update gives a document nothing for it.

Decoding an update from outside (`ApplyUpdate`, `ApplyUpdateV2` and every update utility) now refuses a shared type ref past 6, as yjs does; bytes ygo itself stored read as before. The V2 feature flag and an empty struct at clock 2^53 are read as yjs reads them (Fixed, below).

### Added

- **V1 <-> V2 conversion**: `ConvertUpdateFormatV1ToV2` and `ConvertUpdateFormatV2ToV1`, yjs's `convertUpdateFormatV1ToV2` / `V2ToV1`. The update is read struct for struct, without building a document, and written in the other format: each client's sections as they come, Skips and empty structs kept, the delete set as read. Store updates as V2 (much smaller for deleted content) and serve V1 to y-websocket and Hocuspocus clients, or the other way round.
- **`EncodeStateVectorFromUpdateV2`**, yjs's `encodeStateVectorFromUpdateV2`.
- **`ParseUpdateMeta` / `ParseUpdateMetaV2`**, yjs's `parseUpdateMeta(V2)`: where each client's structs in an update start (`From`) and end (`To`).
- The differences that come from ygo's content codecs apply to the conversions as to the merges (docs/tech-debt.md): a whole-number float stays a float (yjs writes an integer), an embed or format value that is undefined or a BigInt converts from V2 to V1 as null or a number (yjs throws), legacy `ContentJSON` and a V2 string column split inside a surrogate pair are refused, by the state vector and meta too (yjs reads them). Clients and clocks above 2^53 are kept exact, where yjs rounds them. A V2 update converts to a V1 update of a few bytes per struct (42 bytes of deleted characters become about 6 MB); a V1 update whose V2 form holds more structs than `V2StructFloor` allows for its length is refused, as `ApplyUpdateV2` would refuse it.

### Fixed

- **A shared type ref past 6 is refused** on the wire, as yjs refuses it (its `readContentType` throws). ygo read the refs 7 to 255 as a shared type of no kind yjs knows, and a ref past 255 as its low byte: 256 became an array. Bytes ygo itself stored (`DecodeStoredUpdate`, which stores, compaction and versions use) or encoded from a document (snapshots) read every ref as before, since a store may hold an update as a client sent it, so a document that holds one still loads, compacts and restores.
- **The V2 feature flag is read as yjs reads it**: a varuint, ignored. ygo refused anything but a single 0 byte.
- **An empty struct or client section may start at clock 2^53**, where a run may already end, as yjs reads it. ygo refused it.

### Tests

- 49 updates written by hand in V1 and V2 (V2 through yjs's encoder, not a conversion): clients ascending, a client in two sections and in two runs from 0, sections with a gap and going backwards, a run not starting at 0, Skips first, later and opening a later client's run, zero-length structs, delete-only, no delete set, a single 0 byte, trailing bytes, repeated, overlapping and zero-length delete ranges, items with and without origins, shared type refs 0, 6, 7 and 256, a V2 feature flag of 1 and an overlong one, negative V2 origin clocks, empty structs at clock 2^53 (also applied, the document's state vector against yjs's); yjs's conversion both ways (or its error), state vector and meta (or their errors) of each, byte for byte. The same three for the first 16 inputs and the merge of every merge fixture scenario (2,232 more cases).
- The state vector and meta of 36 bytes of V2 holding a million empty arrays hold under 100 MB while they read it (keeping the structs held about 500 MB), and of 200,000 objects of distinct key orders under 16 MB (their orders are not kept either). Stored bytes with type refs 7, 255 and 256 decode as before, and a stored document holding one and a string with invalid UTF-8 restores from a snapshot.
- The differential fuzzer delivers a quarter of its events converted from the other format and compares each conversion's bytes, state vector and meta with yjs's before it is applied, and the state vector and meta of every update a sync, merge or diff sends. 2,000 seeds pass.
- 22 mutation controls each fail a test.

## [1.52.0] - 2026-11-23

**Upgrade impact**: on the client path a stored update is now published on the `Backplane` before `OnChange` is called (it was after), so an `OnChange` that panics no longer keeps the update from other instances. `Server.Close` now waits, within its context, for open `Document`s and server writes in progress. `cmd/yserve` and `cmd/ygo-server` are unchanged.

### Added

- **Changing documents from the server** (`server`). A server write goes the way a client's update goes: it is applied to the server's copy, queued to every connection of the document (y-websocket and Hocuspocus, read-only viewers included), stored in the `Store` (with `FlushEvery` and auto-versioning counting it), published on the `Backplane` and reported to `OnChange`.
  - `Server.Apply(ctx, docName, fn)` runs `fn` in one write transaction (roots through `ygo.MapIn` and the other `*In` accessors) and returns the update it made, nil when nothing changed. Edits made before `fn` returns an error or panics are committed and sent, then the error is returned or the panic goes on.
  - `Server.ApplyUpdate(ctx, docName, update)` checks a V1 update (it must decode, with nothing after it: `ErrInvalidUpdate`), applies it to the server's copy and sends it as given. A fan-out that does not apply leaves clients that connect later with the old state; this one does not.
  - `Server.OpenDocument(ctx, docName)` returns a `Document` that holds the document resident until its `Close`, across its clients' disconnects, with `Apply`, `ApplyUpdate` and `State` (the server's copy as one V1 update).
  - `Server.CloseDocument(ctx, docName, force)` takes a document out of the server: refused while clients are connected (`ErrDocumentHasConnections`) unless forced, which closes with 1001 its y-websocket connections and the Hocuspocus sockets holding it (their other documents reconnect, as providers do after any drop). It waits for those connections to go, each on its own goroutine after the frame it is handling, and for every open `Document` on the document, then evicts it with a final flush. Connections and opens for the name wait for the close and then load it afresh from the Store.
  - `Options.OnServerWrite` sees each write before it happens and can refuse it (`ErrWriteRefused`).
  - Each write's transaction has a new `*server.ServerOrigin` as its origin, so observers and update handlers on the server's documents can tell server writes apart.
  - A document no client holds is loaded for the write as a connection would load it (Store, then `OnLoadDocument`, counted against `MaxDocs`: `ErrTooManyDocuments`), then evicted or parked as after a last disconnect. On a server without a `Store`, a document a server write changed stays resident until `CloseDocument` or `Close`, so the write is not lost.
  - A `Store` error after the write was applied and sent is returned wrapped in `ErrNotStored`. After `Close`, the document API returns `ErrServerClosed`, for Documents opened before it too, and an open waiting for a closing document is woken with it; `Close` also drops documents retained without a Store. A `Document`'s `Close` waits for its calls in progress.

### Tests

- A server write reaches a y-websocket client, a Hocuspocus document and a client of a second instance on the same Backplane, is stored and reported once, all with the update `Apply` returns; it reaches a read-only viewer and a client that has not finished its sync yet.
- A document not resident is loaded, written, stored and evicted (or parked); without a Store it is kept, and a document only read is not.
- Edits before an error or a panic are sent; a write that changes nothing sends nothing; an update waiting for a dependency is held, stored and integrates when the dependency comes; undecodable and trailing bytes are refused with nothing applied; `OnServerWrite` sees and refuses writes.
- `CloseDocument` refusals, and a forced close of a y-websocket connection (1001) and of one Hocuspocus document of a socket whose other document keeps working, then a fresh load; an open `Document` holds its document across a disconnect; `Close` waits for an open `Document` (up to its context) and for a write in progress, and refuses the API after it; a panicking `OnChange` still lets the write reach another instance.
- 80 server writes from four goroutines race 15 clients connecting, editing and leaving (under the race detector, 10 runs): each `Apply` returns only its own update, and the server and the Store end with every item. Forced closes race clients connecting and leaving without a hang.
- A Hocuspocus session attaching a second key to a document while `CloseDocument` waits for an open `Document` does not deadlock the close (its wait ends when the close shuts its socket); a provider reconnecting after a close gets a fresh admission on the reloaded document; a panicking `OnDisconnect` during a forced close does not stop the server; a panicking `OnLoadDocument` in `OpenDocument` leaves the server usable; a `Document`'s `Close` waits for a call in progress; `Close` wakes an open waiting for a closing document with `ErrServerClosed`, refuses calls on Documents opened before it and drops retained documents.
- 20 mutation controls each fail a test.

## [1.51.0] - 2026-11-23

**Upgrade impact**: `Text.Format` with no attributes now splits the text at the range's ends, as yjs does: a surrogate pair cut there becomes U+FFFD on that peer, as in yjs, where ygo kept the character and its state bytes differed from yjs's. An undo that brings back a map key or an XML attribute whose deleted values had merged brings back the merged item whole: the key reads its last value, and the client's clock moves on by the item's length, as in yjs.

### Fixed

Both found by the differential fuzzer below.

- **`Text.Format` with empty attributes skipped yjs's splits.** yjs walks the range for empty attributes too and splits the items at both ends; a split inside a surrogate pair replaces both halves with U+FFFD, and the halves merge back at commit with that content, without an update event. ygo returned at once, so after `format(3, 2, {})` over four astral characters it kept them, and its state, and every later update and diff from that peer, differed from yjs's. ygo returned early only outside a root first read as text after formatted text arrived, which already walked.
- **A map key whose deleted values had merged read, and was restored with, the first value.** Without garbage collection (or while an UndoManager keeps them), deleted writes of one key merge at commit into one item holding every value. An undo that brings that item back restores it whole, and yjs reads a key as the last value of its item (`getContent()[length - 1]`). ygo read the first and restored the item with length 1, so after deleting a key, receiving another peer's newer write of it, deleting that too and undoing, the key held the old value and the next local clock was one behind yjs's.
  - `Map.Get`, `Map.Range` and the old values of `MapEvent`, and `XmlElement.GetAttribute` and `Attributes`, read the last value of a key's item.
  - `UndoManager` restores a key's item with its own length.

### Added

- **A differential fuzzer against yjs** (`internal/difffuzz`). A seed gives a scenario of two to five peers with different client IDs (up to 2^53-1), garbage collection on or off, and UndoManagers with explicit capture boundaries. The peers edit text (inserts with and without attributes, formats, embeds, deltas, cuts inside surrogate pairs), arrays, maps, nested types and XML, undo and redo, and exchange updates in V1 and V2: in order, reversed, shuffled, twice, in part or without the earliest (so updates wait in the pending queue), as state diffs, merged and diffed. ygo replays the scenario through its public API and yjs through a Node worker (`testdata/gen/difffuzz-oracle.mjs`), and the runs are compared at every step:
  - each update event, V1 and V2, byte for byte;
  - the bytes a sync, merge or diff sends;
  - in a share of scenarios, the observer events of the array and map (deep) and the text, in the order the callbacks ran and grouped by callback, with their paths, changes and the identity of any shared type in them;
  - the result of each undo and redo, and at the end the number of undos and then redos each UndoManager makes until nothing changes;
  - each touched peer's V1 and V2 state, state vector, pending queue, content and whether it can undo and redo;
  - at the end, that the peers converged wherever yjs's did (yjs's peers can end apart where two of them cut one surrogate pair differently, and ygo's then end apart the same way).
  - A divergence is shrunk with yjs in the loop and kept in `testdata/difffuzz/`, whose scenarios replay without Node to yjs's traces (`testdata/difffuzz-fixtures.json`, `TestDifferential_Corpus`). CI runs 300 seeds on every push (fixtures job) and 30,000 new seeds every night (`fuzz` workflow, `differential vs yjs`). With the two fixes above, seeds 1 to 30,000 run the same in both.

### Tests

- 4 corpus scenarios: format with empty attributes over a surrogate pair (two shapes), and an undo of merged deleted values of a map key and of an XML attribute.
- The harness's own tests: a seed gives one scenario and survives JSON; generated steps never fail in ygo; a flipped event byte, a missing and an extra event, changed sent bytes, a changed view, state or pending flag, and a changed, missing or extra observer event are each found at the step they were planted in; a planted divergence shrinks to the one transaction that made it; the worker client refuses a reply for another id, of another schema or without a trace, one that does not come in time, a worker that stops reading its requests, a worker writing to stderr and one exiting with a status.
- 17 mutation controls each fail a test.

## [1.50.0] - 2026-11-23

**Upgrade impact**: `MergeUpdates` and `MergeUpdatesV2` return yjs's bytes, content written with ygo's encoders (docs/tech-debt.md lists where those differ). A merge of updates written one edit at a time keeps each edit as its own struct, as yjs's merge does, where the old merge squashed them through a document: for the first 20,000 B4 edits the V1 merge is 154,538 bytes (26,339 before), the V2 merge 20,745 (21,265 before). Applying it gives the same document. `DiffUpdate` copies the update's structs and its whole delete set, so deleted content the update carries stays in the diff, where it was collected before. `MergeUpdatesV2` counts a struct that two inputs repeat twice against its budget, so two identical inputs dense enough to pass max(their bytes, 1,048,576) structs together are refused with `ErrUpdateTooDense`, and both merges return it for inputs that keep a GC and an item tied at one clock for more sorting than 16 comparisons a byte (see Fixed). A subdocument reference whose options are not as yjs writes them is read as yjs reads it, by `ApplyUpdate` too: only `gc: false`, `autoLoad: true` and `meta` are kept, and a string `opts.guid` replaces the GUID.

### Fixed

- **`MergeUpdates` and `DiffUpdate` integrated the updates where yjs merges their bytes.** yjs's `mergeUpdates` reads every input's structs without integrating them, all inputs at once, and writes them as they were written, cutting only what overlaps; its `diffUpdate` copies an update's structs from a state vector on. ygo applied the updates to a scratch document and wrote its state, so consecutive runs came out squashed, GC runs merged, and where three or more updates met at one clock the result was the merge of two at a time.
  - The merge now runs yjs's loop over any number of inputs (`mergeStreams`). The inputs' structs are read in wire order, with a client's second section, Skips dropped and empty structs kept. Their delete sets are read as written, then merged as `mergeDeleteSets` merges them, in one pass over the sets.
  - At one clock yjs orders a GC before an item or the other way round depending on which its sort compares first, so which of the two survives depends on V8's `Array.prototype.sort`. ygo ports that sort from V8 14.6 (Node 26, current Chrome), binary insertion below 8 elements and TimSort above, and uses it while such a tie exists and for log n sorts after; otherwise the inputs are kept in a heap, so a merge of n inputs costs O(log n) a struct, not yjs's sort of every input at every step. Merging the first 20,000 B4 edits, update by update, takes 24-50 ms where yjs takes 3.5-4.2 s; v1.49.0 took 38 ms.
  - Where a tie is held while many other inputs merge (a GC and an item at the lowest client, say), every step sorts every input, as in yjs. That sorting is bounded at 16 comparisons a byte of the inputs, at least 16,777,216; past it the merge returns `ErrUpdateTooDense`.
  - `DiffUpdate` is yjs's `diffUpdate`: a client's first struct past the state vector is cut there (an item cut there keeps its key, as yjs writes it), the rest of that client is copied, Skips included, across adjacent sections, and the delete set is written as read, zero-length ranges and repeated clients included. A nil state vector is still the empty one.
- **A GC with item bits set, and a V1 parent info written as an overlong varuint, were refused.** yjs reads a GC wherever the info byte's content bits are 0 and a V1 parent info as a varuint; ygo took only info 0 as a GC and read the parent info as one byte, so `81 00` (1) misread the rest of the struct. Every decoder reads them as yjs does now, the GC in V2 too.
- **A varuint past 64 bits wrapped.** The varuint reader checked an eleventh byte where the tenth holds bit 63 alone, so 2^64+1 read as 1: a V1 parent info of that value named a root where yjs reads a parent ID. A varint's magnitude could pass 64 bits, or an int64, the same way. Both are an overflow error now, in every decoder; lib0 reads such numbers as floats, which no yjs writer writes.
- **Subdocument options were kept as written.** yjs builds a `Doc` from a reference's options and writes them back from it: `gc` only when it reads as false, `autoLoad` only when it reads as true, `meta` unless null or undefined, other keys dropped, and a string `opts.guid` for the GUID. ygo kept every key, so a reference written by another writer with `gc: true` or an extra key came out of ygo's state, merge and diff as written. yjs's writers never write such options, nor do ygo's.

### Added

- **`DiffUpdateV2`**, yjs's `diffUpdateV2`. The update is decoded within its budget, as `DecodeUpdateV2` decodes it, and an output holding more structs than its length pays for is checked to decode.

### Tests

- 134 `merge-update-fixtures.json` scenarios from yjs, each input merged and diffed as V1 and V2 and compared byte for byte with `mergeUpdates`, `mergeUpdatesV2`, `diffUpdate` and `diffUpdateV2`: per-edit updates, two clients interleaved, updates that cover the same clocks in every order, a GC and an item at one clock met by 2 to 100 updates (the sizes around V8's 8-element and 64-element thresholds included), from the first sort and later, a tie held at the lowest client while 300 others merge, 50 ties that come and go, raw GC runs, a client in two sections, holes and Skips, rich text, Any values, 70 updates at once, diffs inside a struct, inside a surrogate pair and at a section boundary, a V2 undefined format value, delete sets with zero-length ranges, clients out of order and a client repeated, and V1 and V2 written by hand with subdocument options, GCs with item bits and overlong parent infos, also applied and compared with yjs's state.
- `TestReadVarUint_Overflow` / `TestReadVarInt_Overflow`: 2^64+1 and a varint past an int64 are overflow errors. `TestV8Sort_Fixtures`: the V8 port against Node 26 on 336 arrays of 1 to 300 elements with yjs's inconsistent comparator. `TestMergeStreams_SameAsSortingEveryStep`: on 4,000 seeded inputs of up to 40 readers the heap and the array give the same output as sorting every input at every step, as yjs does. `TestMergeStreams_HeldTieSortingIsBounded` and `TestMergeStreams_TiesThatComeAndGoCostWhatYjsSorts`: a held tie stops at the budget, and ties that come and go sort within twice what yjs's sorting compares; `TestMergeStreams_BudgetCoversLeavingTheArray`: the work of leaving the array counts too; `TestMergeUpdates_HeldTieSortingIsBounded`: 6,500 updates holding such a tie stop with `ErrUpdateTooDense`. The fixtures job runs on Node 26, whose V8 the port follows: Node 22's V8 12 sorts three to seven elements differently.
- 34 mutation controls each fail a test.

## [1.49.0] - 2026-11-22

**Upgrade impact**: a commit now merges deleted and collected runs only where yjs merges them, so a document whose history collected a type after an UndoManager kept and released its subtree can encode a few more GC structs than before, as yjs encodes it. Content is unchanged. A transaction per edit is about three times faster.

### Fixed

- **GC runs merged where yjs leaves them apart.** After a nested array is deleted under an UndoManager, the manager cleared, and the array's parent deleted (by a peer or locally), its subtree becomes GC structs. yjs merges structs only around the transaction's delete set, its new structs and its `_mergeStructs` (split halves, and the already-deleted children a type's deletion meets), so some of those runs stay apart. ygo merged every adjacent run from the deletion to the end of the client's list, so its state wrote one GC struct of length 5 where yjs writes 2, 1, 1, 1. Peers converged on the same content, but the V1 and V2 state bytes differed from yjs's.
  - A commit now merges as yjs does: the transaction's delete ranges, sorted and merged, from the last to the first (`tryMergeDeleteSet`); the new structs, right to left, each merging as far left as it can (which lets a GC run that arrives next to a collected subtree join it); then the merge candidates, which are the transaction's own (the halves of the splits made through it, and the already-deleted children its type deletions met), so a follow-up transaction's candidates wait for its own commit.
  - `MergeUpdates` still writes the scratch document's merged runs where yjs's merge copies the updates' structs as they are (entry "MergeUpdates integrates instead of merging bytes").
  - `gomobile`, `cmd/yserve` and `cmd/ygo-server` v1.49.0 carry the fix and the speed-up below.

### Changed

- **A transaction per edit is about three times faster.** The old merge walked to the end of the client's list on every commit that deleted something. On B4 with a random client ID, a transaction per edit and an update handler, ygo takes 0.70-0.73 s against 2.1 s before and 1.02-1.09 s for yjs on the same machine; all edits in one transaction are unchanged. The merges leave the absorbed cells in place until the pass ends and then move the list once, so a long transaction does not copy the list for every merge either.

### Tests

- 12 `gc-runs-*` update-event scenarios from yjs: the subtree typed at once and op by op, a map key's deleted value, two levels down, garbage collection off, the parent deleted locally, still kept, several deleted children, children created in the deleting transaction, the delete delivered twice, and a third peer's late append into the collected subtree with and without a delete; every update event, state and diff byte for byte, as V1, V2 and both by turns.
- `TestGCMerge_FollowUpOwnsItsCandidates`: a type deleted in a follow-up of another transaction gives the same state as when deleted in a transaction of its own. `TestMergeSession_SameAsImmediateMerges`: 300 seeded lists merged through the session and with each merged cell dropped at once end the same. `TestSquash_PushRunAllocatesLinearly` (20,000 single-value pushes in one transaction), `TestMergeSession_CandidatesOverOneRunAreLinear` (20,000 merge candidates over one run) and `TestCommit_StoreKeepsNoTransaction` (no committed transaction left reachable from the store) guard the merge's cost and memory. 12 mutation controls each fail a test.

## [1.48.1] - 2026-11-22

### Fixed

- **A connection whose handshake had completed could lose its `MaxConns` slot to a later one.** Both serving paths (y-websocket and Hocuspocus) took the global connection slot after the WebSocket handshake, so a client's dial returned while its handler had not reserved anything yet. A client dialed after it could take the last slot first: the earlier one was closed with 1013 and the later one kept. The cap was never passed, but the slot went to the wrong connection. The slot is now taken before the handshake completes (a lock-free compare-and-swap, so it never waits on a document load), held by the handler until the connection is admitted, and given back on every other exit; a y-websocket connection refused at a document cap or by a failed load gives it back before its close, which can take the close limit. `MaxConns` now counts a connection from when its upgrade request reaches the handler. CI showed it as `TestHocuspocusSocketAndDocumentLimits` timing out on the v1.48.0 tag run. Per-document caps (`MaxConnsPerDoc`, `MaxDocs`) are still decided after the handshake, as their documentation now says.
- **An upgrade request with a body is refused with 400.** A WebSocket handshake carries none, and completing one makes net/http read the body first, which a client could stall indefinitely; with the slot now taken before the handshake, such a request would have held a `MaxConns` slot for as long. The response closes the connection without reading the body.
- **The handshake's writes end at `WriteTimeout`.** The 101, and the error response a refused handshake gets (which can quote the request's headers), had no deadline, so a client that reads nothing could hold the handler there, and now a `MaxConns` slot with it. A ResponseWriter wrapped without `Unwrap` by a middleware cannot take the deadline and keeps the old behaviour.
- **A panic in `OnLoadDocument` left the client's socket open.** The handler had already taken over the connection from net/http, which recovers the panic but does not close a hijacked connection, so the client waited until its own timeout. The socket is now closed and the panic goes on to net/http's log. The connection slot comes back too.
- `cmd/yserve` and `cmd/ygo-server` v1.48.1 carry these fixes.

### Tests

- `TestMaxConns_HandshakeOrderKeepsSlot` holds the first connection's handler right after its handshake (an unexported hook) and dials a second: the second must be refused with 1013 and the first admitted, for y-websocket and Hocuspocus. Before the fix it was the other way round.
- `TestMaxConns_SlotReturnedOnEveryExit`: the slot comes back after a refused handshake (both paths), a load error, a load panic, an `OnConnect` panic and rejection, and the document cap; the next connection is admitted. `TestMaxConns_SlotBackBeforeRefusalClose`: a connection refused at the document cap whose client does not answer the close has given its slot back while its handler still waits. `TestMaxConns_UpgradeWithBodyRefused`: an upgrade announcing a body it withholds gets 400 at once, on both paths, and holds no slot. `TestMaxConns_StalledHandshakeWriteReturnsSlot`: over a pipe, a client that reads nothing stalls neither the 101 nor a 32 KiB error response past `WriteTimeout`, on both paths, and the slot comes back. 11 mutation controls each fail a test; the new tests and `TestHocuspocusSocketAndDocumentLimits` pass 50 runs under the race detector.

## [1.48.0] - 2026-11-22

**Upgrade impact**: in a root that received formatted text before it was first read as text, inserts, embeds without attributes and deletes now go where yjs puts them, which can differ from where ygo put them before (see Fixed). Documents that read their roots as text before applying updates, and texts with no formatting, are unchanged byte for byte.

### Fixed

- **A root typed after formatted text arrived edited differently from yjs.** yjs turns a text's search markers off for good when a format marker integrates into it, but a root that receives formatted text while nothing has read it as text holds those markers in a placeholder, and `doc.getText` then builds a fresh text with its markers on. Until the next format marker integrates, yjs starts an insert without attributes, an embed without attributes and a delete at a search marker, with only the formatting of the markers passed from there, so which markers earlier edits left decides the result. ygo walked from the start and collected all the formatting in effect.
  - Text appended after bold text came out bold where yjs writes it plain, an insert at the start of a bold run came out plain where yjs, after an earlier insert inside the run, writes it bold, and deleting the last bold character kept the closing marker yjs deletes with it. Peers converged on what was sent, but the document differed from what a yjs peer would have written.
  - This met every document that receives formatted text before its root is read: one loaded with `persist.LoadDoc`, a client that syncs before the app reads the root, `RestoreSnapshot`.
  - Such a text now uses a port of yjs's marker list (`findMarker`, `updateMarkerChanges`, the repoint on a merge, the clears after a remote transaction and an undo step) until a format marker integrates into it. Inserts with attributes and `Format` walk from the start, as in yjs, and `Format` with no attributes walks the range too there: it changes nothing, but its splits move the markers.
  - `InsertEmbed` of an empty string still inserts nothing, where yjs writes a zero-length item.
  - The last pinned update-event divergence is gone, so the update-event set now counts in the README totals.
  - `gomobile` v1.48.0 carries the fix (a mobile app that loads a document before it reads the root as text is the case it fixes).

### Tests

- 27 update-event scenarios on a root typed late: an earlier insert's marker, embeds and inserts with and without attributes, deletes and deltas that move the markers, the marker moved by a merge, findMarker stepping back over a run, the 80-marker cap, a format with no attributes that only splits, a local and a remote format ending the state, remote inserts and attribute changes that clear the markers and remote changes that do not, an undo step, an XmlText root, a stale marker flag after a clear; as V1, V2 and both by turns.
- `testdata/search-marker-fixtures.json` (`gen-search-markers.mjs`, 19 scenarios): yjs's marker list and each item's marker flag after every op and every commit, through merges, splits (an empty format among them), remote clears, eviction past 80 markers, a refreshed marker spared by it, and seeded random sessions; the state byte for byte at the end.
- Unit tests for an update applied and an insert made in one non-local transaction (the markers clear when the commit reaches the text, not when the update is applied), the MarkerList left empty in the late state, and a nested text never being in it. 30 mutation controls each fail a test.

## [1.47.1] - 2026-11-21

### Fixed

- **A slow client the server closed could stay connected five seconds past `WriteTimeout`.** When a client's send queue filled or stalled before a write to it had blocked (its writer had not yet taken the first message), the close frame went out under coder/websocket's own five-second limit rather than `WriteTimeout`, so a client that reads nothing kept its connection, and its writer goroutine, that long. The close frame now gets `WriteTimeout`, as any write to that client (a write deadline on the transport, which ends the close at once when the frame cannot go out); a client that takes the frame keeps the usual time to reply, and the whole close the server's limit. It shows with a `WriteTimeout` under five seconds (the default is ten); with a longer one, a close frame that takes longer than `WriteTimeout` to go out now ends the close there. `cmd/yserve` and `cmd/ygo-server` v1.47.1 carry the fix.

### Tests

- `TestCloseForCause_FrameBoundedByWriteTimeout`: over a pipe, a connection closed for a full or a stalled queue whose client reads nothing is gone within `WriteTimeout`, its transport closed (it took 5.0 s with 200 ms); a client that reads late but within it gets the 1013 code; a client that takes the frame in time and replies after `WriteTimeout` gets its reply waited for. Three controls (no write deadline, the whole close bounded by `WriteTimeout`, a close without a frame) each fail it. `TestServer_NoWriterLeak`, which timed out in CI on that close, passes 100 runs under the race detector.
- `TestDecodeAny_DeepRefusalIsCheap` bounds the bytes a refusal at the nesting bound allocates (64 times the input; the old bug allocated 2.8 GB for 20 KB) and its allocations with a tenth of margin: its bound of `MaxNesting`+20 failed in CI by two allocations, the whole process's counts moving with the race detector and coverage.

## [1.47.0] - 2026-11-21

**Upgrade impact**:

- **The core module needs Go 1.23** (it needed 1.26). Only `modernc.org/sqlite` held it there: SQLite and the packages that import it are modules of their own now, so an adopter on Go 1.23, 1.24 or 1.25 can use ygo, and the core's dependencies are `coder/websocket` alone.
- **`persist/sqlite`, `gomobile`, `cmd/yserve` and `cmd/ygo-server` are nested modules**, with the same import paths, requiring Go 1.26 and the core at v1.47.0. A program that imports `persist/sqlite` adds it: `go get github.com/Deln0r/ygo@v1.47.0 github.com/Deln0r/ygo/persist/sqlite@v1.47.0` (or `go mod tidy` after upgrading the core). `go install github.com/Deln0r/ygo/cmd/yserve@latest` is unchanged. The examples `collab-server` and `offline-first` run from their own directories (`cd examples/collab-server && go run .`).
- **`gomobile` uses only the core's public API**, so any later core works with it; two names it needed are public now: `JSONValue` (a value as `JSON.stringify` sees it) and `AwarenessSummary` (what an `Awareness.OnChange` callback is told).
- **The coverage report covers the core module only**: the moved packages' statements, and the share of core statements their tests reached, left it, so its percentage starts again from a new baseline.

### Changed

- The core's tests run on an in-memory store (`internal/memstore`) with the SQLite store's behaviour, and one conformance suite (`internal/persisttest`, 34 tests of updates, compaction, documents, versions and the persist helpers) runs on both stores; SQLite's own tests, and a client and a server restarted on SQLite files, run in `persist/sqlite`.
- CI: the core matrix is Go 1.23 (with `GOTOOLCHAIN=local`, a tidy check and the cross builds at the floor) and stable; the nested modules run their vet, race suite, lint and `govulncheck` in a workspace (`tools/go-work.sh`) and, once the versions they require are published, are tidied, built and vetted against them; Dependabot watches every module; the Dockerfile builds `yserve` in the workspace.

## [1.46.0] - 2026-11-20

**Upgrade impact**:

- **New `(*TextEvent).ReadDelta()`**, yjs's `event.delta` getter: its first call for an event, during the commit that delivered it, opens a local transaction with origin nil, which deletes the format markers the walk finds redundant (a marker the transaction added whose value is the attribute already in effect, and an older one whose value is the attribute an added one set), and is committed after the delivering one, with its own update and events. A yjs receiver whose observer reads `event.delta` (y-quill, Lexical's binding) ends with those markers deleted; with `ReadDelta` ygo ends there too. Opt-in: the `Delta` field is unchanged and changes nothing, so an existing observer behaves as before, as a yjs observer that never reads the delta. `Delta` is the delta when the event is first given out, `ReadDelta`'s is computed at its first call, as the getter's is, so it sees what changed the text in between (another event's first read, a transaction run after this one): read before anything changed the text, they are the same. Call `ReadDelta` from the goroutine running the commit (after the commit it deletes nothing and is safe anywhere).
- **gomobile `Text.ObserveChanges` reads through `ReadDelta`**, as a yjs editor binding reads `event.delta`: a receiver of concurrent formatting now deletes a duplicate marker in one extra local transaction (and update), as a yjs editor does.
- **A Text or XmlText whose attributes change gets a `TextEvent`**, with the new `Keys` field, as yjs always builds a `YTextEvent`. It got a `MapEvent`, which `Text.Observe` dropped; a deep observer got a `MapEvent` for it.
- **`Delta` steps over the markers yjs's getter deletes**, as if they were deleted, so it is what the getter returns when read before anything else changed the text: an insert no longer splits at such a marker.

### Fixed

- **A receiver reading text deltas ended elsewhere than yjs.** Two peers bolding the same character: yjs's getter deletes the duplicate, ygo's after-transaction cleanup deleted the first marker, so the states, the extra update and which marker survived differed. The getter's transaction runs where yjs runs it, before the cleanup's, one per event read, also from deep observers (one per event, shared with the copies they get).
- **During Undo and Redo, a transaction run after the manager's own** (a delta read deleting a marker the undo restored) would clear the redo stack and become a new undo step; it goes to the stack yjs puts it on, whatever its origin.
- **A remote change to a text's attributes did not reach `Text.Observe`.**

### Tests

- New fixtures from yjs 13.6.33 (`testdata/event-delta-fixtures.json`, `testdata/gen/gen-event-delta.mjs`, in CI): 33 scenarios of concurrent formatting from two and three peers (the same character bolded twice and three times, an older run made redundant, two texts in one update, texts at two depths under one deep observer, a duplicate next to a deletion, values that differ, an undefined attribute, an unbold, an XmlText, a text attribute with and without a duplicate, 12 from a seeded random search, and 3 delivered as one merged update where the getter deletes a marker right after inserted text), each delivered to receivers whose text is untyped, typed, observed without reading, read by one observer of two, read by an observer, read by a deep observer of the parent, kept unread and read from the callback of a transaction its commit runs later (the format cleanup's), the same followed by that callback's own event (whose delta the older read changes), and read under undo, redo and undo again and then with both stacks emptied a step at a time: 210 receivers, each compared on every update event and whether it is local, the after-transaction trace, every delta and changed key read, what each undo step changed, the stacks and the state after it, and the final state.
- `ReadDelta` reads once per event, also with the copies deep observers get, and deletes nothing after the commit, also on another goroutine (under the race detector); queued work (an UndoManager `Clear` from an update handler) runs before the getter's transaction; a follow-up committed by hand is left to the commit that runs it; a tracked transaction run after an Undo with an origin of its own goes to the redo stack (yjs: stacks 0 and 2).
- Controls: 17, each failing these tests.

## [1.45.0] - 2026-11-20

**Upgrade impact**:

- **V2 updates that hold more structs than bytes are accepted**, as yjs accepts them. V2 run-length encodes most of a struct, so structs without bytes of their own (GC, deleted content, empty nested types) cost almost nothing: yjs writes 500 empty nested arrays in 32 bytes and a million deleted characters prepended one at a time in 42. `ApplyUpdateV2` and `MergeUpdatesV2` refused them (`lib0: truncated input`).
- **An update may hold up to max(its length in bytes, 1,048,576) structs**, summed over its clients; past that, and for a cached key read again for more bytes than that, the error wraps the new `ygo.ErrUpdateTooDense` (it wrapped `lib0.ErrTruncated`). Decoding a struct costs about 900 bytes, so the floor keeps a short V2 update to what the largest V1 message the server takes already costs. A valid yjs update with more than a million byteless structs in a run is refused.
- **`MergeUpdatesV2` holds at most max(the inputs' total length, 1,048,576) structs**, as one update of all their bytes may, counting the document's and the queue's as they are held; past that, and for a merge `ApplyUpdateV2` would refuse, the error wraps `ygo.ErrUpdateTooDense`.
- **`ValidateUpdate` no longer expands V2 bytes it refuses** to tell they are V2: the diagnosis reads them within their length, so a dense V2 update is reported as trailing bytes, not as V2.
- **A struct or delete range ending at 2^53, the end of the clock space, is accepted**, as yjs accepts it: yjs holds 2^53 in its state vector and writes the run back unchanged. ygo refused it (a V1 GC or Skip run since 1.18.1). A run past it is refused, in V1 and V2; yjs reads one with its end rounded.

### Fixed

- **A V2 update with more structs than bytes was refused.** Such updates come from documents with long runs of deleted content, nested types or GC: a text whose characters were prepended and later deleted, two clients typing in turns, many empty nested arrays or maps.
- **A delete set writing a client again and again took quadratic time** (V1 and V2): each range went into the client's sorted ranges on its own. A million such sections did not finish in 30 seconds; they are now sorted once per client, in a tenth of a second. The same held for one V1 entry listing its ranges in descending order, for items not yet received, when it was queued.
- **V2 block clocks and delete-set ranges could wrap past the clock space** instead of being refused, as V1 refuses them.
- **A V1 item whose length ran past the clock space was accepted**, and the next block's clock wrapped to zero; it is refused, as GC and Skip runs were.
- **`MergeUpdatesV2` of many updates took quadratic time**: each applied input reset the search markers of every type the inputs before it had changed. 80,000 updates, each of its own root type, took 32 seconds in 1.44.0; they take a quarter of a second.

### Tests

- New fixtures from yjs 13.6.33 (`testdata/v2-dense-fixtures.json`, `testdata/gen/gen-v2-dense.mjs`, in CI): 9 V2 states holding more structs than bytes (10,000 empty nested arrays and maps, deleted maps, 100,000 and 1,000,000 deleted characters, two clients typing in turns, a key written once for 50 format markers by an encoder with yjs's key cache on), applied and written back byte for byte (and merged with themselves, up to 200,000 structs), and two past the budget (1.1 million structs, and two clients of 600,000 each), refused, the first before any struct is decoded. `ValidateUpdate` of each allocates under 4 MB.
- `MergeUpdatesV2` of two dense updates of different clients (from yjs): the merge applies as the two inputs do. The bounds past the floor are tested with a floor of 20,000 (an unexported variant), on updates of 12,000 structs: two of them are refused together, and merge under the real floor.
- A cached key read past the budget, block and delete-set clocks past the clock space or wrapping, a V1 item running past it, delete ranges ending exactly at it, a million delete-set sections for one client in V1 and V2, a million descending ranges in one V1 entry, and the one-pass range merge checked against inserting range by range on 20,000 random cases.
- `MergeUpdatesV2` of 100,000 updates, each of its own client and root type; of updates whose structs are all queued (from yjs's `diffUpdateV2`): one merged with an empty update gives yjs's bytes, two are refused while held; of updates past the floor whose bytes carry their structs, accepted. The document's and the queue's struct counts checked against their lists across splits, queue merges, retries and commits. GC runs and items ending at 2^53 and past it, alone and added up, in V1 and V2.
- Controls: 29, each failing these tests.

## [1.44.0] - 2026-11-20

**Upgrade impact**:

- **A format attribute whose value is `undefined` itself is kept, as yjs keeps it**, instead of reading as null. A V2 update from a JavaScript peer (`text.insert(i, s, {bold: undefined})`, `text.format(i, n, {bold: undefined})`) and a Go caller's `ygo.Undefined{}` in `Attrs` both make a marker of its own, written as lib0 tag 127, and the formatting code gives it yjs's meaning: an insert that inherits it clears it, a format request with it writes the marker but leaves the run's markers alone, the attributes in effect keep the key. `ToDelta`, `Range` and text event deltas can carry `ygo.Undefined{}` values; `json.Marshal` of them writes null.
- **`Text.InsertEmbed(txn, i, ygo.Undefined{})` returns `ygo.ErrUndefinedEmbed`** before changing anything (it stored null; yjs throws). `ApplyDelta` skips an insert whose embed is undefined and applies the op's retain or delete, as yjs does. An undefined embed a peer sent stays.
- **`RestoreSnapshot` goes through V2**, as yjs `createDocFromSnapshot` does, so an undefined marker survives it, and so does what V1's JSON could not carry in an embed or format value: a byte array (it came back as an object with numeric keys), a BigInt, NaN and Infinity (they came back as null), -0, an undefined inside an object. Documents holding strings a release before 1.26 stored with invalid UTF-8 still restore through V1. The restored document keeps deleted content (GC off), so its bytes are those of `createDocFromSnapshot` into a `new Y.Doc({gc: false})`.
- **V1 cannot carry such a value**: yjs cannot write the document in V1 at all, ygo writes null there, so a V1 reader (including the Go client's local log) gets null.

### Fixed

- **A format attribute set to undefined came back as null**, in the document and in every state written from it, so a JavaScript peer saw `null` where the writer stored `undefined`, and edits around it formatted differently than in yjs (an insert after it, a format next to it, a delete across it).
- **`ToDelta` dropped a `ychange` attribute whose value is undefined** at the next string; yjs keeps it.

### Tests

- New fixtures from yjs 13.6.33 (`testdata/format-undefined-fixtures.json`, `testdata/gen/gen-format-undefined.mjs`, in CI): 28 scenarios with attributes whose value is undefined (inserts inside and outside runs, inheriting, before a marker of another key, formats over plain and formatted text, next to markers of other keys, null over undefined, deletes across them, deltas, a delete and an insert through one cursor, ychange, from a peer and then edited, an embed with an undefined attribute, an undefined embed from a peer, undo and redo) and two snapshots. The writer replays the calls through ygo's API and the receiver applies yjs's V2 updates; both compare the V2 update of every transaction, the event deltas, the state and the delta: 58 subtests, 55 of them fail on 1.43.0.
- Snapshots: a document with 500 empty nested arrays (more structs than bytes in V2) and an undefined marker restores with the marker; embeds keep a byte array, a BigInt, NaN, -0 and a nested undefined; a document with strings an older release stored with invalid UTF-8, which V2's string column joins into valid UTF-8 cut inside a character, still restores through V1.
- Controls: 19, each failing these tests.

## [1.43.0] - 2026-11-20

**Upgrade impact**:

- **Updates that wait for a dependency join the pending buffer as yjs merges them.** Where they cover the same clocks, the buffer keeps what yjs's keeps: at an equal start usually the block that arrived first, the later one cut to what it adds (it kept the longer one); for a GC run and an item at the same clocks the one that arrived second; GC runs that touch or overlap become one. The document once the missing update arrives, and every state written while something waits (`EncodeStateAsUpdate*`, `EncodeDiff*`, `persist.GetDiff`, the server's SyncStep2), are then yjs's. `MergeUpdates` still integrates its inputs instead of merging their bytes as yjs `mergeUpdates` does, and three or more waiting inputs for the same clocks can come out differently (`docs/tech-debt.md`).
- **The cost of a waiting update still depends on the update and the clients it shares with the buffer**, not on the whole buffer; an update of several clients also looks through the buffer's client list once. On the same machine as 1.42.0: with 10,000 waiting blocks over 100 clients, 1,000 more one-block updates take about the same time (2.5 to 2.9 ms against 2.9 ms) with less memory (4.9 MB against 8.7 MB); one update of 10,000 new clients on a buffer of 10,000 others takes 10 ms (8 ms); writing the state of a 20,000-item document while something waits takes about the same time with half the memory.

### Fixed

- **Waiting updates that covered the same clocks left a different document than yjs.** An item and a GC run for the same clocks, arriving from two peers before their dependency: yjs keeps the one that arrived second, ygo kept the first, so once the dependency arrived the text read "habcde" where yjs's read "h", or the other way round.
- **Where waiting updates overlapped, an item ended elsewhere than in yjs.** "abcde" and then "abcdef" for the same clocks: yjs queues "abcde" and "f", ygo queued "abcdef" (yjs keeps "abcdef" only when the second update also holds a higher client, which puts it in front). The state written while they waited differed from yjs's.
- **A cut piece of a nested type's first item waited for the parent.** yjs reads its queue back from bytes, and an item with an origin comes back without its parent, so the piece integrates once its origin is there; ygo kept the parent and the piece stayed queued.
- **Empty structs in a waiting update were dropped.** yjs keeps them (they come only from malformed updates, which it accepts), apart from those at the start of a client that a later struct covers, which its `writeStructs` passes over (it starts from `findIndexSS` of the first clock). An empty GC run of a higher client decides which update is in front at the next tie: ygo kept a GC run where yjs keeps the item.
- **A map value that overwrote another was written with the key bit while anything waited** (info `0xa8` where yjs writes `0x88`; since 1.42.0, also with only deletes waiting). Peers read both the same way.

### Tests

- New fixtures from yjs 13.6.33 (`testdata/pending-merge-fixtures.json`, `testdata/gen/gen-pending-merge.mjs`, in CI): 68 documents holding waiting updates that cover the same clocks in different ways (a shorter and a longer block at one start in either order and with a higher client in either update; three at one start; the same clocks live and deleted, as an item and as GC; GC runs that touch, overlap and lie apart; an empty GC run of a higher client; an empty item before a GC run or a Skip at one clock; a cut through a surrogate pair; array values; map values overwritten while a GC run or a delete waits; a waiting keyed run cut by the state vector; a nested first item cut by GC; a retry that leaves part of the queue). Each is written whole and as diffs against state vectors around every boundary, then the missing update arrives and the document and that transaction's update events are compared; each replays from V1 and from V2 updates: 136 subtests, 84 of them fail on 1.42.0. The generator refuses to write them from a runtime that sorts two elements differently from V8.
- The merge loop: GC runs, GC and an item at one clock, pieces with and without their key, a first leftover with overlapping blocks; the merge of the clients a leftover shares with the buffer against the merge of the whole buffer, on 20,000 random buffers and leftovers with empty structs among them; cut pieces own their text and values.
- Controls: 20, each failing these tests.

## [1.42.0] - 2026-11-19

**Upgrade impact**:

- **State encodings carry the pending buffer, as yjs's do.** `EncodeStateAsUpdate`, `EncodeStateAsUpdateV2`, `EncodeDiff` and `EncodeDiffV2` (and gomobile's), `persist.GetDiff`, the server's SyncStep2 and the Go client's answer to SyncStep1 now append the updates a document holds but cannot integrate yet (`HasPending`), from the target state vector on, with Skip runs over the clocks nobody has sent, and the delete set includes the deletes still waiting for their items. The bytes are those of yjs `encodeStateAsUpdate(doc, sv)`, except where updates waiting in the buffer overlap each other or leave adjacent GC runs that yjs merges (see `docs/tech-debt.md`). Applying such a state to an empty document can leave part of it waiting until the missing history arrives, as with yjs. With nothing pending, the bytes are unchanged. A transaction's update (`OnUpdate`), the Go client's routine sends and its local log, and snapshots still leave the pending buffer out, as yjs's update event and snapshots do; `persist.MergeUpdates` still refuses a log that does not integrate (`ErrIncompleteLog`).
- **`DiffUpdate` carries blocks whose dependencies are absent from the input**, as yjs `diffUpdate` does. It dropped them.

### Fixed

- **A peer synced from ygo missed the updates ygo held but could not integrate yet.** A server that got an update before the one it depends on (delivery out of order, a client that reconnected mid-history) kept it waiting, and the state it sent a late joiner left it out, where a yjs server sends it. In random traces of three clients with shuffled delivery, the final states and diffs that differed from yjs's (3 of 1,200 runs) now match.

### Tests

- New fixtures from yjs 13.6.33 (`testdata/pending-state-fixtures.json`, `testdata/gen/gen-pending-state.mjs`, in CI): 12 documents holding updates that wait (a hole in a client's clocks, a block waiting on another client, deletes of items not seen yet, both at once, blocks of two clients, a waiting block whose start the document has), garbage collection on and off, written whole and as diffs against state vectors inside an item, at and inside a hole, at, inside and past a waiting block, and ahead of the document, V1 and V2. All of them fail on 1.41.1.
- The sync handler answers SyncStep1 with yjs's bytes for every one of those state vectors; a snapshot of a document with updates waiting restores the store's state alone; `DiffUpdate` of a delta whose ancestor is absent carries it, and so does `persist.GetDiff` of a log that holds one.
- 9 controls, each failing these tests.

## [1.41.1] - 2026-11-18

### Fixed

- **An update delivered twice after an undo left ygo's bytes different from yjs's.** Reading an update, yjs cuts the items each block's origin and right origin point into (`Item.getMissing`), also for a block it already has and for one that hangs off a garbage-collected run; the pieces merge back at the end of the transaction, except those an undo brought back, which never merge. ygo made those cuts only while integrating a block that starts where its store ends, so after a delete, its undo and a repeated update (a provider resending after a reconnect does this) it held one item where yjs holds two, and every state it wrote from then on differed from yjs's, V1 and V2. The content read the same. In random traces of a receiver with an UndoManager among three clients, every run that diverged at a step now matches yjs at every step.
- **The same repeated update could split an emoji in two U+FFFD in yjs and not in ygo.** A cut between the two halves of a surrogate pair makes yjs write each half as U+FFFD (`ContentString.splice`), and the pieces merge back like that: the text changes for good, also with no undo involved, for example when a peer typed the pair in two inserts and the second one came again. ygo now makes that cut too.
- ygo makes the cuts that leave a trace (on items an undo brought back, and between the halves of a surrogate pair) and all the cuts of a block it knows in part, at most one per client in an update; the others would merge back, and making each one costs time in proportion to the item it cuts, so a flood of known blocks into one long text would take seconds.

### Tests

- New fixtures from yjs 13.6.33 (`testdata/undo-wire-fixtures.json`, `testdata/gen/gen-undo-wire.mjs`, in CI): 34 sequences of a receiver around a peer's updates: with an UndoManager that deletes, undoes and redoes, in an array and in text, with updates delivered twice; around updates written by hand (a block hanging off a GC run, a known block whose right origin alone points inside an item an undo brought back, blocks known in part); and around cuts inside a surrogate pair; garbage collection on and off. ygo replays the receiver's steps, with the updates in V1 and in V2, and writes yjs's bytes after every step. 30 of them fail on 1.41.0; the other 4 cut nothing that lasts.
- An update of known one-character blocks whose origins point inside one long text costs in proportion to its blocks, also when the text holds an emoji.
- 11 controls, each failing these tests.

## [1.41.0] - 2026-11-17

**Upgrade impact**:

- **Objects read from a peer keep their key order.** When ygo writes a document again (the state a late joiner gets, a compaction, a V1/V2 conversion, `MergeUpdates`, a format value restored around new content, undo), an object a peer wrote goes out with its keys in the order JavaScript holds them, array-index keys first, where ygo sorted them. The bytes now match yjs's. Objects built in Go are written as in 1.40.0.
- **An update holding arrays and objects nested deeper than 10000 levels is refused**, with an error wrapping the new `ygo.ErrNestedTooDeep`, the bound `encoding/json` applies to JSON text. yjs cannot read such a value either: lib0 overflows the JavaScript stack after about 4,700 levels in Node 26.
- **`MergeUpdates` and `MergeUpdatesV2` return a single update as it is**, once it decodes, as yjs `mergeUpdates` does. They used to write it again.

### Fixed

- **An update of nested arrays crashed the process.** Reading a value took one call per level with no bound, so one Map value of arrays nested in each other, 2.8 MB of them (1.4 MB with this release's key order before the fix), overflowed the goroutine stack: a fatal error, which no `recover` catches, under the server's default 4 MiB read limit. Every release before this one is affected. Refusing such a value at the bound now costs about what reading it does; wrapping the error once per level would have allocated over a gigabyte for a 20 KB update.
- **A root type named the empty string crashed ygo writing the document.** yjs allows `doc.getMap("")`; ygo applied such an update and then panicked in `EncodeStateAsUpdate` and every other writer of the document, so one peer's update could stop a server sending the document to anyone. Every release before this one is affected. A relative position can now be anchored on such a root too.
- **An update of nested arrays or objects that each claimed more elements than they held made ygo allocate gigabytes before refusing it**: 2.8 GB for an update of 112 KB. Each container made room for the count it claimed before reading its elements; now it makes room for at most 16, and lib0 makes none. Every release before this one is affected.
- **An object's keys came back sorted from any Go peer.** A JavaScript client that wrote `{name: "a", color: "b"}` and a client that later joined through a ygo server, or read the document after it was compacted, saw `{color, name}`: `Object.keys`, and anything that renders by it, changed order. ygo now keeps the order of each object it reads (Map and Array values, embeds, format values, at any depth), V1 and V2, through item splits and merges, undo and pending updates.
- **A format value ygo restored around an edit was written with its keys sorted**, so a link `{title, href}` that a Go peer split by an insert or a partial unformat came back as `{href, title}`.

### Changed

- **Reading objects whose keys are not in sorted order costs more, and writing them less.** On documents from yjs 13.6.33 holding 5,000 records of six keys, against 1.40.0 (the minimum of 7 alternating runs, in two series on machines under different load): applying one whose records are Map values takes 10 to 16% longer; records holding an array of objects and an object, 15 to 28%; the records as one Array item, 19 to 27%; each with 1.40.0's allocations. Writing such a document takes a fifth to 40% less time, one allocation fewer per object, since the keys are no longer sorted. Records whose keys are already sorted apply 3 to 8% slower and are written as before; a text with 500 links applies 2 to 9% slower. Records appended one update each, as live edits arrive, allocate 15% more. A document holds as much memory as in 1.40.0, within 3%: objects of one shape share one order, those decoded from one update and those that arrive in updates of their own, as live edits do. For the second, the document keeps at most 4,096 shapes and about 1 MiB of them, none of more than 512 bytes of keys, and nothing it keeps outgrows that, whatever a peer sends. Records each of a shape of its own hold a fifth more as Map values, two fifths more as one Array item.

### Tests

- New fixtures from yjs 13.6.33 (`testdata/key-order-fixtures.json`, `testdata/gen/gen-key-order.mjs`, in CI): 29 documents holding objects with their keys out of sorted order: as Map values, nested in objects and arrays, with twenty keys each holding an object, nested 1001 levels deep, several in an array item that an insert splits, an array grown over two transactions (also with plain values on either side) and over three, as an embed and a format value (also an array), a format value a second client restores around an insert and a partial unformat, objects waiting for the update they depend on (also in two overlapping pieces), and objects and JSON text from writers that are not JavaScript (keys out of enumeration order, also with an object before an array-index key, repeated keys, also past sixteen, escaped keys and white space). ygo applies yjs's updates, V1 and V2, and writes yjs's state, V1 and V2, twice; reads yjs's V2 state back to the same bytes; and merges the updates to the same state, also from eight goroutines at once. ygo, as the second client, makes the restoring edits itself and writes yjs's state. Undo brings back a value with its order. 28 of them fail on 1.40.0; the 29th, a repeated key whose last value is sorted, passes there.
- The key order read from V1 JSON text equals the one encoding/json's own tokenizer gives, over 10,000 random texts with escapes, raw bytes that are not UTF-8, lone surrogates, repeated and array-index keys. An object of up to eight keys in the fallback order is read without allocating, and a larger one builds no map of its keys.
- Records of one shape share one order, decoded from one update and applied one update each, V1 and V2; two documents share none; a large update leaves no shapes behind in the document; objects whose keys are already in order get none. Records appended one update each allocate in proportion to their number.
- Nesting: 10000 levels apply and come back unchanged, 10001 and a million are refused, V1 and V2; nested containers that claim more elements than they hold are refused with no room made for them.
- A wire-edge fixture from yjs 13.6.33: a root type named the empty string, written back byte for byte in V1 and V2, with a relative position on it.
- Large values set again and again, one update each, then deleted leave the document holding nothing for them; the document's set of shapes stays within its bounds whatever it is given, and an order it cannot keep is used as it came.
- 59 controls, each failing these tests.

## [1.40.0] - 2026-11-13

**Upgrade impact**:

- **V1 embeds and format values are written as `JSON.stringify` writes them**, the text yjs sends, instead of as `encoding/json` writes them. The bytes change for:
  - a string with `&`, `<`, `>`, U+2028 or U+2029, which was escaped (`\u0026` and so on);
  - a NaN or an Infinity in a plain value: the whole value was `null`, now only that number is (a value stored as JSON with a NaN is still `null` as a whole, since `encoding/json` cannot marshal it);
  - a `float32` in a plain value, now the widened double a JavaScript peer sees (`0.10000000149011612` for `float32(0.1)`);
  - a `[]byte` in a plain value: a base64 string before, now `{"0":1,"1":2}`, as for a Uint8Array, which is also what a Go reader of V1 gets;
  - an integer beyond 2^53, now the double JavaScript holds (`9007199254740992` for 2^53+1), which every reader decoded anyway.
- **A value stored as JSON** (a struct, a typed map or slice, a custom marshaler, a `json.RawMessage`) **is stored in the form `JSON.stringify` writes for `JSON.parse` of its JSON**: array-index keys first, a repeated key once in its first place with its last value, escapes undone except where `JSON.stringify` writes them, numbers in JavaScript's form (`1.50` is `1.5`, `-0` is `0`, a number beyond the float64 range is `null`). `ToDelta` returns that text, and V1 and V2 receivers get that value. Inside such a value, `encoding/json` still marshals a `float32` and a `[]byte` as it always has, at the call.
- **Object keys go out with the array-index keys first**, in ascending order, then the others sorted, in V1 and V2, for objects built in Go and objects decoded from peers alike: the order a JavaScript peer holds them in. `{"10": 1, "9": 2}` was written `10, 9` and is now `9, 10`.

### Fixed

- **A NaN or an Infinity in a V1 embed or format value turned the whole value into `null`.** JavaScript peers got `null` for `{n: NaN, keep: 1}`; they now get the object with `n` null (`{"keep":1,"n":null}`), as from yjs.
- **A `json.RawMessage` holding a number beyond the float64 range, such as `1e400`, made a V1 update ygo itself refused to apply.** It is now `null`, as `JSON.stringify` writes an Infinity.
- **V1 and V2 receivers of a value stored as JSON got its keys in different orders** (the JSON text's in V1, sorted in V2), and a `float32` reached them as different numbers. They now agree. A `[]byte`, NaN, Infinity and -0 still reach V1 and V2 receivers differently, as from yjs: JSON has no bytes, NaN, Infinity or -0.
- **A string attribute or embed with `&`, `<` or `>`, such as a link with a query string, was not byte-identical to yjs in V1**, so a document holding one differed from yjs's whenever ygo encoded it again.
- **README and the yserve guide still called the Hocuspocus server unreleased**; it shipped in 1.37.0.
- **A format value whose JSON is null (a `json.RawMessage("null")`, a nil pointer, a nil typed map) left the attribute set in the writer's own document**, while every peer read it as null and removed it. The writer removes it too now.

### Changed

- **Inserting an embed or format value stored as JSON takes about twice as long** (5,000 struct embeds: 4.4 ms, now 9.3 ms), because its JSON is put into `JSON.stringify` form at the call; encoding it in V1 takes a seventh of the time it did (2.9 ms, now 0.4 ms) and in V2 half. Encoding other objects, embeds and format values allocates as before and takes within 3% of the time.

### Documented

- **A whole-number `float64` set from Go as a Map or Array value stays a float64 on the wire, on purpose.** lib0 writes the same number as a varint, which a Go peer reads back as an `int64`, so `float64(3)` would come back as `int64(3)`; JavaScript peers read the number 3 either way. Embeds and format values already follow lib0 and still read back as `float64` in Go. A test now pins both (README, Strings and values).

### Tests

- New fixtures from yjs 13.6.33 (`testdata/json-text-fixtures.json`, generated by `testdata/gen/gen-json-text.mjs` in CI): 11 documents whose embeds, format values and map values hold those characters, numbers, NaN and Infinity, array-index keys, a Uint8Array and arrays nested 1500 deep. Each is read from yjs's V1 and V2 bytes and encoded again to the same bytes (V2 only from V2: V1's JSON drops NaN and the bytes, in yjs as in ygo), and written through ygo's API to yjs's V1 bytes and, where it holds no NaN (Go's NaN has other bits), to its V2 bytes. Plus 16 JSON texts given as `json.RawMessage`, whose V1 and V2 updates equal yjs's for `JSON.parse` of the text in `JSON.stringify` form: key order, repeated keys, the 2^32-1 index boundary, escapes, lone surrogates, numbers, `__proto__`, 1500 levels of nesting.
- The JSON parser takes the texts `JSON.parse` takes and refuses those it throws on, up to 10000 levels of nesting.
- A value nested deeper than the JSON reader takes is stored as nil, and ygo applies its own update; a format value whose JSON is null removes the attribute in the writer's document as for its peers; two values stored as different JSON are different values.
- 22 controls, each failing these tests.

## [1.39.0] - 2026-11-12

**Upgrade impact**:

- **Generated client IDs are 32-bit**, drawn from [1, 2^32-1] as yjs 13 and 14 draw them; they were 53-bit. Updates and V1 documents get smaller and match yjs: on the B4 trace with a transaction per edit, 6,324,510 bytes of updates instead of up to 8,196,294 and a 311,038-byte V1 document instead of up to 376,756, for an ID of 2^28 or more, as 15 random IDs in 16 are (a smaller one takes 4 bytes instead of 5, and the sizes come out smaller still). IDs up to 2^53-1 still encode and decode everywhere.
- **A document takes a new random client ID when an update made elsewhere advances its own**, as yjs does: another replica uses the same ID, or the document's own history was loaded into a doc with that ID (`persist.LoadDoc`, `persist.LoadVersion` or the client's local store with a fixed `ClientID`, `gomobile.NewDocWithClientID` and then saved state). `Doc.ClientID()` returns the new ID from the update handlers of that update on; its observers and after-transaction handlers still see the old one. Presence keeps the ID it was created with, as in y-protocols, and gomobile `Client.ClientID()` now returns that presence key (it returned the document's ID, the same value until the document changes it). A test that fixes an ID and applies updates written under it sees the ID change, and its later edits go under the new one.

### Fixed

- **Two replicas with the same client ID diverged for good.** Each wrote items with the same IDs, skipped the other's as already known, and the two documents never converged. The replica that receives an update written under its ID now takes a new one, so the edits after that converge. Edits made under the shared ID before then can still differ, as in yjs.

### Tests

- A document that applies an update written under its ID takes a new one, on every path (V1, V2, with origin, stored bytes, `persist.LoadDoc`, `persist.LoadVersion`, the client's local store), after its observers and before its update handlers; a subdocument takes its own, and its parent keeps its ID. The ID stays without another writer: local edits, updates from other clients, the document's own data applied back, undo and redo. Blocks under the ID that wait for a dependency change it when they integrate. `ClientID()` is read during changes under the race detector.
- Two `client.Client`s started with one ID converge on edits both make after the first exchange; on 1.38.0 they diverge. A gomobile client's `ClientID()` stays its presence key after the document changes its ID.
- 14 controls (12 mutations, one of them run against three tests), each failing these tests; the plain-field one under the race detector.

## [1.38.0] - 2026-11-11

### Changed

- **Editing is many times faster.** On the real-world editing trace in BENCHMARKS.md (259,778 edits), on an Apple M3:
  - all edits in one transaction: 20.6 s, now 0.87 s (yjs 1.22 s and reearth/ygo 4.79 s on the same machine);
  - a transaction per edit with an update handler: 23.1 s, now 2.1 s (yjs 1.10 s);
  - encoding the document as a V2 update: 7.5 ms, now 0.8 ms.

  Documents and updates are byte for byte the same, and observers get the same events. There were five causes:
  - Position lookups start from cached positions (search markers). Every insert emptied the cache, a deletion at the cached place dropped it, and every commit emptied it again, so after a Backspace the next lookup walked from the start of the document. The cache now follows local inserts, deletions and commit-time merging, and a lookup steps back from a cached position past its target, as yjs's does. Remote updates and undo steps still empty it.
  - Each commit built the change event of every changed type, whether anything observed it or not, and a text's event walks the whole text. An event is now built when it is first given to an observer, as yjs computes a delta only when it is read. An observer that edits through the transaction being committed, which was never supported, can now see its edit in a later event of the same commit.
  - Commit-time merging removed each merged item from a client's list on its own, moving the rest of the list every time. The list is now compacted in one pass.
  - The V2 encoder built its string column by appending each piece to the whole column so far.
  - A deletion from a text that never had formatting walked the deleted items after it looking for format markers to clean up.

### Fixed

- **An `Array` insert after an insert past the end could land one place early.** An insert at an index past `Len` appends, but the cached position kept the index asked for. The next insert past the end then landed before the previous value instead of after it, and a later insert near the end could land before the last element. The cache now records where the value went. `XmlFragment` and `XmlElement` children were affected the same way.

### Dependencies

- `modernc.org/sqlite` 1.62.0 (Dependabot).

### Tests

- Random edits on two documents of one client, one with the position cache and one without, compared after every edit (each cached position against a walk from the start) and byte for byte at every commit: typing, Backspace, cursor moves, pastes, cuts, embeds, formatting, inserts past the end, nested types, remote edits (half of them concurrent with local ones), undo and redo. 13 controls each fail these tests.
- A deep observer added by a shallow observer during a commit gets the events of the types delivered before, a text's delta included.

## [1.37.0] - 2026-11-11

**Upgrade impact**:

- An empty document name now opens a Hocuspocus session instead of returning HTTP 400. `yserve -path-prefix /ws/` serves Hocuspocus at `/ws` and y-websocket documents below `/ws/`. Client BroadcastStateless messages are relayed as Stateless to Hocuspocus peers; y-websocket peers no longer receive type 6.
- **The server writes messages over 32 KiB as fragmented messages** of 32 KiB frames. Every WebSocket client reassembles them; one that reads frames itself sees continuation frames.
- **`server.Options.WriteTimeout` bounds each 32 KiB fragment of a write**, not the whole message: each fragment restarts it, so a client is cut only when a fragment does not go out in time (3.2 KiB/s at the 10-second default). A message waiting in a connection's queue counts its wait from the end of the last reply written to that connection (its initial sync, a presence snapshot, a Hocuspocus SyncStatus) when that is later than its queuing, so a broadcast can wait up to about twice `WriteTimeout` before the connection is closed with 1013.
- **The `client` drops a peer it has not heard from for the new `Options.PeerTimeout`** (30 seconds by default, y-protocols' value), as y-protocols does. A peer that renews its presence, as every y-protocols client does every 15 seconds, is not affected; a negative value keeps the old behaviour.

### Added

- Serve `@hocuspocus/provider` 2.15.3, 3.4.4 and 4.8.0 through `Server.HocuspocusHandler()`, or `Handler()` at an empty document name. A socket can carry several document keys, including provider 4 session-aware keys. Each key has its own admission, permission, awareness ownership and close lifecycle; replies and broadcasts retain the recipient's key.
- `Options.OnAuthenticateRequest` checks each new key's token with the upgrade request and can grant read-only access. `OnAuthenticate` remains the fallback. Frames received before the token wait in a queue bounded across the socket by 1000 messages, 5 MiB and 100 pending keys. A refusal drops that key's queue and allows another token attempt on the same socket.
- `Server.SendStateless` sends to a document's Hocuspocus peers. `IdleTimeout` and `AuthTimeout` default to 60 seconds; the latter is an absolute deadline for the first admitted key. `MaxConns` counts sockets, including ones awaiting authentication; per-document limits and `Stats.Connections` count keys. All keys share one bounded send queue and writer.
- `client.Options.PeerTimeout`: how long the client keeps a peer's presence without hearing from it (see Upgrade impact).
- CI runs the stock providers against ygo for sync, offline edits, acknowledgements, read-only access, denied tokens, stateless messages, shared sockets, session-aware keys, y-websocket peers, presence renewal and yserve's endpoint routing.

### Fixed

- **The server dropped a client whose ping came while it wrote a long message to that client.** The pong needs the frame lock, which a message written as one frame held for the whole write; after 5 seconds the read loop gave up and ended the connection. The Go client pings only after half its `LivenessTimeout` with nothing read, so the window was a ping already out when a long write began.
- **A slow client could never get a large document.** `WriteTimeout` (10 seconds by default) bounded the whole message, so an initial sync that took longer was cut, and the client reconnected and was sent it again; in a room with edits going on, the edits queued behind the initial sync counted as the client falling behind and closed it with 1013. A client on a 1 MiB/s link now gets a 6 MiB document with a 2-second `WriteTimeout` while a peer edits every 300 ms. A large update from a peer is still fan-out: if the edits queued behind it wait too long, the slow client is closed with 1013 and gets the content as its initial sync when it reconnects.
- **The y-websocket `client` sent edits made offline twice on reconnect**, as an update and again in the reply to the server's SyncStep1. Both modes now hold local edits until that reply has carried them (or, for a server that sends no SyncStep1, until its SyncStep2), and send no empty update.
- **The `client` kept a silent peer's presence** until the connection closed when the server never sent its removal.
- **A Hocuspocus provider with a one-character document name and a long token, connected to a y-websocket endpoint, was closed with 1011** and an awareness decode error instead of the hint to connect to the Hocuspocus endpoint: its first frame reads as an awareness update that fails to apply.


### Dependencies

- `modernc.org/sqlite` 1.61.1 (Dependabot).

### Tests

- A client reading 8 MiB at 1 MiB/s pings a megabyte into the server's write and gets its pong, and the whole message arrives.
- A client on a 1 MiB/s link joins a room with a 6 MiB document while a peer edits every 300 ms, with a 2-second `WriteTimeout`, and gets the document and the edits after it; without either half of the fix it is cut.
- An edit made between two sessions goes up in one frame and no update is sent besides; the v1.36.0 client fails it 10 runs out of 10. A live edit still goes out as an update.
- A peer silent for `PeerTimeout` is dropped, not before.
- A client that falls behind while it keeps asking for the room's presence, so that replies are written to it all along, is still closed with 1013 "send queue stalled".

## [1.36.0] - 2026-11-10

**Upgrade impact**:

- **The Auth sub-types are Hocuspocus's numbers now:** Token 0, PermissionDenied 1, Authenticated 2, as `@hocuspocus/common` 2.15, 3.4 and 4.8 have them; ygo had PermissionDenied 0, Authenticated 1, Token 2, which no client uses. On the server's y-websocket path, which runs `OnAuthenticate` for an Auth frame without a routing key, the Authenticated reply changes from `02 01 00` to `02 02` plus the scope (`"read-write"`, or `"readonly"` on a read-only connection), PermissionDenied is `02 01` (was `02 00`), and a Token must use sub-type 0 (was 2).
- **An Auth frame without a payload and a CLOSE without a reason decode** (a server's token request, a provider's CLOSE). The server closed the connection with 1002 on either before. Now a bare `07` is ignored, and an Auth Token without a payload is the token `""`: the server runs `OnAuthenticate` with it, or with no hook replies Authenticated. An Auth with the old Token number (`02 02` followed by a token) is ignored: no hook call, no reply.
- **The `client` is unchanged unless `Options.Hocuspocus` is set.**

### Added

- **Hocuspocus mode in the `client`** (`Options.Hocuspocus`), for `@hocuspocus/server` 2, 3 and 4:
  - every frame starts with the document name, and the URL is dialed as given, without a trailing slash;
  - the session opens with Auth (`Options.Token`, or `Options.TokenFunc`, asked once each connection is up, as the provider asks its token function, and, off the read loop, whenever the server asks for the token again; a refreshed token goes only to the connection that asked), SyncStep1 and the awareness state, as providers send them;
  - `OnAuthenticated(scope)` and `Client.Scope()`; a refused token is `ErrPermissionDenied` with the server's reason, and the next dial waits at least 30 seconds, as it does after a TokenFunc error; to stop, call `Close` from another goroutine than `OnError`'s (`go c.Close()`), since `Close` waits for it;
  - `Client.Unsynced()` counts the sync messages the server has not confirmed, as the provider's `unsyncedChanges`; a read-only connection's refused update is `ErrUpdateRefused`;
  - a CLOSE from the server is `ErrDocumentClosed` and the client dials again; `Close` sends the provider's CLOSE first;
  - `OnStateless` and `Client.SendStateless` for stateless messages;
  - local edits wait for the reply to the server's SyncStep1, which carries them, so offline edits go up once;
  - with nothing else to send for half the awareness timeout, a QueryAwareness keeps server 4's idle timeout off: it counts no client ping, and every server ignores QueryAwareness.
- **gomobile:** `SetHocuspocus(token)`, `SetToken`, `Scope`, `Unsynced`, `SendStateless`, and an optional `AuthListener` (`OnAuthenticated`, `OnPermissionDenied`) set with `SetAuthListener`, apart from `Listener` so existing implementations keep compiling. Its calls run on goroutines of their own, so `Close` is safe from them.
- **`internal/sync`:** `EncodeRoute`, `DecodeRoute`, `RouteDocName`, `ScopeReadWrite`, `ScopeReadOnly`; `EncodeAuthAuthenticated` takes the scope.

### Tests

- **Against the real servers** (new CI job `hocuspocus`, `testdata/e2e/hocuspocus.mjs` driving the Go program `testdata/e2e/hpclient`): `@hocuspocus/server` 4.8.0, 3.4.4 and 2.15.3, each next to the provider of its version, and server 2.15 without an `onAuthenticate` hook. Per server: authenticated read-write, synced, a late joiner reads the provider's edit, edits both ways, `Unsynced` back to 0, presence both ways, stateless both ways, no error over the session; a refused token (`ErrPermissionDenied` with the reason, never synced); a read-only token (scope, `ErrUpdateRefused`, not applied, `Unsynced` above 0). Server 4.8 with a 1.5-second timeout: the keepalive holds past it, and without it the server's CLOSE is `ErrDocumentClosed` and the client syncs again. 60 checks.
- **Against a scripted server** (`client/hocuspocus_test.go`): the opening frames byte for byte, offline edits made between two sessions only in the reply, `Unsynced` up with an update and down with its SyncStatus, one error per refused attempt and the denial wait, a refused update, a server CLOSE and the reconnect, the CLOSE on `Close` with no error even when the server's answer comes before the cancel, the token request, a refresh that does not hold the read loop when the server closes meanwhile, a late refresh not sent on the next session, no TokenFunc call for a refused dial, the wait after a TokenFunc error, frames for another document dropped, no Pong to a Ping, stateless both ways, the keepalive. Run locally with `-race -count=10`.
- **gomobile:** the `AuthListener` gets the scope and the refusal reason, and `Close` from `OnPermissionDenied` returns.
- **`internal/sync`:** the Auth, CLOSE, SyncStatus and routing-key bytes against captures of the real providers and servers.

### Documentation

- README, `docs/yserve.md`, `gomobile/README.md`: the Go client speaks Hocuspocus; yserve still does not serve Hocuspocus providers. `docs/tech-debt.md`: "Hocuspocus framing" resolved for the client, open for the server; new entry "The y-websocket client sends offline edits twice on reconnect". `docs/yrs-port-notes/protocol-sync.md`: the Auth notes corrected.

## [1.35.0] - 2026-11-10

**Upgrade impact**:

- **The `client` drops a dead connection and reconnects.** When nothing was read from the server for `LivenessTimeout` (30 seconds by default, at least 1 second), nothing the client wrote made progress in that time, and a WebSocket ping got no pong for half of it, the client closes the connection and dials again, as y-websocket does after 30 seconds without a message. `OnError` gets `ErrServerSilent`, or the read error when the ping's own write blocked for 5 seconds and the WebSocket library closed the connection first. While the client is busy with a frame it read (a large update applying, a callback that blocks), the check waits; a write of which the kernel takes no 16 KiB chunk for the whole timeout, with nothing read for half of it, drops the connection all the same. With the check on, a dial is bounded by the same timeout. A negative `LivenessTimeout` turns the check off.
- **An idle connection sees a ping** whenever nothing was read for half the timeout, in a quiet room about every 15 seconds. A server that answers no pings and sends nothing for 30 seconds is reconnected to each time; set `LivenessTimeout` negative for it.
- **The client dials through a clone of `http.DefaultTransport`**, with its dialers (a custom TLS dialer included) and its proxy and TLS settings, and counts bytes on the connections they open. A `DialTLSContext` connection is handshaken by the client within the dial's bound, and one that negotiated h2 fails the dial with a message that says so. If `http.DefaultTransport` was replaced by something that is not an `*http.Transport`, the client dials as before and the check is off. On js/wasm the check is off too: the browser's WebSocket has no ping.
- **Write progress is the kernel taking bytes** into the socket's send buffer, which a dead path does until the buffer is full: a client that keeps writing is dropped only after that, which on Linux can take minutes.

### Fixed

- **A connection that died without a FIN or RST went unnoticed** until TCP gave up: a phone that changed networks, a NAT that dropped the mapping, a server that hung. The client stayed synced, edits went nowhere and peers looked online.
- **A dial could wait for good** on a path that takes the TCP connection and forwards nothing. It still can with the check off.

### Added

- `client.Options.LivenessTimeout` and `client.ErrServerSilent`.

### Tests

- Through a proxy in front of `server`:
  - a connection that goes silent is dropped after the timeout, `OnError` gets `ErrServerSilent`, and the client syncs again on a new one;
  - an idle healthy connection gets pongs and is kept;
  - 8 MiB coming in at 2 MiB/s with a 2-second timeout, and going out at 2 MiB/s with a 3-second one, are not cut;
  - a dial through a path that forwards nothing fails after the timeout and is tried again;
  - a negative timeout turns the check off: no session runs it;
  - a 50ms timeout is raised to 1 second and keeps a healthy connection;
  - a callback that blocks for three timeouts does not get its connection cut;
  - a 32 MiB reply the read loop writes to a path that stops taking bytes is cut by the stalled-write rule;
  - a deprecated `DialTLS` against a path that never answers the TLS handshake leaves no handshake behind after `Close`;
  - over a custom `DialTLSContext` on `http.DefaultTransport` and a wss URL, the connection is counted and kept;
  - no client goroutine is left after `Close` with a ping out.
- The same tests ran three times under `-race` in a Linux container limited to 2 CPUs.

### Documentation

- `docs/tech-debt.md`: the liveness part of "Go client presence" is resolved; new open entry "yserve drops a client whose ping comes during a long write to it".

## [1.34.0] - 2026-11-10

**Upgrade impact**:

- **The `client` renews its presence.** While connected it sends its awareness state again once the state is half the awareness timeout old (15 seconds by default), as y-protocols does. Every new connection sends the state one clock up, and sends none when no state is set (it sent an empty or removed one). Each renewal and each connection fires the client's `Awareness().OnUpdate` with the local client as updated and origin `"local"`; `OnChange` does not fire, the state is the same. Code that treats every local `OnUpdate` as a user action sees one per connection and one every 15 seconds.
- **Peers' presence is dropped when an open connection closes**, as y-websocket drops it: `OnChange` and `OnUpdate` report the peers removed, after `OnSynced(false)` when the connection had synced, and `States()` holds only the local client until the next handshake. A failed dial leaves the awareness alone. gomobile's `ObservePresence` sees the peers leave on a disconnect and come back after the reconnect.

### Fixed

- **An idle Go client disappeared from its room after 30 seconds.** It sent its presence once and never again, so the server's sweep and every y-protocols peer removed it while it was still connected. A JavaScript peer on y-websocket, checking every 3 seconds, still saw an idle v1.33.0 client at 30 seconds and no longer at 33; it now sees it as long as it is connected.
- **A Go client was invisible after a reconnect** until its state changed: the server keeps the clock of the state it removed when the connection dropped, and refused the same state at that clock.
- **A Go client was invisible after the server noticed late that its old connection had died.** When a reconnect came first, the server removed the client's state as the old connection ended, at the clock the new connection had set, and peers took the removal. The client raised its clock against it and sent nothing until its state changed. It now sends the state again at once, as y-websocket does, so peers see it leave and come back.
- **A peer that left while the client was offline stayed in its presence for good.** The server answers a reconnect with the states of the peers online, so one that left in between was never reported removed.

### Added

- `client.Options.AwarenessTimeout`: how long peers keep the client's presence without hearing from it, 30 seconds by default. Set it to the server's timeout when that is shorter (`yserve -awareness-timeout`, `server.Options.AwarenessTimeout`); the client renews at half of it, checking every tenth (at least every 100ms). Do not set it above 30 seconds when JavaScript peers are in the room: y-protocols times out a client it has not heard from for 30 seconds.
- `ygo.Awareness` methods `RenewLocalState(olderThan)` and `ForgetRemote()`, which the client uses for the above.

### Tests

- Through `server`:
  - an idle client is never reported removed to a peer for three times the server's awareness timeout;
  - a client is visible again right after its connection drops and it reconnects;
  - a client whose old connection the server ends only after the reconnect (a proxy keeps the server's side open) is visible again right after the removal;
  - a peer that left while the client was offline, with the reconnect held until the server has removed it, is gone once the client reconnects;
  - a peer still online is back at once, without waiting for its next renewal, and was reported removed only after synced turned false;
  - an `AwarenessTimeout` of 5 nanoseconds no longer panics the client;
  - failed dials leave states the client did not bring in its `Awareness`.
- `RenewLocalState` and `ForgetRemote` against their rules: the age threshold, no revival of a removed state, `OnUpdate` without `OnChange` on a renewal, both events on a forget, the local client kept, a remote state taken again at its old clock.

### Documentation

- `docs/tech-debt.md`, "Go client presence": the client still does not sweep peers that went silent and has no liveness check of its own; y-websocket does both.

## [1.33.0] - 2026-11-10

**Upgrade impact**:

- **`undefined`, BigInt and -0 keep their identity.** A JavaScript `undefined` reads as `ygo.Undefined{}` (it was nil), a BigInt as `ygo.BigInt` (it was int64, and float64 in V2 format attributes and embeds), and -0 as a float64 negative zero (it was 0), from `Get`, `ToDelta`, events and `OldValue`. Code that checks `v == nil` or asserts `.(int64)` or `.(float64)` on such values behaves differently. All three are written back as lib0 writes them, except a format attribute whose value is undefined itself (below).
- **A Go negative zero** (`float64` or `float32`) is written as `7d40`, as lib0 writes -0; it was a float64 (tag 123) or a float32 (tag 124). A document holding one changes those bytes on its next encode.
- **V1 JSON content** (format attributes and embeds): -0 is written as `0`, an undefined object entry is left out and an undefined array entry is null, as `JSON.stringify` writes them; Go's encoder wrote `-0`. A BigInt is written as a number, where `JSON.stringify` throws, so in V1 a BigInt in a format attribute or an embed reaches every reader as a Number and loses digits beyond 2^53, while the writer's own document keeps the BigInt: formatting the range again with the same BigInt is a no-op on the writer and writes markers on every V1 reader. V2 keeps the BigInt everywhere. gomobile syncs V1.
- **gomobile JSON** (`GetJSON`, `ToJSON`, change listeners): an undefined object entry is left out and an undefined array entry is null, as `JSON.stringify` writes them; a top-level undefined, which `JSON.stringify` cannot write, is null; -0 is 0; a BigInt is a number. A map change whose old value was undefined has no `oldValue`.
- **Not changed: a format attribute whose value is `undefined` itself** reads as nil, as before, and is written back as null (`7e` where the writer wrote `7f`). yjs keeps it (`toDelta` gives `{x: undefined}`) and treats it as null at most lookups but not all; ygo does not model the difference. A Go caller's top-level `ygo.Undefined{}` as a format value or an embed is stored as nil, what every reader gets.
- Documents an earlier version re-encoded keep what it wrote: null for an undefined, a number for a BigInt, 0 for -0.

### Fixed

- **A BigInt, `undefined` or -0 that a JavaScript client stored came back changed** to every client that read it from a Go peer's state: a late joiner, or anyone after the server compacted. `2n ** 53n + 1n` came back as the Number 9007199254740992, `undefined` as null (also inside objects), -0 as 0. Clients online at the time got the original bytes, so the document's value differed between clients.
- **Format attributes compared a BigInt as a float64.** `5n` equalled `5`, and `2n ** 62n + 1n` equalled `2n ** 62n`, so a format yjs writes was skipped. A BigInt now equals only the same BigInt, as JavaScript's `===` has it.
- **V1 JSON wrote -0 as `-0`**, where yjs writes `0`.

### Added

- `ygo.Undefined` and `ygo.BigInt`, to store a JavaScript `undefined` or BigInt from Go.

### Tests

- 20 scenarios from yjs 13.6.33 (`testdata/any-value-fixtures.json`): undefined, BigInt (5, -1, 2^53+1, -2^63) and -0 as map values, inside arrays and objects, in a subdocument's options, and in V2 format attributes and embeds. Each is read back as the right Go value, re-encoded to yjs's bytes (V2 always, V1 where yjs can write it: not for a BigInt format attribute or an embed, and a V1 format attribute has no -0 to read), and, where the API can write it, written from Go to the same bytes.
- Formatting over an equal and an unequal BigInt, and over -0, against yjs's choice to write or skip markers.
- The stock-client job reads a BigInt, undefined, -0 and an object holding them back through yserve as a late joiner; v1.32.0 fails all four checks.

## [1.32.0] - 2026-11-10

**Upgrade impact**:

- **Document names keep every path segment.** The default `DocNameFn` dropped the first of several path segments, so the rooms `team-a/doc` and `team-b/doc` were one document and each saw the other's edits. It now takes the path below the mount point of the ServeMux pattern the request matched (`r.Pattern`, cut after its last literal slash), or the whole path when there is no pattern.
  - Unchanged: a one-segment room at the root (`/room1`), everything under a one-segment ServeMux mount (`/collab/room1`, `/collab/team-a/doc`), and exact patterns of one or two segments (`/ws`, `/ws/doc`).
  - Renamed:
    - a path of two or more segments with the handler at the root, used directly or on a ServeMux at `/`: `/team-a/doc` is `team-a/doc` (was `doc`), and behind a proxy that keeps a prefix `/ws/demo` is `ws/demo` (was `demo`);
    - a ServeMux mount two or more segments deep: `/api/collab/room` is `room` (was `collab/room`), and so for exact patterns of three or more segments;
    - a mount prefix with no ServeMux pattern, under chi, gorilla/mux, gin, echo or `GODEBUG=httpmuxgo121=1`: `/collab/room1` is `collab/room1` (was `room1`).
  - Stored documents keep their old names, so a renamed room starts empty; a y-websocket client that still holds the room's data sends it again when it connects. To keep a name, mount the handler on a ServeMux at the prefix, strip the prefix in `DocNameFn` (`strings.TrimPrefix(r.URL.Path, "/collab/")`), or run `yserve -path-prefix /ws/`. A `DocNameFn` can also restore the v1.31 rule exactly, and with it the rooms that share a document. The deprecated `ygo-server` takes the new names and has no `-path-prefix`.
  - `yserve` with a `-path-prefix` other than `/` puts a ServeMux in front, which redirects paths with `//` or dot segments; WebSocket clients do not follow redirects.
- **Read limit.** A client message may be up to 4 MiB when `ReadLimit` is zero; it was 32 KiB. The send queue's byte default stays 16 MiB.
- **gomobile: `XmlFragment.ToString` and `XmlElement.ToString` are now `String`** (Swift `string()`, Kotlin and Java `toString()`). This breaks iOS code that calls `toString()` on these two types, in a minor release, because the old name made the Android binding impossible to compile.

### Fixed

- **Rooms whose names differ before a slash shared one document** (see Upgrade impact). A y-websocket client in `team-b/doc` received what another wrote in `team-a/doc`.
- **A message over 32 KiB never got through.** The server closed the connection with 1009 and a y-websocket client resent the same message on every reconnect: a 40 000-character paste never reached anyone, with 18 closes in 3.5 seconds.
- **The Android binding did not compile from v1.8.0 on.** gobind turned `ToString` on `XmlFragment` and `XmlElement` into a second `toString()` in the generated Java.
- **`TestClient_ForwardsFormatCleanup` failed on slow machines.** It required the format cleanup as an update of its own, and on a slow machine the deletion can reach the server inside another update. It now checks the delete set of every update the server applies. The old version failed in 5 of 150 runs in a Linux container limited to 0.25 CPU with `-race` and coverage, the new one in none.

### Added

- `yserve -path-prefix`: the URL path the documents live under.

### Documentation

- The README, `docs/yserve.md` and the comments in `client`, `server`, `cmd/yserve` and `gomobile` no longer say ygo is Hocuspocus-compatible. `@hocuspocus/provider` 2.15, 3.4 and 4.8 cannot sync with yserve, and the Go client cannot sync with `@hocuspocus/server` 4.8: Hocuspocus starts every frame with the document name, ygo does not. Earlier entries in this file that say otherwise are wrong on this point.
- The README lists the known gaps, measures B4 against yjs on one machine, and lists every Any value that changes when ygo encodes it again.

### Infrastructure

- CI runs stock y-websocket 2.1 and 3.1 clients against the yserve binary (`testdata/e2e`): sync, presence, a 200 000-character paste, rooms with a slash, a restart with a store, `-path-prefix`. On v1.31.0 the paste, the rooms and the restart fail.
- CI binds the Android AAR on every push to `main` and every pull request.
- A failed Coveralls upload no longer fails the build.

## [1.31.0] - 2026-11-03

**Upgrade impact**:

- **Awareness.**
  - The first local state goes out with clock 1, not 0, so JavaScript peers see a Go client from its first state on.
  - Removing a remote client (`RemoveState`, `SweepOutdated`) keeps its clock, and the removal goes out at it.
  - `OnChange` listeners run before `OnUpdate` listeners, and each kind in registration order.
  - `Encode(nil)` lists clients in the order their states appeared, then tombstones.
  - The classes `OnChange` and `OnUpdate` report are y-protocols':
    - `OnChange`'s `Updated` no longer carries added and removed clients;
    - a client that comes back after a removal is updated, not added;
    - self-eviction is reported removed, through both events.
  - `RemoveLocalState` before any state, or when already removed, sends a tombstone one clock up and reports the local client removed, as y-protocols' `setLocalState(null)` does; it used to do nothing.
- **Observers.** An observer added during a delivery is called in that delivery, and one removed during it is still called, as in yjs. Before, the first was skipped and the second dropped. `Branch.Observers` and `DeepObservers` now only mirror the lists; setting them does nothing.
- **Root constructors.** `NewMap`, `NewText` and the others find and type the root under the document lock; inside an open transaction use the new `*In` forms.

### Fixed

- **A Go client's first awareness state was invisible to JavaScript peers.** It went out with clock 0, and y-protocols takes a client it has not seen only at a clock above 0, so presence appeared with the second state, a heartbeat later.
- **A remote client the server removed could not come back with its next state.** The removal raised the client's clock, so the client's next state, one clock up, was refused. y-protocols raises only the local client's clock on removal.
- **Root constructors raced transactions on other goroutines.** `NewText(d, name)` and the others typed the root after `Doc.Branch` had released the lock, and reading a nested type (`Map.Get`, `Array.Get`) wrote its type again, so readers holding `ReadTxn` at the same time raced each other. Both were reported by `-race`. Typing now happens under the lock, and a read only wraps.
- **Registering an observer raced a commit on another goroutine.** The lists now have a lock of their own, never held while an observer runs.
- **Observers added or removed during a delivery.** Deliveries now follow yjs EventHandler for shallow and deep observers. The delivery walks the list it started with, an addition joins it until the first removal, and a removal, also of an observer already gone, leaves the walk on the old list.
- **`OnUpdateV2` handlers were read before the `OnUpdate` delivery.** An update handler that swapped the V2 handler reached the old one. Each list is now read right before its own delivery, as yjs does.
- **Awareness snapshots changed from one connection to the next.** The initial sync and the QueryAwareness reply listed clients in Go map order; they now follow the order the states appeared. With only tombstones left, the QueryAwareness reply sent them; it now has no entries, as a y-protocols snapshot of live states.
- **Concurrent `ObserveChanges` calls on one gomobile handle could leave a listener nobody could remove.** The replace step is serialized per handle.
- **Awareness events reported the wrong classes.** `OnChange` put added and removed clients into `Updated` as well. A client coming back after a removal was reported added, where y-protocols reports it updated. Self-eviction (a remote removing the local client while it is online) was reported updated and fired no `OnChange`; y-protocols reports it removed through both. All now follow y-protocols, checked entry by entry against its output for the same bytes.
- **An awareness state with the same JSON value fired `OnChange`.** States were compared as bytes, so another key order or `1.0` for `1` counted as a change. y-protocols compares the parsed states, and so does ygo now.
- **A live awareness snapshot could carry a tombstone.** The snapshot took the client IDs under the lock and encoded them after taking it again, so a client removed in between went out as null. 17 of 20 stress runs caught it. The IDs and states are now read under one lock.

### Added

- `MapIn`, `ArrayIn`, `TextIn`, `XmlFragmentIn`, `XmlElementIn` and `XmlTextIn`. They take an open transaction and return the root types `NewMap` and the others return, as yjs `getMap` works inside `transact` (yrs `get_or_insert_map` on a transaction).
- `Awareness.ClientIDs()`: the clients with a state, in the order their states appeared. `Awareness.EncodeLive()`: those clients encoded, an update with no entries when there are none.
- `Branch.AddObserver`, `AddDeepObserver`, `CallObservers`, `CallDeepObservers`, `ObserverCount`, `DeepObserverCount` and `HasDeepObservers`: the block-level registration and delivery the typed `Observe` methods use. The counts are the safe way to read the lists. The `Observers` and `DeepObservers` fields are written under the listener lock but not read under it, so reading them while another goroutine registers an observer is a data race.

### Infrastructure

- The awareness fixture test compares clocks as well. It said it did and compared only IDs and JSON.
- The vulnerability check (`vuln.yml`) also runs in the two nested modules.
  They are modules of their own, so the check in the core never saw their
  dependencies, and both still required versions with published advisories
  (see nats/0.2.1 and matrix/0.1.2).

## [1.30.0] - 2026-10-28

**Upgrade impact** - An update whose blocks wait on blocks of other clients
in the same update now integrates in yjs's order. Where it differs from
before, so do the order an UndoManager restores a tracked update's
deletions in, the order deleting a map walks its keys, the order of
observer events, the order `OnSubdocs` lists added subdocuments in, and
what the format cleanup deletes. Blocks that wait on another update are
retried when the store passes the clock yjs records for them, not on every
update, so one can wait one update longer than before. `MissingSV` now
names, for each client the queue waits on, the clock the document has for
it; it used to name the missing clock plus one, which left out the very
block a peer's diff had to carry.

### Fixed

- **An update's blocks integrated in passes, not by dependency.** A block
  that waited on another client's block of the same update was skipped and
  taken in a later pass; yjs follows into that client at once and takes its
  blocks one by one until the one waited on is in. The order of the
  transaction's deletions, of the map keys it set first and of the types it
  changed first could differ from yjs, and with them undo, map deletion,
  observer order and the format cleanup (the two pins of this kind are
  gone). Integration is now a port of yjs `integrateStructs`: references
  are checked on the block as decoded, before its known prefix is cut, a
  wholly known block whose reference is missing still holds back its
  client, and a hole or a wait on an update that has not come holds back
  every block on the stack.
- **A queued block was retried whenever anything was queued.** yjs retries
  its queue only when an update reaches a clock it recorded as missing;
  ygo let a block in one update earlier when its dependency arrived below
  that clock.
- **`MissingSV` asked for the clock after the missing one.** A document
  waiting on 1:0 asked for client 1 from clock 1, and a peer's diff against
  that left 1:0 out, so the document stayed stuck. It also returned an
  empty vector, documented as "nothing is queued", for a queue that held
  only deletes.
- **`MergeUpdates` dropped a queued block that reached past what the
  document had.** A block queued as it came (waiting on another client)
  can start below the store clock; merging now carries its unknown part,
  where it dropped the whole block.
- **`OnSubdocs` listed added subdocuments by client, highest first, not in
  integration order.** A subdocument typed after one imported from a lower
  client was listed first; yjs lists them as they integrate.
- The queue of blocks waiting for their dependencies keeps one record per
  clock range, as yjs's merged pending update does, and no Skip records.
  Peers splitting one run at different points used to leave every split
  queued.

### Changed

- `modernc.org/sqlite` moves from 1.60.1 to 1.61.0 (SQLite 3.54.1; libc
  v1.77.1 to v1.79.0, the version sqlite's own go.mod pins, as upstream
  requires of downstream modules). The change that matters for ygo's SQLite
  store: a statement waiting for a lock under its `busy_timeout` (5 s) now
  stops once its context is done. A `Flush` with a 300 ms context, against
  a write lock another connection holds, returned after 5.2 s on 1.60.1 and
  after 300 ms on 1.61.0, both with the context's error. The nested NATS and
  Matrix modules move with the core's `golang.org/x/sys`.

### Infrastructure

- Seven update-event scenarios from yjs 13.6.33 for blocks that wait on
  each other: a chain over three clients, the next block of the client
  waited on, a wall then a retry, a retry that waits for the recorded clock,
  a real block after a Skip, a wholly known block that still holds its
  client back, a partly known block that waits on its reference as it came.
  112 scenarios, 1 pinned. Every event now also records the types its
  transaction changed, in order (yjs `transaction.changed`, ygo
  `ChangedTypes`), and every scenario is replayed with its updates as V1,
  as V2 and as both by turns. The generator marks relay documents, whose
  roots nothing reads, and checks the shape of the updates a scenario
  relies on.
- A perf smoke job (`.github/workflows/perf.yml`): `.github/perfsmoke`
  built against the commit and the one before it (for a PR, the merge
  base), five workloads on 20,000 B4-shaped synthetic edits (one
  transaction, a transaction per edit, replaying those updates, state
  encode and apply, four writers' updates replayed out of order), each
  checked against a plain-string model. Each workload runs in a process of
  its own, base and head by turns over 7 rounds; the job fails when head's
  fastest round is more than 1.30 times base's on any workload, and warns
  above 1.15. A commit line reading `perf-smoke: accept` in the compared
  range turns the failure into a warning. Checked before use: head against
  itself stayed at 0.87 to 1.15 on a loaded laptop; a slowdown in each
  workload (search markers off, a delay per commit, per apply, per encode,
  a retry on every update) turned it red, and a Delete that does nothing
  failed it on the text, not on time.
- `TestServer_ReadLimit_DefaultDropsOversizeFrame` failed about 1 run in 70:
  since 1.28.0 the server cuts a connection without draining an oversize
  frame, so the client's write of it can fail. The client still reads the
  1009 close (300 of 300 probe runs, also when the write failed); the test
  now allows the write to fail and checks for 1009, where it accepted any
  read error.

## [1.29.0] - 2026-10-23

**Upgrade impact** - After applying an update that changed formatted text, a
Text or XmlText may run a second, local transaction with origin nil that
deletes the format markers the remote content made redundant, as yjs does
(`cleanupYTextAfterTransaction`). Update handlers get one more update right
after the remote one, observers one more event and after-transaction
handlers one more call (also when the cleanup deletes nothing), and an
UndoManager tracking nil, the default, captures the change: within
`CaptureTimeout` it merges into the last step, and it clears the redo stack.
A text read only as an untyped root (a server's document, the temporary
documents of `MergeUpdates` and `DiffUpdate`) runs no cleanup, as in yjs.
XmlText observers now see the XmlText's text changes.

### Fixed

- **Concurrent formatting left duplicate markers that yjs removes.** When two
  peers formatted the same text, yjs deletes the redundant marker in a
  cleanup transaction after applying the other's update and sends that
  deletion on; ygo kept both markers, so its documents, and every update and
  diff it wrote afterwards, differed from yjs's. The cleanup now runs as in
  yjs: after the remote transaction's observers and after-transaction
  handlers, before its garbage collection (a deleted marker's content decides
  which cleanup a text gets), in the same lock hold, its update right after
  the remote one. Like yjs's, the full cleanup reaches only the markers
  before a text's first content; around other deleted content the
  contextless cleanup drops duplicate keys.
- **An XmlText's observer missed its text changes.** The event of a text
  change in an XmlText was built as an array event, which `Observe` on an
  XmlText (a `TextEvent` callback) dropped.

### Added

- `TransactionMut.Local`, yjs `transaction.local`: true for `WriteTxn`, false
  for the transactions that apply updates made elsewhere (`ApplyUpdate`,
  `ApplyUpdateV2` and their origin forms, the stored-update loaders, the
  client's server applies and local-store replay). It is independent of
  `Origin`.

### Documented

- A root that receives formatted text before anything reads it as text, and
  is then typed and appended to, can get its next insert where yjs would
  not: yjs's fresh YText inserts at a search marker, with only the
  attributes of the markers it passes from there, so text typed plain,
  formatted bold and then appended to is plain in yjs and bold in ygo. The
  divergence predates this release; it is pinned
  (`insert-into-root-typed-after-formatting`) and described in
  docs/tech-debt.md. Typing roots before applying updates avoids it.
- When one update holds a block that depends on a block of another client
  in it, ygo integrates the update's blocks in another order than yjs (an
  older divergence, docs/tech-debt.md), and the cleanup walks the
  deletions in that order. It can then miss a duplicate marker that yjs's
  cleanup drops; pinned as `cleanup-deletions-from-dependent-blocks`.

### Infrastructure

- 16 update-event scenarios for the cleanup, generated from yjs 13.6.33, and
  the `concurrent-formatting` pin removed: three peers, different keys, an
  inner gap the full cleanup does not reach, the contextless path, a
  deleted marker that calls for the full cleanup, both client orders of a
  mixed delete, deletions walked in the order the transaction made them,
  two texts, an untyped root (one that runs no cleanup, and one the cleanup
  of a typed text reaches), a root typed after the formatting arrived, an
  XmlText, undo with and without grouping, and a cleanup that clears the
  redo stack; 105 scenarios, 3 pinned. The fixture harness types a root the
  first time an op, a state check or an UndoManager reads it, as the
  generator's yjs documents do, and runs the text ops on an XmlText too.

## [1.28.0] - 2026-10-20

**Upgrade impact** - A client that falls behind its room is now closed, with
WebSocket code 1013 (try again later) if it still reads, and resyncs when it
reconnects; it used to slow every other client of the room. A client that
does not read at all is cut by its write deadline instead, without a close
code. A client falls behind when its send
queue holds `MaxSendQueue` messages of the room's traffic (default 4096) or
`MaxSendQueueBytes` bytes (default 16 MiB, or four times `ReadLimit` when
that is larger), or when a message has waited in it longer than
`WriteTimeout` (default 10s). Stateless broadcasts queued to it are dropped
with the rest and are not resent. `OnDisconnect` fires after the
connection's socket is closed, and the server now closes the socket of every
connection it releases.

### Fixed

- **One slow client slowed its whole room.** A broadcast wrote to each peer
  in turn, on the goroutine of the connection whose update it carried, and
  waited up to `WriteTimeout` for each. A client that read slowly but
  steadily never timed out and held back every edit, presence update and
  sync reply of its room; a client that stopped reading held the room for up
  to `WriteTimeout` per stall. The awareness sweep and the backplane
  re-broadcast waited the same way, the sweep for every room of the server.
  Each connection now has its own send queue and writer goroutine, and a
  broadcast only queues, so no client waits for another client's socket. A
  connection's own replies (the initial sync, SyncStep2, auth and ping
  replies) still wait until they are written, so a client that sends
  requests without reading stalls only itself. Measured with `yload` (one
  room of 10 clients, two writers sending 16 KiB 20 times a second, two
  interleaved runs per server, every delivery made): with one client that
  stopped reading, the other clients' p99 latency went from 9.8 s to 5-8 ms;
  with one client reading 100 KB/s, from 17.8-20.9 s to 2-4 ms, and that
  client is now closed with 1013; with no slow client it stayed at 2-10 ms.
- **A released connection's socket could stay open.** After an `OnConnect`
  or `ReadOnly` panic, or a client frame that coder/websocket refuses without
  closing the connection (an unmasked frame), the server returned without
  closing the socket, which stayed open until the client closed it.
- **The Go client sent other clients' changes back with its own.** With
  every local edit, `client` sent a diff from the state it had last sent,
  which included what other clients had changed since and the server had
  delivered to it. In a room with several writers each message grew with the
  others' edits, and past the server's `ReadLimit` (32 KiB by default) the
  server closed the client with 1009 and it reconnected in a loop. What the
  server delivers now counts as sent, as far as it continues what the server
  is known to have; content the client got from elsewhere still goes out. With the send queues the server
  delivers sooner, which made such messages more frequent: under the load
  measured above, the old client met 24-28 such closes per 20 s run against
  v1.27.0 and 358-367 against the new server; the fixed client met none.
- **A peer could hold a close the server started forever.** coder/websocket's
  `Close` reads the payload of a data frame the peer announces after the
  server's close frame with no deadline, so a peer that sent such a header
  and withheld the payload kept the closing goroutine, and the connection's
  slot behind it, waiting. The server now keeps the hijacked transport and
  cuts it when a close it started takes longer than 15 seconds.

### Added

- `Options.MaxSendQueue` and `Options.MaxSendQueueBytes`: how far behind its
  room a client may fall before it is closed. `MaxSendQueueBytes` is a
  backlog threshold checked before each message is queued, not a message
  size limit. A connection's own replies are not counted.
- `Stats.SlowClientsClosed`, and `QueuedMessages` and `QueuedBytes` per
  document in `Stats.Docs`.
- yserve: `-write-timeout`, `-max-send-queue` and `-max-send-queue-bytes`.
- yload: `-slow` and `-slowrate` (slow readers that consume a set number of
  bytes per second), `-payload` and `-grace`.

### Changed

- yload counts only deliveries through the server. It counted a writer's own
  inserts as deliveries of almost zero latency, which hid missing and late
  deliveries; a write now carries its writer's id, writing starts once every
  client is synced, and the report gives the deliveries expected, made and
  missing. A run with missing deliveries exits 1.

## [1.27.0] - 2026-10-20

**Upgrade impact** - A string with invalid UTF-8 given to the API is stored
with U+FFFD for each invalid byte: text, map keys and values, array values,
format attribute keys and values, embeds, XML element and attribute names
and values, root type names, and the strings the server and client send
(tokens, permission-denied and close reasons, stateless messages), a
hand-built relative position's type name and awareness states. A lookup by
a key with such bytes finds the fixed key. An embed or format value of any
type other than a plain value (string, number, bool, nil, `[]byte`, `[]any`,
`map[string]any`, all the way down) is marshaled once, when it is inserted,
and stored as that JSON, a `json.RawMessage`, which is what it reads back
as; two such values with the same JSON compare equal.

### Fixed

- **The Go API could write strings that no peer accepts.** A string with
  invalid UTF-8 passed to the API went into the document as it was, and the
  updates the document produced were refused by every JS client and, since
  v1.26.0, by ygo's own decoders. Each such byte now becomes U+FFFD at the
  call, before the string is part of an item. Replacing the bytes later,
  when encoding, cannot work: two fragments of one character inserted by
  one client merge into one item, and a repaired copy and a raw copy of an
  item never converge. ygo already counted each such byte as one UTF-16
  unit, as U+FFFD is, so indexes stay where they were. Fragments fixed in
  separate calls stay apart (`"\xc2"` then `"\xa2"` are two U+FFFD, not
  `"¢"`).
- **A value with its own `MarshalJSON` was marshaled again for every
  encoding.** An embed or format value that is not a plain value went
  through `encoding/json` each time the document was encoded, so a
  marshaler that returns different bytes on different calls gave one item
  different content in V1 and V2, or in a state and a diff, and replicas
  diverged. Such a value is marshaled once, at the call, and the item keeps
  that JSON.

### Documented

- A value passed to the API belongs to the document: mutating it after the
  call, or a value a read returns, or the `Branch` / `Item` internals, is not
  supported (package docs, README "Strings and values"). ygo copies a plain
  value only where a string in it needs fixing; values nested deeper than
  1000 levels are not checked below that depth.

### Infrastructure

- Reverse fixtures for documents built from strings with invalid UTF-8 (text,
  a root name, a format key and value, embeds including `json.RawMessage`,
  map keys and values, array values, XML names), validated by yjs in V1 and
  V2: 60 to 74, README totals 273 to 287. The generator records the fixed
  names and keys, so the fixtures come out the same under every Go release
  (`encoding/json` writes an invalid byte differently in Go 1.26 and 1.27).

## [1.26.0] - 2026-10-19

**Upgrade impact** - Decoding now rejects strings that are not valid UTF-8,
as lib0 does: `ApplyUpdate`, `ApplyUpdateV2`, `ValidateUpdate`,
`MergeUpdates`, `MergeUpdatesV2`, `EncodeStateVectorFromUpdate`,
`DiffUpdate`, `Awareness.Apply` and `DecodeRelativePosition` return an
error that wraps `ErrInvalidUTF8`. Over the network, a server closes the
connection of a peer that sends such an update or awareness message (for
instance an older ygo client whose application wrote such a string); a
client reports such a document update through `OnError` and drops such an
awareness message, as it drops other malformed ones. Bytes ygo itself stored load as before, unchanged:
`persist.LoadDoc`, `persist.LoadVersion`, `persist.MergeUpdates`, the SQLite
store's flush, a client's `LocalStore`, `OnLoadDocument` seeds and
`RestoreSnapshot`. A V2 update whose string column cuts a surrogate pair in
two is refused with `ErrSplitSurrogate`; it used to be misread.

### Fixed

- **One update with invalid UTF-8 kept every JS client from loading a
  document.** lib0 reads every string with a fatal UTF-8 decoder, so yjs
  throws on such an update; ygo accepted it, stored it and relayed it, and
  every JS client of the document failed to load it from then on. ygo now
  rejects it at every place bytes arrive: the server refuses the update
  before it reaches the document, the other clients, the store, `OnChange`
  or the backplane, and closes the sender's connection. A BOM, NUL and
  noncharacters are valid UTF-8 and pass, as in lib0.
- **A V2 string column that cut a surrogate pair was misread.** lib0
  concatenates a column's strings and slices them back by UTF-16 length, so
  two JS strings, one ending in a lone high surrogate and the next starting
  with a lone low one, travel as one valid character. ygo sliced by
  characters and gave the first string the whole character and the second
  nothing, an item of length 0. A Go string cannot hold a lone surrogate,
  and replacing the halves would change keys and names that yjs keeps apart,
  so ygo refuses such an update. The V1 encoding of the same document, in
  which JS writes each lone surrogate as U+FFFD, applies.

- **A connection the server closed with a long error was dropped without a
  close frame.** A WebSocket close reason is at most 123 bytes; the server put
  the whole error text in it, `Close` failed on a longer one, and the peer saw
  EOF instead of the close code (1011 for a refused update). The reason is
  now cut to 123 bytes at a character boundary.

### Added

- `ErrInvalidUTF8` and `ErrSplitSurrogate`, for `errors.Is`.

### Infrastructure

- Fixtures for invalid UTF-8, generated from yjs 13.6.33, lib0 0.2.119 and
  y-protocols 1.0.7 (`gen-invalid-utf8.mjs`, 147 cases): eleven places a
  string sits in an update (root name, map key, text, format key and value,
  embed, Any string and object key, XML element and attribute name,
  subdocument GUID) in V1 and V2, awareness state and relative position,
  each with five kinds of invalid bytes; the unpatched bytes as positive
  controls; the split surrogate pair and a whole emoji in V2. ygo rejects
  what yjs rejects and accepts what yjs accepts, except the split pair.

## [1.25.0] - 2026-10-14

**Upgrade impact** - Text inserts now place and format text as yjs
`insertText` does. `Insert` takes the formatting in effect at the index:
text typed at the end of a bold run is bold, text typed at its start is not,
the reverse of before. `InsertWithAttributes` inserts exactly the attributes
given: formatting in effect that the call does not name is closed around the
text, and a non-nil empty `Attrs` inserts with no attributes, where it used to
act like `Insert`. `InsertEmbed` inserts the embed without attributes and a
string value as text. A delta insert without `Attributes` carries no
formatting, and a retain past the end of the text appends newlines. `ToDelta`
ends an op at every format marker, so two adjacent ops can carry the same
attributes. Number attribute values compare by value across Go types.

### Fixed

- **Text inserted at a format boundary landed on the wrong side of the
  marker.** `Insert` stepped over every format marker after the index, so text
  typed at the end of a bold run was plain and text typed at its start was
  bold; yjs does the opposite. `Insert` now goes in after the content before
  the index, past tombstones and markers that set a value already in effect,
  and before the first marker that changes one (yjs `findPosition` and
  `minimizeAttributeChanges`). In a text that has had a format marker, the
  position comes from a walk from the start, as in yjs, which uses no search
  markers on such a text; a cached position can point past a format marker.
- **`InsertWithAttributes` kept inherited attributes.** Inserting
  `{italic: true}` inside bold text gave bold italic text; yjs gives italic.
  Every attribute in effect that the call does not name is now cleared for the
  inserted text and restored after it (yjs `insertText`), and an empty non-nil
  map clears all of them, as yjs `{}` does.
- **`InsertEmbed` inherited the formatting at the index.** yjs
  `insertEmbed(index, embed)` passes `{}` for the attributes, so the embed
  goes in unformatted. A string passed to `InsertEmbed` is now inserted as
  text, as yjs classifies a string.
- **`ApplyDelta` resolved each op by index.** yjs carries one cursor through a
  delta, so an op continues after the markers the previous insert wrote and
  after a delete's gap cleanup. `ApplyDelta` now does the same: an insert runs
  `insertText` with its attributes or none, a retain `formatText`, a delete a
  port of `deleteText`, whose gap cleanup also corrects the cursor's
  attributes. A retain that runs past the end appends `'\n'` for each missing
  unit, as yjs does (up to `math.MaxInt32` units; a longer one fails before
  the op writes anything); it used to fail with attributes and do nothing
  without. A delete past the end deletes what is there.
- **`ToDelta` merged runs that yjs keeps apart.** yjs `toDelta` ends an op at
  every live format marker, also one that changes nothing; `ToDelta` merged
  adjacent strings with equal attributes. An attribute named `ychange`, which
  yjs `toDelta` reserves for snapshot diffs and drops at the next string
  without snapshots, is now dropped too.
- **Attribute keys were written in ascending string order.** yjs walks an
  attributes object in JavaScript property order, which puts integer-like keys
  first, by value: the markers for `{"10": true, "2": true}` were written `10`,
  `2` and are now written `2`, `10`, in `Format` too. The inherited keys an
  insert clears come after the caller's other keys, in the order they took
  effect; an integer-like key comes first in either group.
- **Number attribute values compared by Go type.** `int(1)`, `int64(1)` (a
  lib0 integer) and `float64(1)` (a JSON number) were different values, so
  inserting `{level: 1}` next to text a peer formatted with `level: 1` wrote
  two markers that yjs does not write. Numbers now compare by value. NaN is
  not equal to itself, as in JavaScript, so text inserted where a NaN
  attribute is in effect gets the two markers yjs writes for it.

### Added

- `Text.InsertEmbedWithAttributes(txn, idx, value, attrs)`, yjs
  `insertEmbed(index, embed, attributes)`.
- Benchmarks for typing into formatted text (`BenchmarkRichText_TypePlain`,
  `BenchmarkRichText_TypeWithAttributes`).

### Infrastructure

- The rich-text fixtures (55 scenarios, 20 new) have no pinned divergence left
  and count in the README totals: 218 to 273. The update-event fixtures gain
  11 rich-text scenarios (87), compared byte for byte, including deltas,
  attributed embeds and integer-like attribute keys.

## [1.24.0] - 2026-10-12

**Upgrade impact** - Deleting a nested shared type now deletes everything
inside it in the same transaction, as yjs does: the transaction's update
carries those deletions, an UndoManager can undo it, and the deleted types
report no events of their own. `OnSubdocs` fires at the end of the commit,
after garbage collection and the update handlers, where it used to fire among
the after-transaction handlers. `Array.Push` appends after the last item of the
array's list, a deleted one included, as yjs `push` does. `MergeUpdates` keeps
the content of deleted items, so its output can be larger.

### Fixed

- **Deleting a nested shared type could not be undone.** Delete a nested map
  that holds keys and undo: yjs brings the map back with its keys, ygo restored
  nothing. Deleting a type now deletes the items inside it, as yjs
  `ContentType.delete` does, and undo restores the type as a new copy with its
  content restored into it, at any depth, also when the parent came from
  another client. A subdocument reference inside it is still not restored, as
  before on its own; yjs restores a new reference with the same GUID. The rest
  of yjs's model for nested types came with it:
  - A manager records a transaction only when a type in its scope that still
    exists changed (yjs `changedParentTypes`). A manager scoped to a nested
    type used to record that type's deletion through its parent and drop its
    redo history; yjs records nothing.
  - What a manager keeps from garbage collection keeps its ancestors too, so a
    tracked delete inside a type followed by an untracked delete of the type no
    longer collects the subtree; and steps dropped by `Clear` or by a fresh
    edit release what they kept, which nothing did before, exactly their own
    clocks, cutting a tombstone merged with another step's. A fresh edit
    releases before it keeps its own deletions, as yjs does, so a parent both
    steps keep stays kept. `Clear` releases before the next transaction body,
    handler or GC can keep or collect an item, and keeps the remaining steps
    again after releasing, so a step captured after `Clear`, or while it ran on
    another goroutine, or another manager's undo after it, keeps what it needs,
    a shared parent included.
  - A restored item goes into its parent's live copy even when that copy was
    deleted again, and the step then counts, as in yjs; the manager no longer
    goes on to undo the step before it. Undoing a deletion counts too when the
    restored copy has been garbage-collected since, as in yjs.
  - Undo checks the scope on the restored copy it would delete, so a manager no
    longer deletes content that another manager restored outside its scope.
  - Within a step, restoring comes before deleting, children before parents,
    and restoring walks the clients in the order they first deleted in the
    captured transactions, deletions outside the manager's scope included, as
    yjs walks the delete set it keeps. Walking clients by ID could restore an
    older value over a concurrent write the undo had to leave alone. What a
    step inserted is collected client by client in the order the clients joined
    the document, per transaction, and across grouped transactions in the first
    one's order followed by clients new in later ones, as yjs merges its
    insertion sets.
  - An applied update integrates its own blocks first, clients from the highest
    ID down, then applies its delete set client by client in the order it
    writes them, then what waits in the pending queue, the order of yjs
    `readUpdateV2`, so a tracked remote update's deletions, and the order map
    keys are first set, follow yjs too.
  - Deleting a map deletes its keys in the order each was first set, as yjs
    walks `_map`, and so does `Map.Clear`, which went by Go's random map order.
    The order decides which key undo restores first, and the clocks the
    restored items get.
  - A collected type drops its references to its old items, as yjs
    `ContentType.gc` does: a wrapper still held reads empty.

- **An edit right after an undo joined the step before the undo**, so the next
  undo reverted both. An undo now ends the capture group, as yjs
  `stopCapturing` does.

- **`Undo` and `Redo` took a step off the stack before they had the document
  lock.** A commit on another goroutine meanwhile counted as the undo's own
  step (a later `Redo` then deleted that edit) or joined the step below the one
  undone. They now take their steps inside the transaction that replays them,
  all in one as yjs `popStackItem` does, so such a commit lands wholly before
  the undo or wholly after it.

- **A map key's winner could be lost when its item was merged or split.** The
  commit-time merge that folds a key's winner into the item to its left left
  the map pointing at the absorbed item, so a later write on the key resolved
  against an item no longer in the store and the replicas diverged for good; a
  split of the winner left the map on the left piece, so the next local `Set`
  lost to the key's history and was deleted at once. The map now follows the
  merge and the split, as yjs `tryToMergeWithLefts` and `splitItem` do.

- **The commit merged blocks in another order than yjs.** It merged this
  transaction's new blocks before the after-transaction handlers and GC, and
  never merged back the pieces of the items it split. It now collects first,
  then merges the new blocks, then the split pieces (yjs `_mergeStructs`).
  Before, a deleted item could merge into a kept neighbour and keep its content
  for good, and the pieces of a split item stayed apart, so the state and
  update bytes differed from yjs after a remote insert inside an item, and an
  undo that cut a merged tombstone made a later undo restore it as two copies.

- **A deleted item that a later integration in the same transaction split kept
  its content and was missing from the observer delta.** A block waiting in the
  pending queue split a tombstone the same update had just made, and the piece
  it cut off did not count as deleted: GC kept its content, and a text delta
  left its deletion out. A transaction's deletions now count by clock range, as
  yjs tests its delete set.

- **Undo restored a run of kept tombstones as several structs, and undoing an
  insertion could delete less than yjs.** Items an UndoManager keeps did not
  merge, so text typed right after a restored copy stayed apart from it, and
  undoing the original insertion left that text. Kept items now merge as yjs
  `mergeWith` merges them, and undo cuts the items it restores at the step's
  range ends.

- **After an undo or an applied update deleted array elements, the next insert
  by index could land in the wrong place**: the search markers kept the old
  indices. They are reset after every applied update and every undo or redo
  step, as yjs resets them. An insert by index where a marker sits now goes
  right after the previous live element, ahead of the tombstones before the
  marker, as yjs puts it; it went after them.

- **`Array.Push` put the new element before trailing tombstones.** yjs appends
  after the last item of the list, deleted or not, so undoing the deletion of
  the last element brings it back before the pushed one; ygo brought it back
  after.

- **A V1 delete set that listed a client twice lost the first entry's ranges**,
  in `ApplyUpdate`, `MergeUpdates` and snapshots; both now apply, as in yjs. An
  entry with no ranges no longer leaves an empty client behind (yjs skips it),
  so such a snapshot re-encodes and compares as yjs's.

- **`MergeUpdates` dropped the content of deleted items**: it merged through a
  document with GC on. yjs `mergeUpdates` keeps it, and a receiver with GC off
  (version history, snapshots) needs it. The same applies to `MergeUpdatesV2`
  and the persistence compaction.

- **`OnSubdocs` listed the subdocuments an update added in random order** (Go
  map order). They come by client, highest first, the order an update
  integrates them in when nothing waits in the queue, as in yjs.

### Changed

- **`OnSubdocs` fires at the end of the commit**, after garbage collection and
  the `OnUpdate` / `OnUpdateV2` handlers, where yjs emits `subdocs`. It used to
  fire among the after-transaction handlers, before GC and before the update
  handlers.

- **The commit lifecycle follows yjs `cleanupTransactions`**: observers,
  after-transaction handlers, GC, then merging the new blocks and the split
  pieces, then the update and subdocument handlers. An after-transaction
  handler now sees the transaction's blocks before they merge.

### Infrastructure

- Update-event fixtures grew from 34 to 76 scenarios, 43 of them with an
  UndoManager, nested types above all, recording each undo / redo result, each
  manager's stack state and every document's content after every step, with
  several managers and origins, a parent from one client holding keys from
  another, an XML element, restore order around concurrent writes, tracked
  remote updates, an update arriving while the pending queue waits for it,
  `Clear` before a capture, and array inserts after an undo or a remote delete.
  Their pinned divergences went from 5 to 2: four resolved (the three about
  deleting nested types, and the kept-tombstone merge), and one new, the order
  in which an update integrates a block that depends on another client's block
  in the same update (yjs follows the dependency at once, ygo in the next
  pass), which can change the clocks undo gives restored items. The observer
  fixtures have no pinned divergence left, so they now count in the README
  totals (199 to 218).

## [1.23.0] - 2026-10-08

**Upgrade impact** - ygo now needs Go 1.26. modernc.org/sqlite 1.60, which
the SQLite store uses, requires it, and Go 1.25 left upstream support when
Go 1.27 shipped. On Go 1.25, stay on ygo 1.22.x. `XmlElement.ToString` no
longer self-closes an empty element, and it lower-cases the tag.

### Changed

- **Go 1.26 or newer is required**, and `modernc.org/sqlite` moves from 1.59.0
  to 1.60.1 (libc v1.75.7 to v1.77.1, the version sqlite's own go.mod pins, as
  upstream requires of downstream modules). The change that matters for ygo's
  SQLite store, which runs in WAL mode: a fault while reading the
  memory-mapped `-shm` file now fails the statement with a disk I/O error
  instead of crashing the process. The nested NATS and Matrix modules move to
  Go 1.26 with it. The CI matrix is Go 1.26 and the current stable release.

- **`XmlElement.ToString` writes an empty element with a closing tag, and the
  tag in lower case**, as yjs `YXmlElement.toString` does: `<br
  class="clearfix"></br>`, not `<br class="clearfix"/>`. The XML fixtures had
  been generated with a renderer written to mirror ygo's output; they now use
  yjs's own `toString`.

### Infrastructure

- Fixtures are generated from lib0 0.2.119. It adds bounds checks to the JS
  decoder (`readFromDataView`, base64 decoding); ygo's decoders already
  reject out-of-range reads. Every generator produced the same bytes; only
  the recorded generator name in `testdata/lib0.json` changed.

## [1.22.0] - 2026-10-01

**Upgrade impact** - `EncodeDiff`, `EncodeDiffV2` and `DiffUpdate` produce
smaller, different bytes when the peer already has part of a block: the bytes
yjs produces. A diff no longer carries the earlier part of that block, so a
receiver that missed an earlier update holds the later one pending until the
missing update arrives or it syncs against its state vector, as with yjs;
before, the re-sent block filled the gap by accident. An application that
applies peers' updates with plain `ApplyUpdate` and uses an UndoManager should
apply them with `ApplyUpdateWithOrigin`, since plain apply commits with no
origin and the default manager captures that, as in yjs. A non-integral
`float64` that a float32 holds exactly is now written as a float32, and -2^31
decodes as a `float64`. With GC off, deleted pieces of a block merge, so such
documents encode to different bytes. `Undo` and `Redo` return true only when a
step changed the document, and undo no longer restores a map value over a later
untracked write.

### Added

- **`Doc.OnUpdate` / `Doc.OnUpdateV2`: one update per transaction**, the yjs
  `doc.on('update')` / `doc.on('updateV2')` events, byte for byte outside the
  cases listed at the end of this section. After every write transaction that
  changed the document (local edits, applied updates, undo steps) the handler
  receives the update holding exactly that transaction's changes, and the
  transaction's origin: the structs it created, each client's first block cut at
  the clock the transaction started from, and the delete set of what it deleted.
  A transaction that changes nothing emits nothing. Handlers run at the end of
  the commit, after observers and garbage collection, with the document lock
  held, so they receive updates in commit order; a handler may unsubscribe
  itself. An append costs about 20 bytes with a 32-bit client ID, however long
  the history. Until now the only incremental update was `EncodeDiff` against a
  saved state vector, which re-sent the whole boundary block (see Changed).

- **`ApplyUpdateWithOrigin` / `ApplyUpdateV2WithOrigin`**: apply an update with
  an origin that observers, update handlers and the UndoManager see, the third
  argument of yjs `Y.applyUpdate`. A sync provider's echo guard keys on it.

- **`UndoManager.AddTrackedOrigin` / `RemoveTrackedOrigin`**, as in yjs.

- **gomobile: origins and per-transaction updates.** `Doc.WithOrigin(origin)`
  returns a handle on the same document whose edits, and those of every shared
  type taken from it, carry the origin; an `UndoManager` created from it tracks
  that origin, so a collaborator's update applied with
  `Doc.ApplyUpdateWithOrigin(bytes, "remote")` stays out of the user's undo.
  The gomobile `UndoManager` gains `AddTrackedOrigin` / `RemoveTrackedOrigin`
  (strings, `""` for no origin), and `Doc.ObserveUpdates(listener)` delivers
  each transaction's V1 update with its origin to an app with its own
  transport. The origin belongs to the handle, so two callers using different
  handles cannot mislabel each other's edits.

- **V2 subdocuments.** The V2 codec reads and writes `ContentDoc` (GUID and
  options), byte-identical to yjs. Encoding one panicked before, and with an
  `OnUpdateV2` handler registered it would have panicked inside the commit.
  Subdocument options are now written in the order yjs writes them (`gc`,
  `autoLoad`, `meta`), in V1 too, where the sorted keys put `autoLoad` first.

Three cases of the update events still differ from yjs, each pinned by
fixtures with the exact bytes ygo emits: deleting a nested type lists only the
type's own item in the delete set, where yjs also lists every item inside it;
after a remote update that duplicates a format yjs emits a second, cleanup
update that ygo does not; and undo restores a run of kept tombstones as several
structs where yjs restores one. The update events and the diffs also inherit
the Any codec's known differences: an object with more than one key is written
with its keys sorted, where yjs keeps their insertion order, and a whole-number
`float64` (or -0) stays a float64, where lib0 writes a varint.

### Changed

- **`EncodeDiff`, `EncodeDiffV2` and `DiffUpdate` cut each client's first block
  at the remote's clock**, as yjs `writeStructs` does, and are now
  byte-identical to `Y.encodeStateAsUpdate(doc, sv)` / V2 for state vectors that
  end inside a block, when nothing is pending (yjs also appends updates its
  pending buffer holds, and ygo does not) and the Any values involved are
  written as lib0 writes them (see the end of Added). They used to send that
  block whole, and because commit-time squash merges a writer's appends into one
  block, every diff carried the writer's whole history: a third-party evaluation
  measured 27 bytes growing to 1720 over 200 appends, and chose the other Go
  port for it. Receivers already discarded the overlap. What changes besides the
  size: a receiver that missed an earlier update used to find its part of the
  block inside the next diff; now, as with yjs, the next diff waits in the
  pending buffer until the missing update arrives or a state-vector sync fills
  the gap.

- **Numbers in Any content are classified as lib0 `writeAny` classifies them.**
  A non-integral `float64` that a float32 holds exactly (0.5, 2.5, ±Inf) is
  written as a float32, as yjs writes it, and an integer outside ±(2^31-1),
  -2^31 included, as a float32 when one holds it, else a float64. Decoded types
  do not change (both float tags decode to `float64`), except for -2^31, which
  now decodes as a `float64` like every other integer beyond 31 bits. An
  integral `float64` such as 3.0 is still written as a float64 so that it
  decodes back as one, where lib0 writes the same number as a varint.

### Fixed

- **A peer's write into a nested type another peer had deleted blocked that
  peer for good.** The write could not integrate, its parent having been
  garbage-collected, so it stayed in the pending buffer, and every later update
  from the same client queued behind it: the documents never converged again.
  yjs integrates such a write as a garbage-collected run, and ygo now does too,
  also for an item whose left or right neighbour was collected.

- **A collected run whose start the receiver already had was dropped whole**,
  so the receiver's clock for that client stayed behind and its next updates
  waited forever. The unknown tail now integrates, as in yjs. Diffs no longer
  produce such a run, since they start at the receiver's clock, but a full
  state can.

- **Content that arrived already deleted was left out of the transaction's
  delete set** (a TODO in `Integrate`). It is now recorded, as yjs
  `ContentDeleted.integrate` records it, so the update of a transaction that
  applies a peer's state carries it and garbage collection merges it.

- **Applying an old update again fragmented tombstones.** Its delete set cut
  items that were already deleted at its boundaries, and nothing merged the
  pieces back, so the store and every later encoding differed from yjs.
  Deleted items are now skipped whole, as yjs `readAndApplyDeleteSet` skips
  them.

- **With garbage collection off, the pieces of a block deleted in separate
  steps stayed apart.** yjs merges deleted runs with or without GC; ygo now
  does too.

- **`UndoManager.Close` could deadlock against a commit on another
  goroutine.** Close unsubscribed, which takes the document lock, while holding
  the manager's lock, and a commit takes them in the other order. A mobile app
  closing a manager on the UI thread while the sync client applied an update
  could hit it.

- **An origin that cannot be a map key**, a slice or a struct holding one,
  panicked the commit when an UndoManager checked it, with the document still
  locked. Such an origin is now never tracked, and `AddTrackedOrigin` rejects
  one.

- **Closing an UndoManager, or unsubscribing any handler, from inside a
  handler that a commit runs deadlocked**: the unsubscribe took the document
  lock the commit holds. Handler lists now have a lock of their own.

- **The README said updates applied with `ApplyUpdate` are not captured by the
  UndoManager. They are**: plain `ApplyUpdate` commits with no origin, which the
  default manager tracks, exactly as in yjs. The docs now say so and point to
  `ApplyUpdateWithOrigin`.

- **Undo of an insertion could delete text written before the UndoManager
  existed.** Write "a", create the manager, append "b" in one step (commit-time
  squash merges it into "ab") and delete both in the next. Undoing both steps
  left an empty text where yjs gives back "a": undoing the append followed the
  restored copy of the merged item and deleted all of it. The insertion half of
  undo is now the yjs `popStackItem` algorithm: each inserted item is cut at the
  captured range, an item that was resurrected earlier is followed through the
  redo chain from its start, and the live copy is cut there and deleted to its
  end. Splitting a redone item keeps the redo link on both halves, as yjs
  `splitItem` does. Where yjs keeps or removes untracked text that ended up
  inside such a copy, ygo now does the same; both cases are fixtures.

- **With garbage collection off, undo could resurrect a deletion older than the
  manager.** A step that inserted and deleted text next to an older deletion
  recorded the extent of the merged tombstone, so undo brought the older text
  back too ("a" where yjs gives ""). Each delete now records its exact range
  when it happens; commit-time squash runs before the UndoManager sees the
  transaction and can no longer widen it.

- **Undo stopped at a step that no longer changed anything.** If another edit
  had already removed what a step inserted, `Undo` consumed that step, did
  nothing and returned true. It now drops such a step and goes on to the next
  one, as yjs `popStackItem` does, and returns true only when a step changed the
  document; `Redo` does the same.

- **Undo restored a map value over a later write it did not make.** Set a key,
  change it in a tracked step, then have an untracked write (a remote update,
  say) set it again: undo put the original value back over the untracked one.
  yjs refuses to restore across a write the undo does not account for, and ygo
  now does too.

- **Text editing got 2.3 times slower in 1.20.1.** The real-world editing trace
  in BENCHMARKS.md (259,778 edits) took 47 s instead of 20 s, interleaved runs
  of 1.20.0 and 1.20.1 on one machine. The cause is one line in the text
  position lookup that 1.20.1 changed to read the item's length field instead of
  its content's length. Both give the same number for every item in the trace,
  checked, and the loop runs the same number of iterations, counted; the
  slowdown is below the language and was not pinned down. The content's length
  is back and the trace takes 20 s again.

- **`Delete` left format markers that no longer marked anything.** Deleting a
  formatted run, or across a format boundary, left its opening and closing
  markers next to each other with no content between them, so a later insert at
  that spot was split by markers that changed nothing, and events reported it in
  pieces. `Delete` now removes them afterwards, as yjs `deleteText` does with
  `cleanupFormattingGap`: a marker another marker in the same run overrides, or
  one that sets the value already in effect. The run starts right after the last
  content before the deletion, also when the position came from the lookup
  cache. This resolves the two `Delete` cases pinned in the rich-text fixtures
  since 1.20.1. Values compare as everywhere else in ygo, so an `int` 1 and a
  `float64` 1 still count as different values where JS would call them equal.

### Infrastructure

- CI sends coverage to Coveralls (badge in the README). It counts every library
  package from every test binary (`-coverpkg`), because much of `internal/...`
  is exercised through the public API tests in the root package; commands,
  examples and benchmarks are left out. The first upload: Go reports 86.6% of
  statements on the stable leg, and Coveralls, which counts lines, shows 82.3%.

- Rich-text fixtures grew from 28 to 35 with the delete cases above; the pinned
  divergences went from 10 to 8, all of them about inserting into formatted
  text.

- Undo fixtures grew from 16 to 27: every bug above in its yjs form, redo after
  them, the same append and delete inside one capture window, the older deletion
  on either side, and cases where untracked edits change what an undone step
  covers.

- New fixtures for per-transaction updates, 34 scenarios from yjs 13.6.33: every
  `update` / `updateV2` event, and `encodeStateAsUpdate` / V2 against every
  state vector on a grid over each scenario's clocks, inside surrogate pairs and
  collected runs included, run forward and backward with a check that encoding
  leaves the document unchanged. Five are pinned divergences: deleting a nested
  type (three; yjs deletes its contents in the same transaction and ygo does
  not, which also means such a deletion cannot be undone yet), the missing
  rich-text cleanup transaction after concurrent formatting, and undo restoring
  kept tombstones as separate structs. Like the rich-text and observer
  fixtures, the set stays out of the README totals while it has pins.

## [1.21.0] - 2026-09-28

**Upgrade impact** - Observers now fire the way yjs fires them, so an
application that counts callbacks or relies on their order sees a change. A deep
observer is called once per transaction with every event under it, instead of
once per event. A nested type created in a transaction, or deleted in it, no
longer gets events of its own; its parent's event reports it, as in yjs.
Observers of different types fire in the order the types were first changed,
where they used to follow Go map order and could change from run to run.

### Fixed

- **Observers were called differently from yjs.** `ObserveDeep` promised "the
  list of events" of a transaction but called its callback once per event, so
  three sibling maps changed together meant three calls where yjs makes one.
  Writing into a nested map created in the same transaction produced an extra
  event for it, a nested map written and then deleted in one transaction still
  called its own observers, and observer order across types followed Go map
  iteration. Dispatch is now a port of yjs `cleanupTransactions`: types are
  recorded as yjs `addChangedTypeToTransaction` records them, shallow observers
  run in first-change order, and each deep observer runs once with its events
  sorted by path length. Each observing ancestor gets its own copy of an event,
  so a callback that keeps an event keeps the path it was given; yjs shares one
  event object between ancestors (the cause of yjs #768, fixed in 13.6.33).
  Registering or removing an observer on a type from inside one of that type's
  own callbacks still differs: yjs calls a listener added during the delivery in
  the same delivery and still calls one removed during it, and ygo does neither.

### Documented

- `NewMap`, `NewArray`, `NewText` and `NewXmlFragment` block forever when called
  inside an open transaction on the same document: they take the document lock,
  which the transaction holds. yjs allows `getMap` inside `transact`; the
  documentation now says this port does not.

### Infrastructure

- Observer fixtures. 19 scenarios run the same edits in yjs 13.6.33 and in ygo,
  locally and as updates from a peer, and compare the call log of shallow
  observers, deep observers with their event paths, and afterTransaction. One
  still diverges and is pinned: deleting a nested map does not delete the maps
  inside it, so a change to a grandchild in the same transaction still reports.
  The yjs test for #768 is one of the scenarios.

- Fixtures are generated from yjs 13.6.33 and lib0 0.2.118 (were 13.6.32 and
  0.2.117). Every fixture regenerated byte for byte; only the recorded generator
  name changed. The yjs release has one change, to when `currentTarget` and
  `path` are set on deep observer events (yjs #768); the lib0 release adds a
  bounds check to `readUint8Array` that ygo's decoder already made.

## [1.20.1] - 2026-09-20

**Upgrade impact** - Undo, `Format`, `Delete` and `ApplyDelta` now match yjs in
cases where they did not, so an application can see different results than on
1.20.0. Undoing a step that inserted text and deleted part of it no longer
brings the deleted part back, and undo or redo of formatted text no longer adds
phantom length. `Format` over a range that already carries the attribute now
formats the whole range. `Delete` removes embeds in its range instead of
skipping them, and positions after an embed count it. Documents already written
keep what they hold; only new calls behave differently.

### Fixed

- **Undo brought back text deleted in the same step.** Typing "abc" and deleting
  the "b" within one step, then undoing, left "b" in the document, where yjs
  leaves nothing. Undo resurrected every deletion of the step, including items
  the same step had inserted; those are now skipped, as yjs `popStackItem` does.
  Three new undo fixtures captured from yjs 13.6.32 cover it, in one transaction
  and across a capture window.

- **Undo and redo of formatted text inflated its length.** Redo marked every
  restored item as countable content, so a restored format marker added one to
  `Text.Length` and shifted every index after it: `InsertWithAttributes("abc",
  bold)`, undo, redo gave a length of 5. Whether a restored item counts now
  follows its content, as in yjs.

- **`Format` gave wrong results over existing formatting.** It wrote one opening
  and one closing marker and never touched markers inside the range. `Format(0,
  6, {bold: false})` over text with a bold run inside left that run bold and
  dropped the attribute after it, and a range starting inside a run with the
  same value was ignored. `Format` is now a port of yjs `formatText`: markers
  for the requested keys inside the range are removed, and the values in effect
  after the range are restored. A range whose end overflows uint64 is rejected
  instead of wrapping around.

- **Embeds were invisible to text positions.** The position lookup counted
  strings only, so an insert right after an embed landed one unit too far, and
  `Delete` skipped embeds in its range. Both now count embeds and nested types
  as one unit, the same count `Length` and the search markers use.

- **`ApplyDelta` dropped the attributes of an embed**, and text events reported
  an inserted embed without its value. Both are fixed.

- **The same formatting edit could encode to different bytes from run to run.**
  Each attribute that changes the formatting becomes its own format marker, in
  `InsertWithAttributes`, `Format` and `ApplyDelta` alike, and the markers were
  emitted in Go map order, which is randomised. With two or more such attributes
  the same edit could come out in a different order on another run. The text and
  its formatting were the same and yjs reads either order, but anything that
  compares or hashes update bytes could see a different update. The
  cross-language fixture check, which regenerates the Go-encoded fixtures and
  diffs them, went red on the v1.20.0 release commit: 12 of 20 local
  regenerations of that tree differed from the committed files. Markers are now
  emitted in ascending key order, opening and closing alike, and 20 of 20
  regenerations match. yjs follows the attribute object's own property order,
  which a Go map does not carry, so the bytes match yjs only when the JS object
  lists the keys that produce markers in that same ascending order.

### Infrastructure

- Rich-text behaviour fixtures. 28 scenarios run the same insert, embed, format,
  delete and applyDelta calls in yjs 13.6.32 and in ygo, and compare the final
  delta, string and length plus the delta of every event. Ten still diverge:
  inserting into formatted text inherits attributes differently, and `Delete`
  leaves format markers that no longer mark anything. The test pins the exact
  difference each of them shows today and fails when one starts to match, when
  it diverges in any other way, or when a call errors, so the list can only
  shrink. They stay out of the README totals until it is empty. Undo fixtures
  grew from 7 to 16.

## [1.20.0] - 2026-09-17

**Upgrade impact** - V2 updates carrying formatted text or embeds are now
encoded the way yjs encodes them, which is not the way ygo encoded them before.
If you called `EncodeStateAsUpdateV2`, `EncodeDiffV2` or `MergeUpdatesV2` on a
document with formatting or embeds AND stored the bytes, do not feed those
stored bytes to this release: they carry the old, non-yjs layout, and they may
be rejected OR silently decoded into different content - a JSON length prefix
can happen to be a valid Any tag. Re-encode them with the previous release first
(apply with `ApplyUpdateV2` on 1.19.x, then `EncodeStateAsUpdate` to V1). Nothing else is affected: V1 is unchanged, V2
without formatting or embeds is byte-identical to before, and ygo's own server,
client, persistence and mobile SDK only ever write V1 - checked by searching
every caller of the V2 encoders.

### Fixed

- **V2 rich text was unreadable in both directions.** Format values and embeds
  travel through the JSON content codec, which yjs writes as a JSON string in
  V1 and as a lib0 Any in V2 (`UpdateEncoderV2.writeJSON` calls `writeAny`).
  ygo used the V1 layout inside V2, on the stated assumption that V2 "doesn't
  column-encode JSON payloads either" - true, and beside the point. It
  round-tripped with itself and with no one else: measured against yjs
  13.6.32, a bold insert, a format of an existing range and an embed each made
  `Y.applyUpdateV2` throw, and the same content encoded by yjs failed to
  decode here with `lib0: truncated input`.

  V2 now reads and writes the Any layout. Two kinds of value reach the
  encoder and they are handled differently. Values that are already an Any
  tree - everything decoded from a peer - are written as they stand, so what
  JSON cannot carry survives a relay: a yjs embed `{n: Infinity, keep: 1}` and
  a `Uint8Array` come back out intact (a first draft routed everything through
  JSON and turned the former into a bare `null`). Everything else - structs,
  typed maps, custom `MarshalJSON` - goes through `encoding/json` first, as V1
  always has, because the Any encoder panics on those types; a custom
  marshaler emitting a literal JSON cannot read back, such as `1e1000`,
  degrades to `null` there, and so does a value that refers back to itself.
  A nil map, slice or byte slice is `null` too - which in a format attribute
  means "remove it" - exactly as V1 has always sent it, so the same `Format`
  call leaves V1 and V2 receivers with the same document.

  Numbers are classified the way lib0 `writeAny` classifies a JS number, and
  the output is byte-identical to yjs for integers, the int31 boundaries,
  float32-exact and float64-only values, large integers, strings, booleans,
  null and binary. The exceptions are inherited from the shared Any codec
  rather than introduced here: an object with more than one key may differ in
  key order, because the Any encoder sorts keys; a negative zero supplied
  locally is kept as a float64 so it keeps its sign, but one arriving from yjs
  as a signed varint has already lost it in the decoder; and a JS `undefined`
  decodes as `null`. Decoded attributes come back as the same Go types V1
  yields (numbers as `float64`), so `attrs["header"].(float64)` does not work
  on a V1 document and panic on the identical V2 one; a BigInt from yjs
  therefore arrives as a float64, and loses precision beyond 2^53.

  Found while reviewing an unrelated change; nothing in the suite could
  have caught it, because no cross-language fixture in either format
  carried a single attribute. Now four rich-text scenarios in each of V1 and V2
  run in both directions, and both sides compare the delta rather than the
  flat string, which cannot see formatting. Before the fix the four V2
  scenarios failed in both directions, and V1's passed; with the codec
  reverted to the previous layout the V2 ones fail again.

- **An object- or array-valued text attribute crashed the process.**
  Attribute values were compared with a bare Go `==`, which panics at runtime
  when both are maps or slices. Reformatting a range that carried such an
  attribute, reading `ToDelta` across two such runs, or building an observer
  event for them all panicked. The observer path runs on updates from peers, so
  wherever a text observer was registered - the mobile SDK's `ObserveChanges`,
  for one - any peer sending that formatting could crash the process; verified
  with a receiver that only applied a remote update.

  Values are now compared the way yjs compares them (`equalAttrs` -> lib0
  `equalFlat`), and every rule is pinned against yjs 13.6.32 output, because
  this comparison decides whether format markers are emitted at all: the same
  container reused for both values is equal even when it holds a NaN; two
  objects or two arrays are equal when their entries are strictly equal, one
  level deep, so nested containers compare by identity; an array equals an
  object with the same numeric keys, and `[]` equals `{}`. Getting identity
  right in Go took care: every empty slice shares one runtime address, so two
  separately decoded empty arrays would otherwise count as one object and merge
  runs yjs keeps apart. Scalar values compare exactly as before, including
  `float64(1)` against `int(1)`, which JS would call equal.

### Infrastructure

- CI tests the current Go release again. Go 1.27 had shipped while the test
  matrix still read `["1.25", "1.26"]` under a comment calling that pair the
  two releases upstream supports. Everything was run under go1.27.1 first -
  vet, the race suite, lint, all cross-compile targets, both nested modules -
  and nothing needed porting. The current-release leg is now `stable`, so it
  cannot go stale the same way; the floor stays pinned at 1.25 because go.mod
  declares it and no dependency needs more.

### Changed

- `modernc.org/sqlite` v1.57.0 -> v1.59.0, and with it `modernc.org/libc`
  v1.74.4 -> v1.75.7 (via v1.58.0 / v1.75.6). v1.59.0 only pools the
  per-call context handed to user-defined SQL functions, which ygo does not
  register, so it is inert here; its libc bump is not, and got the same
  verification as the step before it. The libc bump is not optional:
  upstream requires a downstream module to pin the exact libc version its
  own `go.mod` names, so the two move together.

  The release carries SQLite 3.53.4, whose upstream fix for the
  journal-rollback data-corruption bug replaces the local super-journal patch
  v1.56.0 had added as a stopgap. Recovery behaviour is unchanged by that
  swap, but it is the part of this bump that touches the store's crash path,
  so `./persist/...` was run with `-race -count=10` rather than once.

  v1.58.0 also adds opt-in Linux OFD file locking, which changes who owns a
  lock on a database file. It is off unless `MODERNC_SQLITE_OFD_LOCK` is set
  or `OFDLocking(true)` is called before the first connection; verified off in
  a build of this tree, so locking behaviour for anyone using
  [`persist/sqlite`](persist/sqlite) is byte-for-byte what it was.

  The wasm caveat still holds: `persist/sqlite` remains unbuildable for
  `js/wasm` and `wasip1/wasm` because `modernc.org/libc` has no wasm build.
  The library packages the README lists for wasm still compile for both;
  anything that imports `persist/sqlite` - the mobile SDK, the server
  binaries, the examples - does not, as before.

## [1.19.0] - 2026-09-05

Merging updates no longer loses the half that could not be integrated.

**Upgrade impact, and it is not only about merging.** `ApplyUpdate` changes
too: a document that queues two views of one client's run starting at the same
clock now keeps the longer one instead of whichever arrived first. That path
runs for every document - `ApplyUpdate` -> `Update.Apply` -> `foldUpdate` ->
`Pending.addBlock` - so a deployment peered with yjs, which slices runs at the
state-vector boundary, could silently drop content on 1.18.x and no longer
does. If you never call `MergeUpdates`, this is still the paragraph that
concerns you.

`MergeUpdates` and `MergeUpdatesV2` now preserve updates whose causal ancestor
is absent from the set being merged, instead of dropping them. This **retires the warning added in 1.18.0**: merging an incomplete set is
no longer a way to lose data, and callers that were told to "merge complete
sets, or check `HasPending` on your own replay first" no longer have to.

The output can now contain `Skip` runs, which is how the wire format expresses
a hole and what yjs has always emitted for this shape. Any decoder that could
read yjs's own merged output can read ours; ygo has decoded Skip runs since
v13.5-format support landed. A caller that applies a merged update to an empty
document and expects it to integrate fully must still supply the missing
history first - the merged update carries the far side, but carrying is not
integrating.

Merging a set with nothing pending is byte-identical to before.

### Fixed

- `MergeUpdates` / `MergeUpdatesV2` applied every update to a scratch document
  and re-encoded it, so anything parked in the pending buffer never reached the
  output. Merging a lone delta whose ancestor was absent returned an EMPTY
  update and the edit was gone, with no error anywhere. The reference
  implementation returns that delta unchanged, which is now also what ygo does -
  byte for byte, in the lone case.

  The two encoders emit the same plan through different writers, because V2
  carries a Skip's length in the rest stream rather than the len column. Both
  are covered by their own tests; the V1 output was additionally handed to
  yjs 13.6.32, which read it, held the far side pending, converged once the gap
  was filled, and re-merged our bytes without loss.

  Note the sibling function `persist.MergeUpdates` is unchanged: it still
  refuses an incomplete log with `ErrIncompleteLog` rather than compacting it.
  Compaction is a destructive replace, so refusing remains the safe answer
  there; making it use the preserving encoder is a separate change with its own
  risks.

- Overlapping views of one client's run are reconciled before they are
  emitted. Neither wire format carries a per-block clock - a receiver derives
  each block's clock by accumulating lengths from the run's declared start - so
  emitting two records that cover overlapping clocks relabels the second one at
  the end of the first, duplicating content on clocks its client never minted
  and shifting every later block. Both ygo and yjs accept the result without
  complaint, which is what made it worth finding: an adversarial review of this
  change reproduced `"cccccXccc"` where every other path gives `"ccXccc"`, from
  two ordinary diffs - one peer publishing a run whole while another, having
  spliced into the middle of it, published the same run split in two.

- Queued deletes are carried too. A delete whose target has not arrived yet
  sits in the same buffer as an unintegrated block, and dropping it silently
  resurrects content the author deleted once the insert finally shows up.

- The pending buffer no longer discards a longer block that starts at a clock
  it has already queued. Skipping by start clock alone was meant to stop a
  re-applied update double-queueing, but a longer block at a known start clock
  is new content, and losing it showed up as a Skip run over clocks the buffer
  had been handed. Not reachable through ygo's own encoders, which emit whole
  client runs; a peer that slices at the state-vector boundary produces it.

**Cost note.** Merging updates that cannot integrate is superlinear in how many
of them there are: the pending buffer is re-drained per update. Measured on
this machine, 1600 such updates (24 KB) merge in ~100 ms and the curve is
roughly quadratic. A merge set with nothing pending takes the ordinary path and
is unaffected, which covers compaction of a healthy log.

### Infrastructure

- The Codeberg mirror job was failing on release days - a release pushes the
  commit and then the tag a second later, and the two mirror runs raced for the
  same remote. The mirror stayed correct only because whichever run won pushed
  everything. Runs are now serialised, and the job verifies the result rather
  than trusting the push's exit code: it fails unless `main` matches on both
  sides and every local tag exists on the mirror. The README's "auto-synced on
  every push" is a checkable statement again.

## [1.18.1] - 2026-09-04

Wire-format fidelity at the top of the clock space, and an honest note about
what update validation does and does not buy.

**Upgrade impact** - none for updates produced by ygo or yjs. The decoder now
refuses a GC run, a Skip run or a delete range naming a clock above
`Number.MAX_SAFE_INTEGER`. No yjs peer can emit one: handed such a value the
reference implementation throws `Integer out of Range` (measured against yjs
13.6.32), so this only closes the gap where ygo accepted what the reference
refuses. Runs BELOW that limit are still accepted, because yjs accepts them and
diverging in that direction would break interoperability.

### Fixed

- GC and Skip block lengths and delete-set ranges are bounded to the clock
  space the wire format can represent. A hand-built update declaring a run of
  2^64-1 was previously accepted, in twelve bytes, and pushed a client's clock
  space to the end of the range.

### Documented

- **Yjs updates do not authenticate deletes, and no amount of input validation
  changes that.** Anyone who can hand a document an update can tombstone
  another client's content and stop that client from being heard again - with a
  dozen legal bytes, or equally by making an ordinary edit that deletes their
  text. The deletion then propagates to every peer. The reference
  implementation behaves identically; this was measured in both directions,
  with the victim's client ID pinned on each side. `TestUpdateFormat_DeletesAreNotAuthenticated`
  keeps the claim honest, and will fail if ygo ever diverges here.

  The practical consequence, now stated where it belongs rather than implied
  away: skipping malformed input protects a reader's *availability*, not the
  document's *integrity*. Anywhere ygo accepts updates from parties you do not
  trust with the document itself - the Matrix transport most of all, where
  room membership is write access - that distinction is the whole story.

## [1.18.0] - 2026-09-03

A data-loss fix in out-of-order update handling, and the strict validator the
Matrix transport needed. The transport itself ships as a separate module; see
"Nested module: integration/matrix" at the end of this file.

**Upgrade impact** - an update whose first clock sits above what the receiving
document knows for that client is now held in the pending buffer until the gap
is filled, instead of being integrated immediately. This is the yjs and yrs
behaviour, and it fixes silent, permanent data loss: integrating over the hole
advanced the store clock past it, so the update that would have filled the hole
arrived later, read as already-known, and was discarded. Reproduced with one
client editing two roots and publishing only the second delta - delivered
newest-first, the first root's text vanished, and the same sequence on
yjs 13.6.32 kept both.

Applies to both wire formats: V1 and V2 share the integration path, and each
has its own regression test.

Code that applies a causally complete stream is unaffected. Code that applies
out-of-order deltas will see `HasPending` report true where it previously
reported false, and `ApplyUpdate` will end up with more data, not less. Two
consequences of that wider pending class are worth naming, because they do not
go through `ApplyUpdate`:

- `MergeUpdates` and `MergeUpdatesV2` build a document and re-encode it, so an
  update that is queued rather than integrated is **dropped from the merged
  result**. Merging a set that does not contain the causal ancestor of every
  update in it now loses more than it did before. Merge complete sets, or check
  `HasPending` on your own replay first. (This is the same class of hazard the
  1.17.0 note describes for stored logs, in the one entry point that does not
  refuse.)
- `persist.MergeUpdates`, and therefore `Server.Flush`, `persist.SaveVersion`
  and `FlushEvery`, refuse with `persist.ErrIncompleteLog` when a stored log
  holds an update with a clock gap. That is the 1.17.0 guard doing its job -
  refusing beats silently compacting the update away - but a log whose filling
  update never arrives will not compact until it does.

### Added

- `ygo.ValidateUpdate` - parses a V1 update without integrating it, for callers
  that accept updates from somewhere they do not control. Stricter than
  `ApplyUpdate` in the way that matters: `ApplyUpdate` decodes one update and
  silently ignores whatever bytes follow, so `append(a, b...)` applies only `a`
  and loses `b` with no error anywhere (yjs 13.6.32 behaves identically, which
  is why `ApplyUpdate` keeps that behaviour and this is a separate check).
  Combine updates with `MergeUpdates`, never with `append`. V1 only: the V2
  decoder does not report a trailing remainder, so there is no equivalent
  strict check for V2 bytes - V2 bytes handed to it are named as such rather
  than misdiagnosed as a concatenation.

### Fixed

- Updates with a clock gap in their own client sequence are queued instead of
  integrated, closing the data-loss path described under Upgrade impact. The
  same guard covers GC ranges, which carried the identical monotonicity
  precondition as blocks.
- `MissingSV` now reports the clock gap itself, so a document stuck behind one
  can name what it is waiting for. It previously returned an empty vector in
  exactly the case that matters - an item that is first in its root type has no
  Origin, RightOrigin or Parent-by-ID to walk, so the gap is its only
  dependency - which left the documented "ask a peer for what is missing"
  round trip asking for nothing.
- The package documentation said "Status: pre-alpha. Public API is unstable.",
  contradicting the stability promise the project has made since v1.0.0 and
  displayed it as the first thing a reader sees on pkg.go.dev. `Version` is now
  set at release time instead of reading `0.0.0-dev`.
- `ApplyUpdate` and `ApplyUpdateV2` document the trailing-byte behaviour at the
  point of use, and the note about mixing wire formats now says what actually
  happens in each direction: `ApplyUpdateV2` on V1 bytes errors loudly, while
  `ApplyUpdate` on V2 bytes is a silent no-op.

## [1.17.0] - 2026-08-29

Compaction integrity, idle keep-warm, automatic log compaction.

**Upgrade impact** — `Server.Flush`, `persist.MergeUpdates` and
`persist.SaveVersion` can now return `persist.ErrIncompleteLog` instead of
succeeding, when the update log momentarily contains an update whose causal
ancestor has not been stored yet (normal for an instant on a busy document,
because updates are applied and broadcast before they are persisted). Before
this release that exact situation was worse than an error: Flush compacted the
log into a snapshot that silently dropped the dangling update, and the
destructive replace erased the original bytes — permanent loss of an
applied-and-broadcast edit. Callers should treat `ErrIncompleteLog` as
"retry shortly"; the log is intact and replays correctly. Code that only
checked `err != nil` keeps working and simply retries later.

### Fixed
- Compacting a causally incomplete update log no longer loses the dangling
  update: `persist.MergeUpdates` detects unintegrated updates after replaying
  the log and refuses with `ErrIncompleteLog`, leaving the original bytes in
  place. Reproduced with genuine yjs transaction updates (the exact shape
  y-websocket clients broadcast) before fixing; the reproduction is the
  regression test. Affected `Server.Flush` (since v1.14.0), `SaveVersion`
  (a labelled version could silently omit content), and the new `FlushEvery`.
- The nightly fuzz workflow retries once on the Go fuzz coordinator's
  boundary-deadline flake (three occurrences across unrelated targets, tens
  of millions of executions, never a failing input) — but refuses to retry
  when the run wrote a new crasher, so a genuine finding still fails on the
  first attempt.

### Added
- `Options.DocIdleTimeout` keeps a document resident and warm for a bounded
  time after its last connection departs, so a quick reconnect (a page
  refresh) reuses the live document instead of reloading from the Store. The
  document is flushed at the moment it parks, durability matching eviction;
  with a Backplane it keeps applying foreign updates while idle, so it stays
  current. `Options.MaxIdleDocs` bounds how many idle documents stay resident,
  evicting the least-recently-idle. Both default to zero (previous behaviour:
  evict immediately). `Stats` gains `IdleDocuments`.
- `Options.FlushEvery` compacts a document's persisted log after every N
  stored updates, bounding log growth without adopter-side scheduling. A
  store failure backs the retry interval off geometrically; a causally
  incomplete log is skipped quietly and retried at the next threshold.
- A cross-language fixture scenario locking V2 decode of GC structs that
  precede later live content — the data-loss class reearth/ygo fixed in their
  v1.49.1, which ygo was verified clean against.

### Changed
- `modernc.org/sqlite` v1.56.0 → v1.57.0.

## [1.16.0] - 2026-08-13

Supported toolchain, current dependencies.

**Upgrade impact** — the minimum Go version is now **1.25**, raised from 1.22.
Go itself supports only its two most recent releases (1.25 and 1.26), so 1.22
through 1.24 no longer receive upstream fixes; building ygo now requires a
supported toolchain. If you are pinned to an older Go, stay on v1.15.0. The
raise is what allows the dependencies below to move: to keep the 1.22 floor,
`modernc.org/sqlite` had been held at v1.29.10 (released May 2024) in the layer
that stores your documents, along with four transitive pins and dependabot
ignore rules.

### Changed
- Minimum Go version raised to 1.25; the CI matrix is now 1.25 and 1.26, the
  releases upstream supports.
- `modernc.org/sqlite` v1.29.10 → v1.56.0 and `coder/websocket` v1.8.12 →
  v1.8.15, with every version pin and dependabot ignore rule removed so both
  track upstream again. `modernc.org/gc/v3`, `hashicorp/golang-lru/v2`,
  `modernc.org/strutil` and `modernc.org/token` leave the dependency graph
  entirely. No API or wire-format change: the full suite, the persistence layer
  at `-race -count=10`, and the cross-language fixtures all pass unchanged.

### Fixed
- Three decode errors in the `Any` codec no longer start with a capitalized
  word, so they read correctly when wrapped by a caller.

## [1.15.0] - 2026-07-27

Cross-cluster presence.

**Upgrade impact** — affects only deployments that configure a `Backplane`
(multi-instance clustering). Backplane payloads are now framed with a one-byte
kind prefix (0 = document update, 1 = presence update) instead of the bare V1
update bytes v1.14.0 published, and the framing is not version-negotiated. A
mixed-version cluster sharing one broker misparses in both directions, so
upgrade every instance together — drain the old instances rather than rolling
one at a time through a shared broker. Presence is also published over the
Backplane unconditionally now, so cursors cross instances and broker traffic
grows with presence heartbeats; `Options.MaxForeignAwarenessClients` bounds how
many of a room's presence slots relayed presence may occupy but does not
disable the relay. The `Backplane` interface is unchanged, so custom
implementations keep compiling — they carry opaque bytes. Single-instance
servers (`Backplane` nil) and all non-server API are unaffected.

### Added
- Presence/awareness travels over the cluster Backplane, so clients on
  different instances see each other's cursors. A clean disconnect propagates
  an explicit tombstone, clearing a departing cursor cluster-wide promptly
  instead of waiting for each instance's timeout sweep. Presence remains
  best-effort and is never persisted or surfaced through `OnChange`.
- `Options.MaxForeignAwarenessClients` partitions a room's presence budget by
  origin: relayed presence occupies at most that many slots and the rest stay
  reserved for local clients, so a presence flood on one instance cannot deny a
  new local client its slot elsewhere. Zero (the default) reserves about 1/8 of
  a bounded `MaxAwarenessClients` for local clients; a negative value disables
  the partition.
- `cmd/yload`, a runnable multi-client load-test harness, with measured results
  published in BENCHMARKS.md.

### Changed
- Backplane payloads carry a one-byte kind prefix distinguishing document
  updates from presence (see Upgrade impact).

### Fixed
- `RestoreVersion` on the SQLite store no longer fails with
  `SQLITE_BUSY_SNAPSHOT` when writes are landing concurrently; like `Flush`, it
  now takes the write lock up front.

## [1.14.0] - 2026-07-16

Horizontal scaling with a cluster backplane.

### Added
- `server/backplane`: a pluggable pub/sub backplane lets several server
  instances behind a load balancer converge on the same document. Each instance
  publishes its own clients' updates and applies foreign ones to its in-memory
  copy, without re-persisting, re-publishing, or firing `OnChange` a second
  time. Ships an in-process `Memory` hub; implement the small `Backplane`
  interface for a cross-machine broker. Multi-instance deployments must share a
  single Store, and presence is still per-instance in this release.
- `Options.MaxConns` (and `yserve -max-conns`) caps total live connections
  server-wide, complementing the per-document `MaxConnsPerDoc`. It defaults to
  unlimited, so existing servers are unaffected until you set it; over-cap
  connections are refused at the upgrade with 1013 TryAgainLater.
- `Server.Flush(ctx, docName)` forces a persistence checkpoint on demand,
  compacting a document's log without evicting it or disturbing live
  connections; `Stats.Docs` adds a per-document connection breakdown alongside
  the aggregate counts.

### Fixed
- `Flush` on the SQLite store no longer fails intermittently with
  `SQLITE_BUSY_SNAPSHOT` when a document is being written concurrently; the
  transaction now takes the write lock up front, so a competing writer waits
  instead of failing the checkpoint.

## [1.13.0] - 2026-07-13

Update-level utilities and runnable examples.

### Added
- `MergeUpdatesV2` coalesces V2 update blobs (the V2 counterpart of
  `MergeUpdates`).
- `EncodeStateVectorFromUpdate` derives an update's state vector straight from
  the bytes, matching yjs semantics (a contiguous run from clock 0, stopping at
  the first Skip or gap), so the result is safe to diff against; `DiffUpdate`
  returns the part of an update a peer with a given state vector is missing.
  Together they let a server compact and diff stored updates without loading
  full documents into memory.
- Runnable examples under `examples/` (collab-server, collab-client,
  offline-first), output-verified pkg.go.dev examples for the core API, and
  server transport benchmarks (broadcast fan-out, connect handshake) in
  BENCHMARKS.md.

## [1.12.0] - 2026-07-06

Durable concurrent writes and a first-load hook.

**Upgrade impact** — if you use the on-disk SQLite store, `persist/sqlite.Open`
now sets `journal_mode(WAL)` and `busy_timeout(5000)` on every pooled
connection. Journal mode is written into the database file header and is
permanent: an existing database is converted on the first open after upgrading
and stays WAL even for later readers that set no pragmas. WAL needs a writable
*directory* (not just the file) for the `-wal`/`-shm` sidecars and a local
filesystem — it does not work over NFS or similar network shares — and any
backup or copy procedure must checkpoint first or copy the sidecars, or it
captures a stale snapshot. Separately, a call that previously failed fast with
`SQLITE_BUSY` under write contention now blocks for up to 5 seconds instead.
`:memory:` stores are unaffected and no application code changes are required.

### Added
- `Options.OnLoadDocument func(docName) ([]byte, error)` runs on a document's
  first load, after any stored history, to seed or load initial content from a
  source outside the Store. The returned V1 update is applied in memory and
  never persisted, so it re-applies on every load and must carry stable item
  IDs; an error aborts the load.

### Changed
- An on-disk SQLite store opens every pooled connection in WAL mode with a 5s
  busy timeout (see Upgrade impact); the `:memory:` store is unchanged.

### Fixed
- The SQLite store no longer silently loses updates under concurrent writes:
  contending writers now wait for the file lock instead of failing immediately
  with `SQLITE_BUSY` and dropping the update (a 320-concurrent-write repro went
  from 16 landing to all 320).

## [1.11.0] - 2026-07-02

Server load stats, read-only connections, and a document-change hook.

### Added
- `Server.Stats()` returns a snapshot of resident documents and total live
  connections, cheap and safe for concurrent use, for health, metrics and
  capacity surfaces.
- `Options.ReadOnly(docName, r)` marks a connection read-only from the upgrade
  request: its document updates are dropped before they reach the document or
  any peer, while it still receives updates and may still publish awareness, so
  a viewer sees edits and shows a cursor but cannot write.
- `Options.OnChange(docName, update)` fires after a document update is applied
  and broadcast, for search indexing, webhooks or external persistence. It
  fires whether or not a Store is configured, and not for awareness frames,
  handshake frames or a read-only connection's dropped update. It runs
  synchronously on the originating read goroutine, fires even if a configured
  `StoreUpdate` failed, and the update slice is only valid for the duration of
  the call.

## [1.10.0] - 2026-06-27

Server resource caps and connection lifecycle hooks.

**Upgrade impact** — `MaxConnsPerDoc` defaults to 4096 where connections per
document were previously unlimited, so a deployment with a room above that
ceiling starts refusing additional sockets (close code 1008) after upgrading.
Established connections are unaffected. Set `Options.MaxConnsPerDoc` to a
negative value (or run `yserve -max-conns-per-doc -1`) to restore unlimited.
The new `MaxDocs` cap needs no action: it defaults to unlimited.

### Added
- `Options.MaxConnsPerDoc` bounds simultaneous connections to one document; the
  newest socket over the cap is refused with a policy-violation close, so an
  established collaborator is never displaced.
- `Options.MaxDocs` bounds the distinct documents held in memory at once
  (unlimited by default, opt in); a connection that would create a document
  past the cap is refused with a try-again-later (1013) close, while an already
  resident room is always admitted.
- `Options.OnConnect` and `OnDisconnect`: request-aware gating on headers,
  cookies, TLS state or remote address beyond the token-only `OnAuthenticate`,
  with a correlatable per-connection id. `OnConnect` can reject a connection,
  and both a rejection and a panic tear down cleanly without leaking the room
  slot.
- `yserve` gains `-max-conns-per-doc` and `-max-docs` flags.

### Fixed
- A connection can no longer be admitted onto a document that is being evicted:
  admission now finds-or-creates the document and inserts the connection under
  a single lock hold, closing the window that split a room onto divergent
  copies.

## [1.9.0] - 2026-06-22

Concurrency and correctness hardening across client, server and binding.

**Upgrade impact** — server-to-client writes are now bounded by a default 10s
deadline where they were previously unbounded, and a peer that exceeds it is
closed with a policy-violation status. A client on a slow link receiving a
large initial sync or a large update can now be disconnected where it
previously blocked (and blocked the room) until it drained. The deadline cannot
be disabled: `Options.WriteTimeout` only raises it, since zero and negative
values both select the 10s default, so deployments serving very large documents
over slow links should set it explicitly.

### Added
- `Options.WriteTimeout` bounds a single write to one peer; on timeout that
  peer is closed and dropped instead of stalling the fan-out.

### Changed
- Server writes to a client (broadcast, awareness fan-out and the initial sync)
  are deadline-bounded rather than unbounded.

### Fixed
- client: `Connect`/`Close` no longer race — lifecycle handles are published
  atomically under a closed-latch, so a `Close` overlapping a `Connect` can no
  longer leak the transaction observer and its goroutines.
- client: the reconnect backoff resets after a session that actually synced, so
  a transient drop redials quickly instead of at the backoff grown by earlier
  dial failures; a stale connection is also cleared between sessions.
- client: `Close` can no longer hang on a wedged local store — the final flush
  runs under a 5s deadline, and a write cancelled by `Close` is no longer
  reported as an error.
- server: a document could be evicted while a new connection was being placed
  on it, splitting a room onto divergent copies that never reconverged;
  eviction now re-checks document identity and emptiness under the lock, and
  only the evicting releaser flushes to the Store.
- gomobile: `Connect`/`Close` guarded against a use-after-close window,
  negative indices rejected across the typed accessors, and Quill insert values
  classified explicitly (string is text, object/array/number is an embed, null
  is an error).

## [1.8.0] - 2026-06-18

Full shared-type set on the mobile binding.

### Added
- gomobile `Array`: typed JSON elements (`PushJSON` / `InsertJSON` / `GetJSON`
  / `ToJSON` / `DeleteAt`), nested Text / Map / Array, and `ObserveChanges`
  delivering a Quill-style delta whose inserts are runs of values.
- gomobile `Map`: typed values via `SetJSON` / `GetJSON`, nested `SetMap` /
  `SetArray` / `SetText` with matching getters, `KeysJSON` and `Clear`
  alongside the existing string helpers.
- gomobile XML: `XmlFragment` / `XmlElement` / `XmlText` with node names,
  attributes, ordered children and rich-text leaves, for ProseMirror / Tiptap
  on iOS and Android.
- Values cross the binding as JSON (lib0 `Any` shapes), so mobile writes stay
  byte-compatible with JS Yjs; nested types read back through the dedicated
  getters rather than `GetJSON`.

## [1.7.0] - 2026-06-18

Rich text authoring on the mobile SDK.

### Added
- `Text.ApplyDelta(quillJSON)` applies a Quill-style delta in one transaction,
  in the exact shape `ObserveChanges` emits, so a native Quill or ProseMirror
  editor binds in both directions symmetrically.
- `Text.Format(index, length, attributesJSON)` for toolbar formatting over a
  range, plus `Text.InsertWithAttributes` and `Text.InsertEmbed` for inserting
  formatted text or embeds such as images.
- Indices and lengths are UTF-16 units, matching JS Yjs.

## [1.6.1] - 2026-06-17

The integrate path no longer hangs on a malformed update.

### Fixed
- A malformed update carrying a Skip block at a multi-billion clock could hang
  the apply path indefinitely: commit-time scans walked the clock range one
  clock at a time, and a Skip reaching the top of the uint64 space wrapped the
  cursor back to clock 0 and spun forever. Reachable from any peer over the
  sync wire, so any server or client accepting untrusted updates should take
  this release.
- Clock-range scans across update apply, delete-set apply, subdoc tracking, and
  undo/redo now walk cell by cell and refuse to step when it would not make
  forward progress. Valid encodings always advance, so well-formed updates are
  unaffected. No API change.

## [1.6.0] - 2026-06-17

Live collaborator presence and remote cursors on the mobile SDK.

### Added
- `PresenceListener` and `Client.ObservePresence` deliver the whole room's
  awareness as JSON keyed by clientID on every change (cursor move, join,
  leave), so a Swift or Kotlin app can render collaborators in real time.
  Register before or after `Connect`; released on `Close`.
- `Client.PresenceStates` returns the current snapshot for the initial paint,
  and `Client.ClientID` lets you filter out your own entry.
- Combined with the existing `EncodeCursor` / `ResolveCursor`, a mobile client
  can publish a cursor in its state and resolve peers' cursors to local indices
  that stay correct through concurrent edits.

## [1.5.0] - 2026-06-16

Configurable WebSocket read limit for large documents.

### Added
- `Options.ReadLimit` sets the maximum WebSocket message the server reads from
  one client frame. Raise it (for example `128 << 20`) for large collaborative
  documents whose sync frame would otherwise exceed the limit and trigger a
  reconnect loop, or set `-1` for unlimited. Zero keeps the previous 32 KiB
  default.
- `yserve` gains `-read-limit`, plus `-awareness-timeout` and
  `-max-awareness-clients` for tuning the presence layer from the binary.

## [1.4.0] - 2026-06-15

Presence and decode DoS hardening plus a fuzz suite.

**Upgrade impact** — two server defaults changed. No code edits are required,
but an existing deployment behaves differently after upgrading.

1. Presence sweeping is now unconditional. `server.New` treats
   `Options.AwarenessTimeout == 0` as 30s and always starts the sweep
   goroutine; v1.3.0 shipped `Awareness.SweepOutdated` but never drove it, so
   servers evicted nothing. Any non-local awareness client whose last update is
   older than the timeout is marked offline and the removal is broadcast to the
   room. The sweep cannot be disabled, only lengthened. Clients that heartbeat
   presence (y-websocket) are unaffected, but ygo's own `client` package sends
   awareness only when the local state changes, so an idle Go peer (bot, agent,
   CLI) drops out of presence after 30s and does not come back until it changes
   state or reconnects. If you have such peers, re-send awareness periodically
   or raise `Options.AwarenessTimeout`.
2. `Options.MaxAwarenessClients == 0` now caps a room at 4096 distinct presence
   clientIDs (live entries plus tombstones not yet purged), where the count was
   previously unbounded. Past the cap, brand-new clientIDs in incoming updates
   are silently dropped and are no longer relayed to other peers;
   already-tracked clients keep updating. Set the field to a negative value to
   restore unlimited behavior.

Also note that the new awareness decode caps are hard constants, not options:
an update declaring more than 65536 entries, or carrying a single client state
larger than 64 KiB, is now a decode error. If you put large payloads into
awareness state, move them out of the presence channel before upgrading.

### Added
- `Options.AwarenessTimeout` and `Options.MaxAwarenessClients` configure the
  new presence sweep and the per-room client cap; `Awareness.SetMaxClients` and
  `Awareness.PurgeTombstones` expose the same controls to embedders driving
  awareness directly.
- A fuzz suite (`FuzzDecodeUpdate`, `FuzzApplyUpdate`, `FuzzDecodeUpdateV2`,
  `FuzzDecodeSnapshot`, plus awareness, sync, and relative-position targets)
  with discovered crashers committed as a regression corpus, fuzzed nightly and
  on every decode-path change in CI.

### Changed
- A server runs an always-on background presence sweep: silent awareness
  clients are marked offline and the removal is broadcast to the room, and
  tombstones are garbage-collected after twice the timeout (see Upgrade
  impact).

### Security
- The awareness decoder rejects length-prefix amplification before allocating:
  at most 65536 entries per update (`MaxUpdateEntries`) and 64 KiB of JSON
  state per client (`MaxStatePayloadBytes`).
- Every wire-supplied element count in the V1/V2 update, snapshot, id-set,
  state-vector, and `Any`-content decoders is bounded against the actual input
  length. A 9-byte update could previously force a multi-terabyte allocation;
  the bound never rejects a valid encoding (cross-language fixtures still
  pass).
- The server re-broadcasts only the awareness entries it actually accepted,
  re-encoded from its own state instead of relaying the raw inbound payload, so
  entries dropped by the per-room cap never reach cap-less browser peers.

## [1.3.0] - 2026-06-15

Offline-first local persistence for the sync client.

### Added
- `client.Options.LocalStore` (a `persist.Store`) makes the sync client
  offline-first: the document loads from the local store on `Connect` so it is
  usable before any network, every transaction is persisted
  watermark-incrementally via `EncodeDiff` with periodic `Flush` compaction,
  state survives restart, and edits made offline are carried up by the next
  handshake.
- gomobile `Client.EnableOfflineStore(dbPath)` gives the mobile SDK on-device
  persistence backed by pure-Go SQLite (no CGO); call it before `Connect`.

### Fixed
- `Client.Close` is idempotent and race-free: teardown runs exactly once under
  concurrent or repeated calls, the observer is removed first, and the waits
  happen outside the lock so the final local flush completes before `Close`
  returns.
- Local-store write failures are surfaced through `OnError` / the log and
  retried rather than silently lost.

## [1.2.0] - 2026-06-14

Change observers, a Go sync client, and an editable mobile SDK.

### Added
- Shared-type change observers: `Map.Observe` (add / update / delete with
  `OldValue`), `Array.Observe` and `Text.Observe` (Quill-style insert / delete
  / retain delta, formatting-aware for Text), plus `Map.ObserveDeep` /
  `Array.ObserveDeep` where events bubble from nested types carrying their
  `Path`. `MapEvent`, `KeyChange`, `ArrayEvent`, `ArrayDeltaOp` and `TextEvent`
  are exported from the root package; semantics match `yjs@13.6.31` and
  observers fire for both local edits and applied remote updates.
- The `client` package: a Go-native y-websocket / Hocuspocus provider with
  dial, handshake, incremental update broadcast, awareness exchange, offline
  edits flowing up on reconnect, and exponential backoff — the building block
  for bots, CLI tools, and server-side agents.
- The gomobile SDK is editable rather than bytes-only: `Text` / `Map`
  mutators, `UndoManager`, cursor anchors, an embedded sync `Client`, and
  `Text` / `Map.ObserveChanges` delivering each change as a Quill-style JSON
  delta a native Swift or Kotlin editor applies directly.

### Fixed
- A failed persist write in the server is logged instead of discarded, and no
  longer marks the document dirty — auto-versioning can no longer capture
  in-memory state that was never durably stored.
- `UndoManager` teardown is race-safe when a background sync client commits
  remote transactions concurrently (its closed flag is read under the lock).

## [1.1.0] - 2026-06-11

Collaborative cursors, versioned history, and the yserve binary.

### Added
- Relative positions for collaborative cursors:
  `CreateRelativePositionFromTypeIndex`,
  `CreateAbsolutePositionFromRelativePosition`, `EncodeRelativePosition` /
  `DecodeRelativePosition`. Anchors stay on the same logical character as
  concurrent edits land, and the binary form is byte-compatible with
  `Y.encodeRelativePosition`, so anchors can be exchanged with JS peers.
- `persist.VersionStore`: named point-in-time document versions kept
  independently of the update log, so compaction never touches history and
  pruning never touches live state. Save / list / load / atomic restore /
  prune, with the sqlite backend as the reference implementation (its
  `ygo_versions` table is created on `Open`, so existing databases pick it up
  with no migration step).
- `Options.VersionInterval` and `KeepVersions` turn on periodic auto-versioning
  for documents that received updates since the last sweep.
- yserve (`cmd/yserve`): the bundled server as one static binary, speaking the
  Hocuspocus wire protocol so existing `@hocuspocus/provider` and
  `y-websocket` clients connect unchanged, with SQLite persistence,
  auto-versioning flags, a `FROM scratch` Dockerfile, and it still embeds as a
  plain `http.Handler`.

### Changed
- `cmd/ygo-server` is a deprecated alias of `cmd/yserve`. It still builds and
  runs identically; new server features land in yserve only, and the alias is
  slated for removal in a future major release.

## [1.0.1] - 2026-06-09

Recursive garbage collection of deleted nested types.

### Fixed
- Deleting a populated nested shared type (a Map / Array / Text held inside
  another type) now collapses its whole subtree into garbage-collected runs, so
  a re-encoded document byte-matches `yjs@13.6.31`. Previously only the
  reference item was tombstoned while the child items stayed live in the store,
  inflating re-encodes of documents that delete large nested structures.
- Cross-language fixtures now cover Map-in-Map, Array-in-Map, two-level
  nesting, and a nested type inside an Array.

## [1.0.0] - 2026-06-09

First stable release, with commit-time garbage collection.

**Upgrade impact** — garbage collection actually runs from this release, and it
is on by default. Through v0.10.0 the commit-time GC step was a no-op, so
deleted content was retained in every document regardless of the `DisableGC`
option. From v1.0.0 every commit — including the commit that applies a remote
or persisted update's delete set — irreversibly replaces the content of items
tombstoned in that transaction with a same-length `ContentDeleted` marker on
any document created with `ygo.NewDoc()`. Two consequences: updates encoded
from a default document no longer carry deleted payloads, and loading a
previously persisted document into a default document discards the deleted
content it still held as soon as its delete set is applied. If you need history
(snapshots, time-travel, or any read of deleted content), create the document
with `ygo.NewDocWithOptions(ygo.Options{DisableGC: true})`. Items an
`UndoManager` has in scope are marked keep during the same commit, so undo and
redo of deletions keep working on a default document. No exported identifier or
signature changed, and convergence and JS interop are unaffected
(`ContentDeleted` is the form yjs itself emits).

### Added
- Subdocument lifecycle: observe added / removed / loaded GUIDs per transaction
  with `Doc.OnSubdocs`, mark a nested document to sync with `Doc.Load` /
  `ShouldLoad`, and set the wire `autoLoad` flag with `Map.SetDocWithOptions`,
  so a sync provider knows which nested documents to fetch.

### Changed
- Deleted content is freed at commit and adjacent deleted runs are merged into
  a yjs-aligned `ContentDeleted` marker, skipped when the doc is created with
  `DisableGC` or when an `UndoManager` keeps the item. Delete-heavy documents
  shrink sharply: insert-then-delete-everything goes from 35,885 to 18 bytes in
  V1, and a 260k-edit real-world trace from ~1.97 MB to ~223 KB, putting V1
  within ~1.4x of V2.
- Reference suite re-anchored to `yjs@13.6.31`, `lib0@0.2.117`,
  `y-protocols@1.0.7`.
- The public API is stable under semver from this release.

## [0.10.0] - 2026-06-09

Undo, snapshots, subdocuments, and compact V1 encoding.

**Upgrade impact** — move every ygo peer in a deployment to v0.10.0 at the same
time; do not mix it with v0.9.0 or older on the same sync wire. With
commit-time squash a document emits merged blocks that can span clocks the
receiver only partly has, and the diff encoder sends such a straddling block
whole. A v0.10.0 receiver slices it and integrates the unknown tail; a v0.9.0
receiver drops the whole block, silently loses that tail, and then stalls every
later block from that client on the now-unreachable origin. Resyncing does not
recover it, because the diff re-sends the same straddling block. JavaScript yjs
peers are unaffected, since yjs slices on integrate. No exported signature
changed and persisted documents remain readable.

### Added
- UndoManager: `ygo.NewUndoManager` / `NewUndoManagerWithOptions` give scoped
  undo/redo over Map, Array and Text, with capture-timeout grouping of bursty
  edits and tracked-origin filtering (local edits only by default).
- Snapshots and time-travel: `CreateSnapshot` / `EncodeSnapshot` /
  `DecodeSnapshot` / `RestoreSnapshot`, byte-compatible with `Y.encodeSnapshot`
  and `Y.createDocFromSnapshot`. The source document must be created with
  `DisableGC`, otherwise `RestoreSnapshot` returns the new `ErrSnapshotGC`.
- Subdocuments: `Map.SetDoc` / `Map.GetDoc` plus `Doc.GUID` / `Doc.Subdoc`,
  with a `ContentDoc` wire codec (GUID + options) matching yjs.
- `Doc.OnAfterTransaction`, plus before/after state on the transaction, for
  change-tracking observers such as sync providers.

### Changed
- Per-character edits merge into single items at commit, cutting V1 overhead to
  about 1 byte per character; the apply side slices a merged remote block that
  overlaps what the receiver already has, so peers still converge.
- V1 delete sets and state vectors emit clients in descending order, matching
  yjs byte-for-byte for multi-client documents. Decoding is order-independent
  on both sides, so only the emitted bytes change.
- 53-bit client IDs are locked in and byte-verified above 2^32, ready for the
  wider client-ID space `yjs@14` introduces.

## [0.9.0] - 2026-05-17

First public alpha of the pure-Go Yjs port.

### Added
- Yjs V1 and V2 wire formats, byte-for-byte compatible with `yjs@13.6.20` and
  verified in both directions by 109 cross-language fixtures, so JavaScript
  clients sync directly with Go servers and the reverse.
- The full Yjs shared-type set: Map, Array, Text (plain, rich-text formatting
  and Quill deltas), XmlFragment / XmlElement / XmlText, nested to arbitrary
  depth, plus a y-protocols-compatible Awareness CRDT.
- A Hocuspocus-compatible WebSocket sync server, with a stand-alone binary in
  `cmd/ygo-server` and pluggable persistence behind a `modernc.org/sqlite`
  reference store.
- Pure Go with no CGO: a bytes-only subset binds through gomobile, verified end
  to end as an iOS xcframework (device and simulator slices) and an Android AAR
  across 4 architectures.

---

# Nested module: server/backplane/redis

The optional Redis backplane adapter is a separate Go module
(`github.com/Deln0r/ygo/server/backplane/redis`) so the ygo core stays
dependency-free. It is versioned independently of ygo itself.

## [redis/0.1.0] - 2026-12-01

Redis backplanes: Pub/Sub, Streams, and both for moving between them.

### Added
- `New(rdb, opts...)`: Redis Pub/Sub, at-most-once. One connection for all documents, read by its own loop without a deadline (not go-redis's 100-message channel, which drops messages and subscription confirmations past it; a deadline inside a message would leave half of it on the connection); an idle connection is pinged and one silent for 35 seconds (half-open) is replaced, by a connection used only once Redis has confirmed every subscription on it (a `Subscribe` meanwhile waits for it). `Subscribe` returns once Redis has confirmed the subscription; subscribe and unsubscribe of one channel are serialized, so an UNSUBSCRIBE never follows a newer SUBSCRIBE. Outages are counted once each (`Reconnects`).
- `NewStreams(rdb, opts...)`: one stream per document for its updates and one for its presence, at-least-once for what is still among a stream's last entries (`WithMaxLen`, default 4,096). Appends that fail on the network or a transient reply are retried in order until they succeed. A document's stream is read from its oldest retained entry when the document is loaded (its own instance's entries too, including those still queued when it subscribed); presence from its tail, and presence older than 30 seconds by Redis's clock is skipped. Readers (`WithReaders`, default 4) resume from where they were after a lost connection. Each instance numbers its entries per stream when `Publish` takes them, in numberings that restart after a stream goes unwritten for the key TTL, so a reader counts what was refused, trimmed or expired before it read it (`Gaps`, when a later entry of that instance arrives) and skips an entry appended twice after a lost reply. A script appends each entry and renews the key's idle expiry (`WithKeyTTL`, default 10 minutes) only if the append succeeded. Two subscriptions of one document read its stream once and each get every entry once.
- `NewBoth(rdb, opts...)` for moving a deployment from one transport to the other.
- Every subscription delivers through its own lane, so a slow document never holds another; a lane that falls behind merges its queued document updates (after dropping payloads that are not V1 updates) and its queued presence per client. `Publish` queues (default 8,192) and returns, refusing at once with `ErrQueueFull` when the queue is full (the server's write path must not wait on Redis); queued updates go in batches of up to 256 a round trip; a send Redis refuses (WRONGTYPE...) is dropped and counted without holding the others; `Close` drains the queue within one second and returns within the read block.
- `redis.UniversalClient`: single node, Sentinel or Cluster for both, Ring for Streams. Stream keys share the hash tag `{prefix}`; a Cluster client that reads from replicas is refused.
- `Stats()` counters, `WithLogger` (slog), `WithSubscribeTimeout` (default 5 s).

### Tests
- In-process Redis (miniredis): the contract on all three transports (no self-delivery, order, a publish right after `Subscribe` returns, unsubscribe, names that differ only in special characters, `Close`), isolation of a stuck document, 2,000 updates past go-redis's buffer with none lost, subscribe/unsubscribe races, Pub/Sub reconnects, a message that takes seconds to arrive on a slow link, a half-open connection replaced and subscriptions working after a long silence, a replacement whose SUBSCRIBE was lost replaced again, an unconfirmed SUBSCRIBE rolled back, appends retried through an outage, a full queue refused at once and `Close` bounded, 5,000 updates in a burst with the default options none refused, an append Redis refuses not holding the next and not touching the foreign key's expiry, an update refused on a full queue counted as a gap, a numbering restarted after eviction taken (and its lost first entry counted), an own update still queued at `Subscribe` replayed, replay from the oldest entry, own updates replayed to a reloaded copy, presence from the tail, stale presence by Redis's clock, presence merged per client, a reader cut off and resumed, a gap, two subscriptions of one document, a key turned into a string, 600 documents on one reader, key names, trimming and expiry, refused options and clients, no goroutine left after `Close`, two ygo servers converging on an edit and on presence.
- A real Redis 7 (`YGO_REDIS_ADDR`, CI): the contract and a burst, a reader and a publisher whose connections Redis kills every 20 ms while updates flow losing none, a gap, a Pub/Sub connection killed and re-established, WRONGTYPE keys (a subscription to one refused, one that turns into a string quarantined while the documents read with it go on).
- An UNSUBSCRIBE decided after a newer subscription took the channel is not sent; `NewBoth` calls a handler one update at a time.
- 36 mutation controls each fail a test.

---

# Nested module: server/backplane/nats

The optional NATS backplane adapter is a separate Go module
(`github.com/Deln0r/ygo/server/backplane/nats`) so the ygo core stays
dependency-free. It is versioned independently of ygo itself.

## [nats/0.2.4] - 2026-12-16

### Fixed
- **The JetStream backplane delivers a document's updates in stream order
  across a consumer reset.** It consumed with `Consume`, whose ordered consumer
  advances its cursor before it calls the handler; a reset in between (after a
  reconnect) let the replacement consumer's next message reach `onUpdate`
  before the one still on its way (with message 3 held before its delivery and
  a reconnect, message 4 arrived first, 3 times out of 3). Each subscription
  now has one delivery loop over `Messages()` / `Next`, which hands out the
  next message only after `onUpdate` of the previous one has returned. A
  reset that fails no longer retries without end inside nats.go: the loop makes
  a new consumer starting after the last message it received, so nothing is
  lost or delivered twice, waiting 1 s doubling to 10 s between attempts;
  closing the NATS connection ends delivery. Requires ygo v1.30.0, as before.

## [nats/0.2.3] - 2026-12-15

Dependencies only; no change in the adapter. Requires ygo v1.30.0, as before.

### Changed
- nats.go v1.55.0 to v1.56.0 (its `Fetch` and TLS selection changed; the
  ordered consumer the JetStream adapter uses is the same), and nats-server
  v2.15.2 to v2.15.3 in the tests (Dependabot #27, #28).

## [nats/0.2.2] - 2026-12-11

### Fixed
- The JetStream backplane admits no update after unsubscribe or `Close`
  returns. nats.go can deliver after `ConsumeContext.Stop` returns (a pull
  subscription unsubscribes later in its cleanup goroutine; an ordered
  consumer's reset can start a new one after the stop), so the adapter closes
  admission itself before it stops the consumer, also for a subscription that
  `Close` meets while `Subscribe` is still making its consumer. The calls of
  one subscription are serialized by the adapter, also while a reset's new
  consumer runs beside the old one. A consumer reset can still let the next
  message in before one on its way (docs/tech-debt.md). Requires ygo v1.30.0,
  as before.

## [nats/0.2.1] - 2026-11-03

Dependencies only; no change in the adapter.

### Changed
- Requires ygo v1.30.0, up from v1.14.0. A build that adds only this module
  no longer starts from a core without the fixes since 1.14 (the per-
  connection send queues of 1.28.0 among them, which this adapter's
  re-broadcasts go through).
- nats.go v1.52.0 to v1.55.0 and nats-server (tests) v2.14.3 to v2.15.2, and
  with them golang.org/x/crypto v0.53.0 to v0.58.0 and klauspost/compress
  v1.18.6 to v1.20.3. That clears GO-2026-5841, GO-2026-6303, GO-2026-6354
  and GO-2026-6355 from the module graph; govulncheck found none of them
  called from this module. GO-2026-5932 (x/crypto) has no tagged fix yet.

## [nats/0.2.0] - 2026-07-27

JetStream adapter for reliable cross-instance delivery.

### Added
- `NewJetStream` publishes each update into a persistent file-backed JetStream
  stream and consumes it with a JetStream ordered consumer that transparently
  recreates itself and resumes from its pinned start sequence across a NATS
  reconnect or a JetStream server restart, so a transient outage does not
  silently stop delivery the way core NATS can. No-loss is bounded by the
  stream's retention (`WithJSMaxAge`, default 10m); beyond it the shared Store
  backfills on the next document load. Duplicates from a consumer reset are
  safe, because ygo applies are idempotent and commutative. Options:
  `WithJSPrefix`, `WithStreamName`, `WithJSMaxAge`.
- The stream is created once and never updated, so one instance cannot silently
  rewrite a shared stream's configuration; its default name is namespaced by
  the subject prefix, and a colliding name whose subjects do not match fails
  fast.

### Changed
- Adapter documentation corrected: presence/awareness *is* carried over the
  backplane, since payloads are opaque to the adapter.

## [nats/0.1.0] - 2026-07-16

Core NATS backplane adapter.

### Added
- `New(nc, opts...)` fans document updates between ygo server instances over
  NATS, satisfying the `backplane.Backplane` interface. The caller owns the
  connection; `docName` is base64url-encoded into the subject so names
  containing `.`, spaces or the `*`/`>` wildcards cannot break routing, and
  self-publishes are filtered by an instance-origin header.
- `Subscribe` flushes before returning, so the subscription is registered on
  the client's own NATS server before the caller proceeds — the ordering the
  server's subscribe-before-load relies on.
- Delivery is core-NATS at-most-once. Where a dropped delta is unacceptable,
  use `NewJetStream` (v0.2.0) instead.

---

# Nested module: integration/matrix

The Matrix transport is a separate Go module
(`github.com/Deln0r/ygo/integration/matrix`) so that importing ygo does not
pull mautrix and its transitive tree into a build that only wants the CRDT. It
is versioned independently of ygo itself.

## [matrix/0.1.4] - 2026-12-15

Dependencies only; no change in the transport. Requires ygo v1.30.0, as
before.

### Changed
- mautrix v0.32.0 to v0.33.0, with go.mau.fi/util v0.11.1 (Dependabot #26).

## [matrix/0.1.3] - 2026-12-11

Security: dependencies only; no change in the transport.

### Changed
- golang.org/x/net v0.62.0 to v0.64.0, with golang.org/x/sys v0.50.0 and
  golang.org/x/text v0.44.0. That clears GO-2026-7051 (excessive CPU in IDNA
  processing), which govulncheck found reachable from this module:
  `Transport.Publish` calls mautrix's `SendMessageEvent`, which reaches
  `idna.Profile.ToASCII`.

## [matrix/0.1.2] - 2026-11-03

Dependencies only; no change in the transport.

### Changed
- Requires ygo v1.30.0, up from v1.18.1. A build that adds only this module
  no longer starts from a core without the fixes since 1.18.1 (strings that
  are not valid UTF-8 refused on the wire in 1.26.0, among them, which
  matters for a transport whose input is whatever a room member posts).
- mautrix v0.30.0 to v0.32.0, and with it golang.org/x/net v0.58.0 to
  v0.62.0 and golang.org/x/crypto v0.55.0 to v0.58.0. That clears
  GO-2026-6354, GO-2026-6355, GO-2026-6603, GO-2026-6610, GO-2026-6611,
  GO-2026-6612, GO-2026-6617, GO-2026-6860 and GO-2026-6866 from the module
  graph; govulncheck found none of them called from this module.
  GO-2026-5932 (x/crypto) has no tagged fix yet. The integration tests and
  the convergence demo passed against a real Dendrite with the new mautrix.

## [matrix/0.1.1] - 2026-09-04

Documentation only; no behaviour change.

### Documented
- The untrusted-input section said a bad publisher "cannot deny the room to
  everybody else". That is true of the read path and only of the read path: a
  room member needs no malformed input at all to destroy the document, because
  Yjs deletes are unauthenticated (see the 1.18.1 entry). The module README now
  carries that as a first-class limit - room membership is write access to the
  document - and `SyncResult.Skipped` says which of the two it protects.

## [matrix/0.1.0] - 2026-09-03

Carry ygo updates over a Matrix room, with no ygo server involved.

### Added
- `New(client, roomID)`, `Publish`, `PublishDoc` and `Sync` move whole update
  blobs through a Matrix room as `dev.ygo.update` events. A room is an
  append-only log with neither ordering nor exactly-once delivery, which is the
  delivery model Yjs updates tolerate; the three properties that make it work -
  idempotence, order independence, and holding an early-arriving update pending -
  are pinned by tests in the core module rather than assumed.
- Untrusted-input handling throughout, because room content is written by
  whoever is in the room: `ygo.ValidateUpdate` on both the publish and the read
  path (so an update is decoded strictly and integrated exactly once), responses
  decoded one event at a time so a single event whose `content` is not an object
  costs one event instead of a whole page, a 40,000-byte ceiling on raw updates
  checked before decoding, and `context` observed between events since
  integration is superlinear in the conflicts an update carries.
- History is read backward from the `/sync` `prev_batch` token. An empty page is
  not the end of history (the spec ends pagination by omitting `end`), a
  re-issued pagination token is refused rather than followed forever, a room
  absent from an initial sync is an error instead of a quiet empty success, and
  a timeline marked limited with no `prev_batch` fails rather than truncating
  silently. When `/sync` itself is unusable, pagination falls back to the
  newest page.
- End-to-end-encrypted rooms are refused in both directions (`ErrRoomEncrypted`)
  rather than written to in the clear, which a homeserver accepts without
  complaint.
- Integration tests and a convergence demo run against a real Dendrite in CI on
  every push, alongside a unit suite against a deliberately strict in-process
  double.

### Known limits
Documented in the module README rather than papered over: full-state publishing
hits the Matrix event-size ceiling as a document grows, rooms grow without
compaction and every sync re-reads the whole room, merge cost is quadratic in
conflicting items, a room set to `history_visibility: joined` hands a newcomer a
partial document, redaction makes old and new readers diverge, and federation is
not tested (the compose stack runs a single homeserver).

[1.74.0]: https://github.com/Deln0r/ygo/releases/tag/v1.74.0
[1.73.0]: https://github.com/Deln0r/ygo/releases/tag/v1.73.0
[1.72.0]: https://github.com/Deln0r/ygo/releases/tag/v1.72.0
[1.71.1]: https://github.com/Deln0r/ygo/releases/tag/v1.71.1
[1.71.0]: https://github.com/Deln0r/ygo/releases/tag/v1.71.0
[1.70.0]: https://github.com/Deln0r/ygo/releases/tag/v1.70.0
[1.69.0]: https://github.com/Deln0r/ygo/releases/tag/v1.69.0
[1.68.1]: https://github.com/Deln0r/ygo/releases/tag/v1.68.1
[1.68.0]: https://github.com/Deln0r/ygo/releases/tag/v1.68.0
[1.67.1]: https://github.com/Deln0r/ygo/releases/tag/v1.67.1
[1.67.0]: https://github.com/Deln0r/ygo/releases/tag/v1.67.0
[1.66.0]: https://github.com/Deln0r/ygo/releases/tag/v1.66.0
[1.65.0]: https://github.com/Deln0r/ygo/releases/tag/v1.65.0
[1.64.1]: https://github.com/Deln0r/ygo/releases/tag/v1.64.1
[1.64.0]: https://github.com/Deln0r/ygo/releases/tag/v1.64.0
[1.63.0]: https://github.com/Deln0r/ygo/releases/tag/v1.63.0
[1.62.0]: https://github.com/Deln0r/ygo/releases/tag/v1.62.0
[1.61.0]: https://github.com/Deln0r/ygo/releases/tag/v1.61.0
[1.60.0]: https://github.com/Deln0r/ygo/releases/tag/v1.60.0
[1.59.0]: https://github.com/Deln0r/ygo/releases/tag/v1.59.0
[1.58.1]: https://github.com/Deln0r/ygo/releases/tag/v1.58.1
[1.58.0]: https://github.com/Deln0r/ygo/releases/tag/v1.58.0
[1.57.1]: https://github.com/Deln0r/ygo/releases/tag/v1.57.1
[1.57.0]: https://github.com/Deln0r/ygo/releases/tag/v1.57.0
[1.56.1]: https://github.com/Deln0r/ygo/releases/tag/v1.56.1
[1.56.0]: https://github.com/Deln0r/ygo/releases/tag/v1.56.0
[1.55.0]: https://github.com/Deln0r/ygo/releases/tag/v1.55.0
[1.54.0]: https://github.com/Deln0r/ygo/releases/tag/v1.54.0
[1.53.0]: https://github.com/Deln0r/ygo/releases/tag/v1.53.0
[1.52.0]: https://github.com/Deln0r/ygo/releases/tag/v1.52.0
[1.51.0]: https://github.com/Deln0r/ygo/releases/tag/v1.51.0
[1.50.0]: https://github.com/Deln0r/ygo/releases/tag/v1.50.0
[1.49.0]: https://github.com/Deln0r/ygo/releases/tag/v1.49.0
[1.48.1]: https://github.com/Deln0r/ygo/releases/tag/v1.48.1
[1.48.0]: https://github.com/Deln0r/ygo/releases/tag/v1.48.0
[1.47.1]: https://github.com/Deln0r/ygo/releases/tag/v1.47.1
[1.47.0]: https://github.com/Deln0r/ygo/releases/tag/v1.47.0
[1.46.0]: https://github.com/Deln0r/ygo/releases/tag/v1.46.0
[1.45.0]: https://github.com/Deln0r/ygo/releases/tag/v1.45.0
[1.44.0]: https://github.com/Deln0r/ygo/releases/tag/v1.44.0
[1.43.0]: https://github.com/Deln0r/ygo/releases/tag/v1.43.0
[1.42.0]: https://github.com/Deln0r/ygo/releases/tag/v1.42.0
[1.41.1]: https://github.com/Deln0r/ygo/releases/tag/v1.41.1
[1.41.0]: https://github.com/Deln0r/ygo/releases/tag/v1.41.0
[1.40.0]: https://github.com/Deln0r/ygo/releases/tag/v1.40.0
[1.39.0]: https://github.com/Deln0r/ygo/releases/tag/v1.39.0
[1.38.0]: https://github.com/Deln0r/ygo/releases/tag/v1.38.0
[1.37.0]: https://github.com/Deln0r/ygo/releases/tag/v1.37.0
[1.36.0]: https://github.com/Deln0r/ygo/releases/tag/v1.36.0
[1.35.0]: https://github.com/Deln0r/ygo/releases/tag/v1.35.0
[1.34.0]: https://github.com/Deln0r/ygo/releases/tag/v1.34.0
[1.33.0]: https://github.com/Deln0r/ygo/releases/tag/v1.33.0
[1.32.0]: https://github.com/Deln0r/ygo/releases/tag/v1.32.0
[1.31.0]: https://github.com/Deln0r/ygo/releases/tag/v1.31.0
[1.30.0]: https://github.com/Deln0r/ygo/releases/tag/v1.30.0
[1.29.0]: https://github.com/Deln0r/ygo/releases/tag/v1.29.0
[1.28.0]: https://github.com/Deln0r/ygo/releases/tag/v1.28.0
[1.27.0]: https://github.com/Deln0r/ygo/releases/tag/v1.27.0
[1.26.0]: https://github.com/Deln0r/ygo/releases/tag/v1.26.0
[1.25.0]: https://github.com/Deln0r/ygo/releases/tag/v1.25.0
[1.24.0]: https://github.com/Deln0r/ygo/releases/tag/v1.24.0
[1.23.0]: https://github.com/Deln0r/ygo/releases/tag/v1.23.0
[1.22.0]: https://github.com/Deln0r/ygo/releases/tag/v1.22.0
[1.21.0]: https://github.com/Deln0r/ygo/releases/tag/v1.21.0
[1.20.1]: https://github.com/Deln0r/ygo/releases/tag/v1.20.1
[1.20.0]: https://github.com/Deln0r/ygo/releases/tag/v1.20.0
[1.19.0]: https://github.com/Deln0r/ygo/releases/tag/v1.19.0
[1.18.1]: https://github.com/Deln0r/ygo/releases/tag/v1.18.1
[1.18.0]: https://github.com/Deln0r/ygo/releases/tag/v1.18.0
[1.17.0]: https://github.com/Deln0r/ygo/releases/tag/v1.17.0
[1.16.0]: https://github.com/Deln0r/ygo/releases/tag/v1.16.0
[1.15.0]: https://github.com/Deln0r/ygo/releases/tag/v1.15.0
[1.14.0]: https://github.com/Deln0r/ygo/releases/tag/v1.14.0
[1.13.0]: https://github.com/Deln0r/ygo/releases/tag/v1.13.0
[1.12.0]: https://github.com/Deln0r/ygo/releases/tag/v1.12.0
[1.11.0]: https://github.com/Deln0r/ygo/releases/tag/v1.11.0
[1.10.0]: https://github.com/Deln0r/ygo/releases/tag/v1.10.0
[1.9.0]: https://github.com/Deln0r/ygo/releases/tag/v1.9.0
[1.8.0]: https://github.com/Deln0r/ygo/releases/tag/v1.8.0
[1.7.0]: https://github.com/Deln0r/ygo/releases/tag/v1.7.0
[1.6.1]: https://github.com/Deln0r/ygo/releases/tag/v1.6.1
[1.6.0]: https://github.com/Deln0r/ygo/releases/tag/v1.6.0
[1.5.0]: https://github.com/Deln0r/ygo/releases/tag/v1.5.0
[1.4.0]: https://github.com/Deln0r/ygo/releases/tag/v1.4.0
[1.3.0]: https://github.com/Deln0r/ygo/releases/tag/v1.3.0
[1.2.0]: https://github.com/Deln0r/ygo/releases/tag/v1.2.0
[1.1.0]: https://github.com/Deln0r/ygo/releases/tag/v1.1.0
[1.0.1]: https://github.com/Deln0r/ygo/releases/tag/v1.0.1
[1.0.0]: https://github.com/Deln0r/ygo/releases/tag/v1.0.0
[0.10.0]: https://github.com/Deln0r/ygo/releases/tag/v0.10.0
[0.9.0]: https://github.com/Deln0r/ygo/releases/tag/v0.9.0
[redis/0.1.0]: https://github.com/Deln0r/ygo/releases/tag/server/backplane/redis/v0.1.0
[nats/0.2.4]: https://github.com/Deln0r/ygo/releases/tag/server/backplane/nats/v0.2.4
[nats/0.2.3]: https://github.com/Deln0r/ygo/releases/tag/server/backplane/nats/v0.2.3
[nats/0.2.2]: https://github.com/Deln0r/ygo/releases/tag/server/backplane/nats/v0.2.2
[nats/0.2.1]: https://github.com/Deln0r/ygo/releases/tag/server/backplane/nats/v0.2.1
[nats/0.2.0]: https://github.com/Deln0r/ygo/releases/tag/server/backplane/nats/v0.2.0
[nats/0.1.0]: https://github.com/Deln0r/ygo/releases/tag/server/backplane/nats/v0.1.0
[matrix/0.1.4]: https://github.com/Deln0r/ygo/releases/tag/integration/matrix/v0.1.4
[matrix/0.1.3]: https://github.com/Deln0r/ygo/releases/tag/integration/matrix/v0.1.3
[matrix/0.1.2]: https://github.com/Deln0r/ygo/releases/tag/integration/matrix/v0.1.2
[matrix/0.1.1]: https://github.com/Deln0r/ygo/releases/tag/integration/matrix/v0.1.1
[matrix/0.1.0]: https://github.com/Deln0r/ygo/releases/tag/integration/matrix/v0.1.0
