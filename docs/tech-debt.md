# Tech debt

> Items intentionally deferred or acknowledged as incomplete during initial implementation. Each entry says what, why, when to address, and where in the source to find the relevant code or upstream reference. Update as items are resolved or new ones are accumulated.

## Block layer

### Item.Splice does not rewrite parent.Branch.Map for map-key tail items (resolved)

- **Resolved by:** `Item.Splice` makes the right half its key's winner when the split item was (yjs `splitItem`), and `Item.TrySquash` points the map at the merged item when it absorbs the winner (yjs `tryToMergeWithLefts`). Both had been left from the time `Branch` was a stub, and both broke convergence: a merged winner left the map on an item no longer in the store, so replicas diverged for good; a split winner made the next local `Set` lose to the key's history (`TestMap_WinnerAfterMerge`, `TestMap_WinnerAfterSplit`, yjs bytes).

### Item.Repair pass not implemented (partially mitigated)

- **Where:** missing helper in `internal/block`.
- **What:** yrs's `Item::repair(store)` (`block.rs:1368-1431`) runs before integrate during update apply. It resolves the new item's `Left` from `Origin` (via `MaterializeCleanEnd`), `Right` from `RightOrigin` (via `MaterializeCleanStart`), and fixes up an Unknown parent by inheriting from a resolved neighbour.
- **Mitigation today:** types-layer constructors inline the Origin → Left resolution they need (`Map.Set` reads `branch.Map[key]` directly to compute Origin). No standalone Repair helper exists.
- **When to address:** with the V1 update decoder layer, where incoming items arrive with raw Origin / RightOrigin IDs and need full pre-integrate resolution including parent-Unknown inheritance.

### Item.Integrate offset > 0 path stubbed

- **Where:** `internal/block/integrate.go` `Item.Integrate` first branch.
- **What:** when `Update.integrate` applies an item whose first `offset` clocks are already known locally (the suffix is the actual delta), yrs trims the item's left side via `get_item_clean_end` + `materialize` + `Content.splice` (`block.rs:569-583`). We return false without doing this.
- **Impact today:** none — no caller uses offset > 0 yet.
- **When to address:** with the V1 update decoder, which is the only producer of partial-offset integrates.

### Item.Integrate Named/ID parent resolution (resolved)

- **Was:** updates carrying ParentNamed or ParentID silently dropped.
- **Resolved by:** Repair handles all three parent kinds. ParentNamed via `ctx.GetOrCreateBranch`. ParentID via lookup of the parent Item, extraction of its embedded Branch from KindType Content (see `internal/block/repair.go`). Items whose ParentID points at an unseen clock queue in `encoding.Pending` and integrate on the next Apply that satisfies the dependency (proven by `TestNested_OutOfOrderApply_DrainsViaPending`).

### Item.Integrate Move/Subdoc/Weak/Format integrations not handled

- **Where:** `internal/block/integrate.go` `Item.Integrate` content-switch.
- **What:** yrs's integrate handles five content-specific paths (`block.rs:786-818`):
  - `KindMove`: re-integrates left+right moved ranges if they share a Move pointer.
  - `KindDoc`: registers child subdoc, emits `subdocs.added` / `loaded`.
  - `KindFormat`: sets `Branch.HasFormatting` (yjs `ContentFormat.integrate` sets `_hasFormatting` and drops the search markers; ygo keeps its markers for positions and walks from the start for text inserts).
  - `KindType`: weak-link source materialization (only with `weak` feature).
  - Weak-link inheritance from left when overriding map-key.
  We handle only the `KindDeleted` case (set FlagDeleted) and skip the rest.
- **When to address:** Move post-MVP; Subdoc post-MVP; Weak post-MVP.

### Subdocuments get their own client ID (resolved)

- **Was:** a subdocument drew its own random client ID where yjs gives an added subdocument its parent's (`subdoc.clientID = doc.clientID` in `cleanupTransactions`).
- **Resolved by:** the end of the commit that adds a reference gives its handle the parent's client ID, after a remote collision's new ID (subdocument-event fixtures, scenario `receiver-shares-the-writers-id`).
### TransactionMut.changedTypes drops the parent_sub dimension

- **Where:** `internal/doc/transaction.go` `TransactionMut.AddChangedType` and `changedTypes` field.
- **What:** yrs records `(parent, parent_sub)` pairs so observers can fire per-map-key. Our map drops `parent_sub` and only keys by `*Branch`, so observer dispatch will conflate map-key changes that happen in the same transaction.
- **Impact today:** none — no observers exist.
- **When to address:** with the observer subsystem. Restructure to `map[*Branch]map[string]struct{}` (nil sub-key for positional changes) or a `[]changeRecord` slice.

### TransactionMut.deletedIDs is too narrow for the wire delete set (resolved)

- **Was:** the transaction recorded deleted item IDs only, losing their lengths, so no wire delete set could be built from it.
- **Resolved by:** `TransactionMut.DeletedRanges` records `(ID, Len)` at each `Delete`, before squash can merge the tombstone with a neighbour; content that arrives already deleted (`ContentDeleted`) goes through `Delete` too, as yjs `ContentDeleted.integrate` adds it to the delete set. `EncodeTransactionUpdate` builds the per-transaction delete set from it, and the UndoManager captures from it.

## Types layer (Map and beyond)

### Observer subsystem: XML-type events not yet wired (resolved)

- **Was:** XmlFragment and XmlElement had no `Observe` or `ObserveDeep`, Text had no `ObserveDeep`, and an XML node's change reached a deep observer above it as a MapEvent (attributes) or an ArrayEvent (children), the child change lost when both changed.
- **Resolved by:** `XmlEvent` (yjs YXmlEvent: child delta, attribute keys, childListChanged, attributesChanged), `Observe`/`ObserveDeep` on XmlFragment and XmlElement, `Text.ObserveDeep`; 7 deep-event scenarios from yjs 13.6.33 and the differential fuzzer observing the XML root. gomobile's listeners have their own entry ("No XML change listeners in the mobile SDK").

### Map.Get value extraction handles only Any/String/Binary

- **Where:** `internal/types/map.go` `extractValue`.
- **What:** the user-visible value for `Map.Get(key)` is unpacked from `Content`. We handle `KindAny` (returning `Anys[0]`), `KindString` (returning `Str`), and `KindBinary` (returning `Bytes`). yrs additionally supports `KindEmbed`, `KindType` (nested shared types), `KindDoc` (subdocs), and the `Out`/`Value` enum dispatch.
- **When to address:** with Array, Text, and the typed `Any` replacement (covered separately under "Any type is a placeholder"). Map gets its full value coverage as a free side-effect.

### Map.Len is O(N) over branch.Map

- **Where:** `internal/types/map.go` `Map.Len`.
- **What:** `Len` iterates the entire `branch.Map` skipping tombstoned entries. yrs has a TODO at `map.rs:158` about caching live-count on the Branch; we'd inherit that optimization for free if/when Branch grows the cache.
- **When to address:** if benchmarks show Len in hot paths.

### Array / Text position resolution search-marker cache (resolved)

- **Was:** every Insert / Delete walked `branch.Start` linearly to translate a user-facing index into a `*Item`. O(N) per op; B4 real-world LaTeX trace (259,778 edits) took ~84 s vs yrs's sub-10 s.
- **Resolved by:** `internal/block/search_marker.go` adds a bounded-LRU per-branch marker cache (cap 80, matching yrs's INTERNALS.md sweet spot). Each marker stores `(item, user-facing-index, timestamp)`. `Array.findInsertPosition` and `Text.findTextPosition` consult `branch.Markers.Nearest(idx)` and walk forward from the closest marker instead of from `branch.Start`. `Insert` / `Delete` call `ShiftAfter` / `ShrinkAfter` to keep marker indices accurate as positions move. `Item.Integrate` invalidates positional markers on its parent to handle the remote-apply path (which doesn't go through the local API and would otherwise leave markers stale).
- **Impact:** B4 dropped 84 s → 10.5 s (**8× speedup**); within ~1.1× of yrs published numbers. Random-position B1.4 / B1.5 / B1.11 each gained ~30-35%. Prepend-only workloads (B1.3, B1.10) regressed ~10-60% in absolute time (sub-1 ms scale) — markers cost a tiny bookkeeping overhead they can't recoup because idx=0 short-circuits the marker path. Acceptable trade.
- **Since 1.38.0:** the invalidation on every `Integrate` (and on every commit-time merge) left at most one marker, which a Backspace dropped, so B4 had drifted to ~20 s. Local inserts now go through `Item.IntegrateTracked`, which keeps the markers; `ShiftAfter` and `ShrinkAfter` keep them exact, commit-time merging moves them (`MarkerList.Absorbed`), and a lookup walks left from a marker past its target. Remote updates and undo steps still drop them (`InvalidatePositionalMarkers`). B4 takes 0.85 s.

### Array.Range value extraction handles only Any/String/Binary

- **Where:** `internal/types/array.go` `extractValueAt`.
- **What:** same shape as Map's `extractValue`. KindEmbed / KindType (nested types) / KindDoc (subdocs) / KindMove return nil on Get/Range.
- **When to address:** with the respective subsystems (nested-type construction, subdocs, Y.Array.move).

### Array.Move not implemented (Y.Array.move equivalent)

- **Where:** missing on `internal/types/array.go`.
- **What:** Y.Array supports `move(srcIdx, dstIdx)` to relocate an element. yrs implements via the ContentMove variant; we do not encode/decode/integrate Move at all.
- **When to address:** post-MVP per ROADMAP. Pre-conditions: ContentMove encode/decode in encoding layer, Move integration in Item.Integrate (deferred per integrate.md).

### Text rich-text formatting (resolved)

- **Was:** Text supported only plain-text Insert/Delete/String/Length. No format markers, no embeds, no Quill-style delta API.
- **Resolved by:** `internal/types/text_format.go` ships `Text.InsertWithAttributes(idx, str, attrs)`, `Text.Format(idx, len, attrs)`, `Text.InsertEmbed(idx, value)`, `Text.Range(fn)`, `Text.ToDelta()`, `Text.ApplyDelta(ops)`. KindFormat and KindEmbed wire format wired into `internal/encoding/content_codec.go` (note: both use `writeJSON = varstring(JSON.stringify(v))` per yjs UpdateEncoder.js, NOT lib0 Any). Tests cover open/close markers, format on existing range, attribute-clearing, embeds in delta, cross-client convergence, ApplyDelta dispatch over insert/retain/delete/embed/attrs, ToDelta→ApplyDelta round-trip.

### Text.Range / Text iteration not implemented

- **Where:** missing on `internal/types/text.go`.
- **What:** Map and Array expose `Range(fn)`; Text only exposes `String()` for full read. A streaming `Text.Range(fn func(chunk string, attrs *Attrs) bool)` would let observers / encoders iterate per-Item segments without materializing the full string.
- **When to address:** with rich-text formatting (rich-text Range yields chunks plus current attrs).

### Text Insert / Delete walk text content twice on mid-block hit

- **Where:** `internal/types/text.go` `findTextPosition`.
- **What:** when index lands inside a String item we call `Content.Len(KindString)` (which calls `utf16.Length` → walks the string) AND, immediately after the split point check, `Store.SplitBlock` → `Item.Splice` → `Content.splitString` → `utf16.SplitAt` (which calls `utf16.ByteOffset` → walks again). Two O(N) walks per split.
- **Why deferred:** premature; falls out of the broader storage-layout decision above.
- **When to address:** with the storage layout benchmark.

### Shared types embedded in a text are invisible to Range and ToDelta (resolved)

- **Was:** a shared type inserted into a text (yjs allows a Y.Map as an embed) counted in `Length` but `Range` skipped `KindType` items, so `ToDelta` left it out: yjs text "ab" with a map embedded at index 1 gives "a", the map, "b", and ygo gave "ab".
- **Resolved by:** `Range` and `ToDelta` give the type as an embed (`ChunkEmbed`, `DeltaOp.Embed`), as yjs `toDelta`, and `Text.ObserveDeep` reports changes inside it (deep-event fixtures, scenario `text-embedded-types`).
- **Remaining:** ygo still has no local API to embed a shared type in a text (`InsertEmbed` takes Any values), and `ApplyDelta` does not take a shared type as an embed.

### No XML change listeners in the mobile SDK (resolved)

- **Resolved by:** `XmlChangeListener` / `XmlDeepChangeListener` on `XmlFragment` and `XmlElement` (the core's XmlEvent as JSON, inserted subtrees as snapshots), and subdocuments in gomobile (`NewDocWithOptionsJSON`, `SetSubdoc` / `InsertSubdoc` / `GetSubdoc`, `ObserveSubdocs`).
- **Remaining:** `Meta` given as JSON is written with sorted object keys. (A plain `Text`'s embedded shared types, and the types nested in a Map or Array, got a deep listener, `DeepChangeListener`; the next entry says what it cannot give.)

### gomobile: the content of a type embedded in a text cannot be read

- **Where:** `gomobile/observe.go`, `gomobile/types.go`.
- **What:** a Y.Map or Y.Array a peer embedded in a text (yjs `ytext.insertEmbed(i, new Y.Map())`) is `{"insert":null}` in the text's listeners, as every listener renders a shared type, and gomobile has no accessor that reaches it (a Map's and an Array's nested types have `GetMap` / `GetArray` / `GetText`). The deep listener reports later changes inside it with its UTF-16 index as the path, so an app sees those changes but not the content the type had when it was embedded. gomobile cannot embed a shared type either (nor can the core: "Shared types embedded in a text are invisible to Range and ToDelta", Remaining).
- **When to address:** when a mobile app needs a peer's embedded types: an accessor by UTF-16 index (`Text.GetEmbeddedMap(index)` and the like), or a snapshot of the embed in the delta in a form a plain object embed cannot be mistaken for.

### gomobile methods with a uint64 are not bound (resolved)

- **Was:** gobind cannot export a uint64 parameter or result, so Swift and Kotlin did not see `NewDocWithClientID`, `Doc.ClientID`, `NewAwareness`, `Awareness.ClientID` and `Client.ClientID`: an app could not read the document's client ID or make a document or Awareness with a fixed one. Found by the bindings test (bind_api_test.go) on 11 Dec 2026.
- **Resolved by:** int64 forms of each (`NewDocWithClientID64`, `Doc.ClientID64`, `NewAwarenessWithClientID64`, `Awareness.ClientID64`, `Client.ClientID64`); a client ID a JavaScript peer reads has at most 53 bits.
- **Remaining:** the uint64 forms stay Go-only (gomobile/bind-skips.txt). The getters give -1 for an ID above 2^63-1, which only those Go-only constructors make. The Swift initializers gobind makes from the constructors return nil without the error's text; the function forms report it.

### The Matrix transport's Go 1.26 floor holds mautrix at 0.33.0 (checked 25 Dec 2026)

- **Where:** `integration/matrix/go.mod`, `.github/dependabot.yml`.
- **What:** mautrix 0.34.0 declares Go 1.26 but imports `encoding/json/v2` and `encoding/json/jsontext` with no build constraint; Go 1.26 builds those only with `GOEXPERIMENT=jsonv2` (Go 1.27 has them). With it, the transport stops building for a user on Go 1.26, which its go.mod allows; CI passed on the update only because it runs Go 1.27. The module stays on 0.33.0, and Dependabot ignores 0.34.0 and later.
- **When to address:** when the transport's Go floor goes to 1.27 (a maintainer's decision), or when a mautrix release builds on Go 1.26 again.

### The core's Go 1.23 floor holds coder/websocket at 1.8.15

- **Where:** `go.mod` (core), `.github/dependabot.yml`.
- **What:** coder/websocket 1.8.16 (December 2026) declares Go 1.26; taking it would raise the core's documented floor of Go 1.23 (CI's Go 1.23 leg runs with `GOTOOLCHAIN=local` and would refuse it). The core stays on 1.8.15, and Dependabot ignores 1.8.16 and later for it. The modules that already need Go 1.26 (yserve, gomobile, through persist/sqlite) take 1.8.16, so the server and client run on it there; their tests and the core's server, client and protocol tests pass against it (checked with a temporary modfile, 13 Dec 2026). 1.8.16 cuts a close reason to 123 bytes and sends a code outside 1000-1003, 1007-1014 and 3000-4999 as an internal error; the server already fits reasons to 123 bytes and uses standard codes only.
- **When to address:** when the core's Go floor goes up (a maintainer's decision), or when a 1.8.x security fix needs Go 1.26: then the floor is raised, the ignore removed and the README's Go line changed.

### iOS CI: what it does not cover

- **Where:** CI job `gomobile-ios`, `gomobile/swift/check.sh`.
- **What:** the Swift tests run on an iOS simulator; for a device the tests are only built and linked (no device on the runner). Listener calls that start on Go's own goroutines (what `Client` receives over the network) are not exercised from Swift: that needs a server the simulator can reach. A new simulator's first boot takes about 6 minutes on the runner (10 are allowed), most of the job's 11.
- **When to address:** a device farm if a device-only failure shows up; a local `yserve` started by the job for the `Client` path.

### XmlElement.ToString lower-cases tags without context

- **Where:** `XmlElement.ToString`.
- **What:** it uses `strings.ToLower`; yjs uses `toLocaleLowerCase`, which applies contextual rules such as the Greek final sigma (`ΟΣ` gives `ος` in yjs, `οσ` here). ASCII tag names, which is what HTML and editor schemas use, come out the same.
- **When to address:** if a document uses non-ASCII tag names.

## Encoding layer (V1 wire format)

### StateVector / IdSet have no JS Yjs cross-language byte-equality fixtures

- **Where:** `internal/encoding/state_vector_test.go`, `idset_test.go` — only Go round-trip tests today.
- **What:** lib0 fixtures pass byte-equality with JS lib0 directly. SV and IdSet encode call lib0 primitives, so the per-byte arithmetic is correct, but we have not run a JS-encodes / Go-decodes round-trip against actual JS Yjs output.
- **Why this is a real gap, not a paranoia:** per `update-v1.md` gotcha 1, sort direction asymmetry is the easiest place to silently produce bytes JS Yjs rejects. Our determinism choice (sort ascending) matches yrs's BTreeMap iteration for IdSet but differs from JS Yjs's HashMap insertion order for StateVector. Decoding either way works (varuint-pair list is order-independent on read); encoding direction matters only for byte-equality, which is what fixtures would catch.
- **When to address:** with the Update encode/decode commit. Once Update bytes round-trip against JS Yjs, SV and IdSet are exercised end-to-end through real wire updates and the gap closes naturally.

### Update encode / decode partial — no slicing at SV boundary (resolved 2026-10-01)

- **Was:** `EncodeDiff` / `EncodeDiffV2` dropped cells the remote fully knew but wrote the boundary cell whole. Marked low priority in May; commit-time squash (June) then merged a writer's appends into one growing cell, so every "incremental" diff carried the writer's whole history: 27 bytes growing to 1720 over 200 appends, measured by a third-party evaluation that chose the other Go port for it.
- **Resolved by:** `writeClientsStructs` (`internal/encoding/update.go`, V2 twin in `update_v2.go`), the yjs `writeStructs` algorithm: per client the header clock is `max(remoteClock, first cell start)`, found with `FindPivot`, and the first cell is written from that offset (`encodeCellFrom` / `itemFrom`: a copy whose origin is the clock before the cut and whose content drops the prefix; a GC run shortened by the offset). `Doc.OnUpdate` / `OnUpdateV2` reuse it from the transaction's start state. Byte-identical to `Y.encodeStateAsUpdate(doc, sv)` / V2 for every state vector on a grid over each scenario's clocks, including inside a surrogate pair and inside a collected run (`testdata/update-event-fixtures.json`).

### Update-event divergences (all resolved in 1.48.0)

- **Where:** `knownUpdateEventDivergences` in `update_event_fixture_test.go`.
- **What:** none left. The last pin, `insert-into-root-typed-after-formatting` (a root typed after formatted text arrived inserts as a formatted text), went in 1.48.0 (entry of that name below); the map stays, empty, for the next one, and the update-event set now counts in the README totals.
- **Resolved since:** deleting a nested type now deletes the items inside it (`deleteTypeContent`, yjs `ContentType.delete`) and undo restores it (October 2026, three pins removed). With it came the rest of yjs's model for nested types: the UndoManager captures only when a type in scope that still exists changed (yjs `changedParentTypes`), keeps the ancestors of what it keeps and releases them when steps are dropped, before it keeps a new step's deletions and, for `Clear`, before the next transaction body, handler or GC can keep or collect an item (`keepItem`, `clearUndoManagerStackItem`, `doc.QueueUnderLock`), restores into a parent's live copy and rechecks scope there (`redoItem`, `popStackItem`), restores before it deletes and in the order clients first deleted, counting the whole transaction as yjs does, with remote updates applied blocks first and clients from the highest ID down as yjs reads them, deletes a map's keys in the order they were first set (`Branch.MapOrder`, yjs `_map`), ends the capture group on undo (`stopCapturing`), and a collected type drops its references to its old items (`ContentType.gc`). Later in October the kept-tombstone pin went too: kept items merge as yjs `Item.mergeWith` merges them (carrying `keep`), and undo cuts the items it restores at the step's range ends (yjs `iterateStructs`), so a merged tombstone is never restored beyond what a step deleted. The non-merge had not only cost structs: text typed right after a restored copy stayed apart from it, and undoing the original insertion left that text where yjs deletes it (scenarios `undo-insertion-merged-into-restored-copy`, `undo-array-restored-copy-merge`).
- **Resolved since (1.29.0):** the format cleanup after a remote transaction (`cleanupYTextAfterTransaction`, `internal/types/text_cleanup.go`) runs as yjs runs it: a local transaction with origin nil, opened after the remote transaction's after-transaction handlers and before its GC, whose update follows the remote one; the `concurrent-formatting` pin is gone and 16 scenarios cover the cleanup (three peers, different keys, an inner gap it does not reach, the contextless path, a deleted marker calling for the full cleanup, both client orders of a mixed delete, deletions walked in the order the transaction made them, two texts, an untyped root that runs no cleanup and one the cleanup reaches, a root typed late, an XmlText, undo with and without grouping, redo cleared).
- **Resolved since (1.30.0):** an update's blocks integrate by dependency stack, as yjs integrateStructs does (`integrateStack`, `internal/encoding/pending.go`); the pins `undo-keys-from-dependent-blocks` and `cleanup-deletions-from-dependent-blocks` are gone (entry "An update's blocks integrate in passes" below).

### Text deltas do not clean up formatting as yjs's delta getter does (resolved in 1.46.0)

- **Was:** yjs computes `YTextEvent.delta` lazily, in a transaction of its own, and deletes format markers it finds redundant while it does (YText.js 655-852). ygo built a delta when the event was first given to an observer, without side effects, so its documents matched a yjs document in which no observer reads a delta. Where a yjs observer reads one (y-quill, Lexical's binding), the receiver deleted a different marker: for two peers bolding the same character, yjs's getter deletes the duplicate, ygo's after-transaction cleanup deleted the first.
- **Resolved by:** `(*TextEvent).ReadDelta()` is the getter: its first call per event (shared with the copies deep observers get) during the delivering commit opens a follow-up transaction, local with origin nil, deleting or not, which deletes the markers the walk finds redundant (an added marker equal to the attribute in effect, an older one equal to the attribute an added one set). `Commit` runs follow-ups in the order they were opened, as yjs cleans up `transactionCleanups`: the getter's, then the format cleanup, then those their observers open, each after the doc's queued work. A follow-up of the UndoManager's own Undo / Redo transaction counts as undoing / redoing, as yjs's flags make it. The `Delta` field is unchanged and has no side effects; it is the delta when the event is first given out (its walk steps over the markers the getter deletes), `ReadDelta`'s is computed at the first call, as the getter's is, and the two agree when nothing changed the text in between. A Text or XmlText with changed attributes gets a `TextEvent` with `Keys`, as yjs always builds a `YTextEvent` (it got a `MapEvent`, which `Text.Observe` dropped). gomobile `Text.ObserveChanges` reads through `ReadDelta`. Fixtures: `testdata/event-delta-fixtures.json`.
- **Remaining:** (1) `ReadDelta` after the delivering commit deletes nothing; yjs would open a transaction of its own. (2) An observer reading only `Delta` behaves as a yjs observer that never reads `event.delta`. (3) yjs's `getXmlFragment` (and `getArray`) runs an empty transaction when it types a root (its prelim insert); ygo's constructors do not. (4) `ReadDelta` mutates the document from the goroutine that calls it; called from another goroutine while the commit runs, it races with the commit (Go has no way to tell the committing goroutine).

### A root typed after formatted text arrived inserts as a formatted text (resolved in 1.48.0)

- **Was:** a format marker that integrates into a type turns its search markers off (yjs `ContentFormat.integrate` sets `_searchMarker = null`); after that, inserts walk from the start and collect the attributes in effect. A root that receives formatted text while nothing has read it as text holds the markers in a placeholder; `Doc.get` then builds a fresh YText with search markers on, so until the next format marker integrates into it, a yjs insert without attributes, an embed without attributes and a delete start at a search marker with no attributes in effect and collect only those of the markers they pass from there. Which markers exist decides the result (an earlier insert's marker makes the next insert bold, an undo or a remote update clears them, `findMarker` steps back over items of one client with consecutive clocks). ygo walked from the start, so text appended after bold text came out bold where yjs wrote it plain, and a delete of the last bold character kept the closing marker yjs deletes. It met every document that receives formatted text before its root is read as text: `persist.LoadDoc`, a client that syncs before the app reads the root, `RestoreSnapshot`.
- **Resolved by:** `Branch.LateText` (typed Text or XmlText, `HasFormatting` without `FormattedText`) selects yjs's path in `Text.Insert`, `Delete` and `insertContent`: `findPosition` / `findNextPosition` from a marker of `Branch.TextMarkers` (`internal/block/text_markers.go`, a port of `findMarker`, `markPosition`, `overwriteMarker`, `updateMarkerChanges` and the `mergeWith` repoint, with `FlagMarked` as `Item.marker`). `insertText` and `deleteText` keep the list in step (so `ApplyDelta` does too), `squashItems` repoints it on a merge, a split leaves the flag on the left half, a format item ends the state (`TextMarkers = nil`), a remote transaction clears each changed type's list as the commit dispatches its events (`dispatchEvents`, yjs `_callObserver`) and an undo step those it changed positionally (`ClearPositionalTextMarkers`, yjs `popStackItem`), both keeping the items' flags. Texts typed before their formatting and texts without format items keep their paths byte for byte. Fixtures: 28 late-root scenarios in `testdata/update-event-fixtures.json` and the marker list itself after every op in `testdata/search-marker-fixtures.json`.
- **Remaining:** `InsertEmbed` of an empty string still inserts nothing in every state, where yjs writes a zero-length item (and, in a root typed late, leaves a marker). The cost of yjs's path is yjs's: `findMarker` steps back over a run of one client's consecutive items, so a long sequential typing streak in one transaction costs O(run) per insert in a root typed late, as it does in yjs.

### An update's blocks integrate in passes, not by following dependencies (resolved in 1.30.0)

- **Was:** `Pending.integrateAll` took clients from the highest ID down, as yjs integrateStructs does, but skipped a block that waited on another client's block of the same update and took it in the next pass, where yjs follows into that client at once. The order of the transaction's deletions, of the map keys it set first and of the types it changed first could then differ, and with it the order undo restored a tracked update's deletions in, the order deleting a map walked its keys, what the format cleanup deleted and the order of observer events.
- **Resolved by:** `integrateStack`, a port of integrateStructs: a block waiting on a client the update still has blocks of goes on a stack and that client's next block is taken, until the one waited on integrates; a hole in its own client, or a wait on an update that has not come, walls every block on the stack and the rest of their clients. References are checked on the block as decoded, before its known prefix is cut, and a wholly known block with a missing reference still walls. With it came yjs's retry rule (the queue is retried only when the store passes a clock it recorded, `Pending.Missing`), a queue normalized as yjs's merged pending update is (one record per clock range, no Skips), subdocument events in integration order (`IntegrateContext.AddedSubdoc`) and a MissingSV that names the clocks the store has. Seven scenarios cover it (`stack-*`, `pending-real-block-after-a-skip`, `fully-known-block-still-walls`, `partly-known-block-waits-on-its-original-reference`), every scenario now checks the order of changed types per transaction, and every scenario replays as V1, V2 and both by turns.

### Undo does not restore subdocument references (resolved)

- **Was:** undo skipped `ContentDoc` items, so undoing the deletion of a subdocument, or of a map holding one, restored the map without it.
- **Resolved by:** `Content.Copy` gives a KindDoc reference without its handle and without the options yjs never writes, and the restored reference integrates with a new handle built from its written options (yjs `ContentDoc.copy` = `createDocFromOpts`), reported added, and loaded with autoLoad (scenarios `undo-and-redo-a-deletion`, `undo-an-insertion`).
### UndoManager ignores IgnoreRemoteMapChanges

- **Where:** `undo.Options.IgnoreRemoteMapChanges` / `ygo.UndoManagerOptions`.
- **What:** the option is accepted and stored but not used. yjs `ignoreRemoteMapChanges` lets undo restore a map key over a later write from another client (redoItem takes the key's current winner as left instead of giving up); ygo gives up as with the option off, so `Undo` returns false and the remote value stays.
- **When to address:** with the next UndoManager options work; the restore path for map keys is `redoMapItem`.

### GC of a deleted type merges its children's runs further than yjs (resolved in 1.49.0)

- **Was:** `TransactionMut.gcDeleted` merged deleted and GC'd cells from the smallest clock it touched to the end of the client's list (`SquashFrom`). yjs merges only around the transaction's delete set (`tryMergeDeleteSet`), its new structs, and its `_mergeStructs`, so collecting a type whose children were deleted, kept by an UndoManager and released earlier leaves several adjacent GC runs; ygo collapsed them into one (a GC struct of length 5 where yjs writes 2, 1, 1, 1). Peers converged on the same content; the V1/V2 state bytes differed. The same pass, walking to the end of the list on every commit that deleted something, made a transaction per edit take twice yjs's time.
- **Resolved by:** `mergeDeleted` is `tryMergeDeleteSet` over the transaction's sorted and merged delete ranges; `deleteTypeContent` records the already-deleted children it meets (older than the transaction) as merge candidates, as `ContentType.delete` pushes them; the candidates and split halves are the transaction's own (`TransactionMut.mergeStructs`, the store records splits into the transaction that makes them), so a follow-up's candidates wait for its own commit; `squashNewBlocks` is yjs's right-to-left merge of new structs, which can run on into the cells before them (a GC run arriving next to a collected subtree joins it). The merges leave the absorbed cells in place until the pass ends (`MergeSession`, `MergeLeftsDownTo`), so a pass moves the list once. Fixtures: 12 `gc-runs-*` update-event scenarios. A transaction per edit now takes 0.7 times yjs's time on B4.

### Pending queue corner cases (resolved in 1.43.0)

- **Was:** When the queue held two encodings of the same clocks (a live item, then the same clocks as ContentDeleted / GC from a later diff), yjs's merged pending update kept the later encoding and ygo the first; the delete set then left the same document, but with GC off ygo kept a deleted type and its child where yjs had ContentDeleted and GC, and the update event's delete set covered one more clock. With GC for the same clocks the text itself differed once the missing update arrived.
- **Resolved by:** the queue merges as yjs's does (entry "The pending queue and the state merge as yjs mergeUpdatesV2" below). Since 1.30.0 also yjs's retry rule: the queue is retried only when an update reaches a clock its missing vector names.

### Subdocument lifecycle events differ from yjs (resolved)

- **Was:** `Load` only set a flag; a locally added subdocument was not reported loaded; an autoLoad subdocument added and deleted in one transaction reported nothing; a GUID deleted and re-added in one update dropped out of `Subdocs()`; one handle per GUID.
- **Resolved by:** a handle per reference (`Content.DocHandle`), the transaction's Added / Removed / Loaded built as yjs's Sets while it runs, the registry changed at the end of the commit, the destroy echo, and `Load` reporting through the parent (20 subdocument-event scenarios from yjs 13.6.33).

### Subdocument behaviour that still differs from yjs

- **Where:** `Doc.Load`, `Doc.Destroy`, `Doc.destroyRef`, `Options.Meta` (`internal/doc/subdoc.go`, `internal/doc/subdoc_destroy.go`).
- **What:**
  1. (Resolved in 1.74.0: a `Load` from a callback of the parent's commit is reported in a transaction queued at the call, after the follow-ups queued before it and before those queued after, as yjs's `load()` opens its transaction there; its before-state is taken when its turn comes, which is the same state, since nothing in between moves the parent's clocks: a callback cannot write the parent, and the follow-ups before it applied their deletions when they opened.)
  2. (Resolved in 1.74.0: a `Load` from a callback of the commit of its own report, an outside `Load`'s, reports again, as yjs's does before its `shouldLoad` is set. The committing goroutine is told apart by its ID, read from `runtime.Stack` (`internal/doc/goid.go`); a `Load` from another goroutine at that moment is deduplicated, and so is every `Load` if the ID cannot be read.)
  3. (Resolved in 1.73.0: removing a reference destroys the removed handle's own subdocuments, as yjs's `destroy()` does.)
  4. (Resolved in 1.73.0: `CollectionIDValue` gives a `collectionid` of any type as written; `CollectionID` still reads a non-string one as `("", true)`.)
  5. `Options.Meta` given as a Go map is written with its keys in sorted order, as `Map.Set` writes a Go map, and Go has no ordered map to give another order; a meta a peer wrote keeps its key order (scenario `meta-key-order`).
  6. `Doc.Destroy` (1.73.0) follows yjs's order of 'subdocs' and 'destroy' events and its listener drops when nothing else holds the documents' locks (7 fixture scenarios). What differs: it blocks for the parent's and the subdocuments' locks like `WriteTxn`, so it cannot be called inside a transaction or callback of the parent or an ancestor, where yjs's destroy joins the open transaction; inside a parent's commit (a removal, or the second pass a destroy's own report runs) a subdocument's lock is taken only with TryLock, and when another goroutine holds it, that subdocument's cascade and 'destroy' run later, on the goroutine that releases the lock (the handle's listeners stay until then); handlers that run during a destroy can run under an ancestor's lock and must not open a transaction of it; a panic from ygo itself (not a callback's) in the commit of a destroy's report can leave the reference holding the fresh handle while the parent's registry holds the old one. gomobile has no Destroy yet.
- **When to address:** 5 with an ordered-object value type; gomobile Destroy with its listener registry (`docShared`) in mind.
### Commit-time squash runs before after-transaction handlers (resolved)

- **Resolved by:** `TransactionMut.Commit` now runs in yjs `cleanupTransactions` order: observers, after-transaction handlers, GC (`gcDeleted`), then the merge of the transaction's new blocks (`squashNewBlocks`) and of the pieces of items it split (`mergeSplits`, yjs `_mergeStructs`, from `BlockStore.TakeSplits`). The old order let a handler see merged tombstones and, once kept items could merge, let a deleted item merge into a kept neighbour before GC and keep its content (`TestCommit_CollectsBeforeMergingIntoKept`); the missing re-merge left split pieces apart, so state bytes differed from yjs after a remote insert inside an item (`TestCommit_RemergesSplitPieces`).

### Undo cuts structs only at the ranges in its scope

- **Where:** `applyStackItem`, `setKeep` (`internal/undo/undo.go`).
- **What:** yjs walks the whole delete set and insertion set it captured, ranges outside the manager's scope included, and so cuts merged structs at those ranges too (the restored pieces carry `redone` and stay apart). ygo records and cuts only the ranges in scope, so a tombstone merged across such a range stays one struct: the content is the same, the struct layout and its encoding differ.
- **When to address:** if byte-exact layouts after multi-scope undo are needed; it needs the out-of-scope ranges kept on the step.

### Strings with invalid UTF-8

- **Where:** documents stored by a release before v1.26; `lib0.ReadVarStringAsStored` for stored bytes; values reachable after the call.
- **What:** (1) Since v1.27 the API makes every string valid at the call (`utf16.ValidString`, `anyval.Valid` / `ValidJSON`). Content that a release before v1.26 stored with invalid bytes still loads as stored, unchanged, and JS clients still cannot read it; items derived from it keep its bytes (negation markers for a raw format key in effect, undo copies of raw text, keys and names). There is no repair: replacing the bytes after the items have clocks cannot keep replicas consistent (two invalid fragments of one client can merge into a valid character with the old length, a peer that holds the raw bytes never receives the replaced item again, replaced keys can collide with each other and with real U+FFFD keys and turn into deletions). Find affected documents by running `ValidateUpdate` over their stored updates. A raw key stored that way is reachable through iteration only; lookups use the fixed key. (2) A caller that mutates a value after passing it to the API, or one a read returned, or reaches into `Branch` / `Item`, can still put invalid bytes on the wire; that is outside the API contract (package docs). (3) A caller-set `doc.Options.GUID` must be valid UTF-8: reconstruction passes stored GUIDs through the same constructor, so it is not changed.
- **When to address:** a repair tool only together with a way to make every replica take the repaired items.

### Cyclic or very deep values in Map and Array

- **Where:** `encoding.EncodeAny` (`internal/encoding/any_codec.go`).
- **What:** a `Map.Set` / `Array` value that refers back to itself recurses without bound when the document is encoded, a crash that predates the UTF-8 work; a value nested deeper than `anyval.MaxTreeDepth` (1000) is not checked for invalid UTF-8 below that depth. For JSON contents (embeds, format values) a cyclic value becomes `null`, and a deep acyclic one is marshaled whole, so it is checked at every depth.
- **When to address:** with a cycle check in `EncodeAny`, if a caller hits it.

### Lone surrogates in V2 string columns

- **Where:** `lib0.StringDecoder.Read` (`internal/lib0/rle.go`).
- **What:** a V2 update whose string column cuts a surrogate pair in two (JS strings with lone surrogates, which yjs accepts) is refused with `ErrSplitSurrogate`. A Go string cannot hold a lone surrogate, and U+FFFD in its place would change keys and names that yjs keeps apart. The V1 encoding of the same document applies: JS `TextEncoder` writes each lone surrogate as U+FFFD.
- **When to address:** if a V2 producer with lone surrogates turns up; content strings (not keys or names) could then take U+FFFD per half.

### Wire details yjs reads that ygo does not

- **Where:** `internal/encoding/content_codec.go`, `readJSON`.
- **What:** (1) `ContentJSON` (content kind 2, the legacy JSON content) is not decoded; an update holding it fails. (2) Go's JSON decoder turns an escaped lone surrogate (`"\ud800"`) into U+FFFD, where yjs keeps it, so two such JSON keys can become one. (3) Bytes after a complete update are ignored by both yjs and ygo, so the server relays a payload with a trailing remainder as it came; `ValidateUpdate` is the strict check.
- **When to address:** (1) if a document from an old yjs version turns up; (2) and (3) are documented differences.

### Rich-text inserts: differences from yjs that stay

- **Where:** `Text.InsertWithAttributes`, `InsertEmbed`, `ApplyDelta`, `attrValuesEqual` (`internal/types/text.go`, `text_format.go`).
- **What:** (1) `ApplyDelta` treats `{retain: 0}` and `{insert: ""}` as no-ops: a `DeltaOp` cannot say which field was given. yjs runs `formatText` for a zero retain, which moves the cursor across markers that clear a value and, with attributes, can write two markers. Quill does not emit zero retains. (2) A Go map has no key order, so the caller's attribute keys are taken in ascending order (after integer-like keys, which JavaScript enumerates first either way); yjs takes the object's insertion order, which decides the order of the opening markers. Since 1.66.0 an `ApplyDelta` insert or embed can give the order (`DeltaOp.AttributeKeys`); `InsertWithAttributes`, `Format` and a retain still take ascending order. (3) Two empty slices cannot be told apart in Go, so one empty slice reused as the value of two markers compares as two objects where yjs's `===` sees one; the gap cleanup after a delete can then keep a marker yjs removes. (4) Attribute keys that name `Object.prototype` members (`toString`, `constructor`, `__proto__`, ...) are not cleared by a yjs insert that omits them, because the inherited property is not `undefined`; ygo clears them like any other key. (5) `Insert`, `Delete` and `Format` return an error for an index or range past the end; yjs appends, deletes what is there, or pads with newlines. `ApplyDelta` follows yjs. (6) ygo has no call that embeds a shared type in a text (yjs `insertEmbed` with a `Y.AbstractType`). (7) yjs `insertText` writes the nulls of cleared attributes into the attributes object the caller passed, so a caller that reuses one object across calls or delta ops sees them in the next call; ygo never writes into the caller's `Attrs`. (8) A retain past the end of the text pads at most `math.MaxInt32` newlines; a longer one fails.
- **When to address:** (1) if `DeltaOp` gains an op kind; the others are API choices.

### Rich-text local inserts at a format boundary (resolved)

- **Was:** plain text typed right before a formatted run went after the run's format marker and took its format, where yjs puts it before the marker; text typed at the end of a run went after the closing marker; an insert with explicit attributes inside formatted text kept the surrounding attributes, where yjs closes them around it; embeds inherited formatting; `ApplyDelta` resolved every op by index.
- **Resolved by:** `insertText` in `internal/types/text_format.go`, a port of yjs `insertText` (null-filled inherited keys in JavaScript property order, `minimizeAttributeChanges`, `insertAttributes`, `insertNegatedAttributes`), used by `Insert`, `InsertWithAttributes`, `InsertEmbedWithAttributes` and `ApplyDelta`, which carries one cursor through the delta with ports of `formatText` (newline padding) and `deleteText` (gap cleanup that corrects the cursor's attributes). `Branch.HasFormatting` (yjs `_hasFormatting`) selects the walk from the start for a text that has had a format marker. `ToDelta` ends an op at every format marker, as yjs `toDelta`. The 8 pinned rich-text fixtures match; 20 new rich-text and 11 update-event scenarios, plus two Go tests with bytes from yjs (an inherited NaN attribute, a Go `int` against a peer's number).

### Delete-set order inside a client

- **Where:** `Pending.applyDeletes`, `IdSet`.
- **What:** an update's delete set applies client by client in the order written, but each client's ranges in clock order and a client written twice merged into its first position; yjs applies ranges exactly as written, which can change the order observers fire in.
- **Resolved since (1.30.0):** `OnSubdocs` lists added subdocuments in the order they integrate, queued ones after a retry included (`IntegrateContext.AddedSubdoc`); it used to list them by client, highest first.
- **When to address:** if a consumer depends on that order.

### State encodings ignore the pending buffer (resolved in 1.42.0)

- **Was:** `EncodeStateAsUpdate*` / `EncodeDiff*`, and the server's SyncStep2, left the pending buffer out, where yjs `encodeStateAsUpdateV2` appends `pendingDs` and the pending structs diffed against the target state vector; a late joiner synced from ygo never got what it held but could not integrate yet.
- **Resolved by:** `internal/encoding/merge.go` `EncodeDiffWithPending` / `EncodeDiffV2WithPending` (the merge plan from a state vector), used by the public encoders, the sync handler, the client's SyncStep2 and gomobile. The store-only `encoding.EncodeDiff` stays for what yjs sends from its update event, which never carries the pending buffer: the client's routine sends and its local log, a transaction's update, snapshots. Fixtures: `testdata/pending-state-fixtures.json`.
- **Was also (resolved in 1.43.0):** where queued updates overlapped, the queue kept the longer block at a start, where yjs keeps the first and cuts the later one, and kept GC runs from different updates apart, where yjs merges them; the state with such a queue differed from yjs's in where an item ends. Once anything waited, the store part was also written with the key bit on map values that overwrote another (info `0xa8` where yjs, which reads its store part back before merging, writes `0x88`). Entry below.

### The pending queue and the state merge as yjs mergeUpdatesV2 (resolved in 1.43.0)

- **Was:** the queue merged a leftover by rules of its own (by start clock, the longer block first, overlaps cut), and the state cut the queue at the store's clock.
- **Resolved by:** `internal/encoding/merge_structs.go`, a port of the struct loop of yjs `mergeUpdatesV2`: the reader in front writes and the other is cut, the one in front at a tie is carried from client to client, a GC run and an item at one clock go to the second reader (yjs's comparator says each goes first, and V8 swaps two such elements), GC runs merge and items never. yjs keeps its queue as one update and merges each leftover into it; ygo merges the clients the leftover shares with the queue (`mergeQueue`, which works out from the clients before each which reader is in front, as the whole loop would; a randomized test checks it against the whole loop), and takes the first leftover as it is. Queued items are as yjs reads them back (no parent and no key on an item with an origin), and the state is the merge of the store part, read the same way, with the queue diffed against the state vector (`buildMergePlan`). Fixtures: `testdata/pending-merge-fixtures.json`.
- **Not covered:** (1) Store layouts that already differ from yjs's (undo cutting at the ranges in its scope below) differ in the merged state as well. (2) A malformed update whose blocks wait on each other in a cycle leaves a different leftover in yjs, which keeps one item of a client on the stack twice (`addStackToRestSS`); not a causal history. (3) The public `MergeUpdates`, entry below. (4) Where yjs's `findIndexSS` finds no struct to start a client's leftover from (a malformed update whose first structs are empty and that no later struct covers), yjs throws and rejects the update; ygo queues the leftover as it is.

### Found by the differential fuzzer (resolved in 1.51.0)

- **`Text.Format` with empty attributes:** returned early where yjs walks the range and splits at its ends, which turns a surrogate pair cut there into U+FFFD. Now it walks. Corpus: `testdata/difffuzz/format-empty-attrs-cuts-surrogate-pair.json`, `delete-then-format-empty-attrs.json`.
- **Merged deleted values of one map key or XML attribute:** without garbage collection they merge at commit, and an undo restores the merged item whole. ygo read the item's first value (yjs: the last) and restored it with length 1. Now `extractValue`, `XmlElement.GetAttribute` / `Attributes` read the last value and `redoMapItem` keeps the length. Corpus: `undo-restores-merged-map-tombstones.json`, `undo-restores-merged-xml-attribute-tombstones.json`.
- **Not ygo's:** yjs's own peers can end apart when two of them cut one surrogate pair at different places (each replaces the halves it cut with U+FFFD locally); ygo matches yjs peer by peer there, and the fuzzer checks convergence only where yjs converges. Its Go-only convergence test uses strings within the BMP.

### MergeUpdates integrates instead of merging bytes (resolved in 1.50.0)

- **Was:** yjs `mergeUpdates` merges the updates' structs without integrating them, all readers at once. ygo applied the updates to a scratch document and wrote its state: what integrated came out as the document held it (a client's consecutive characters squashed into one run, GC runs merged by the commit), and what waited came out as yjs's merge of the updates two at a time, which differs from its merge of three or more at once where they tie at one clock. `DiffUpdate` integrated too, with GC on, where yjs `diffUpdate` copies the input's structs and its delete set.
- **Resolved by:** `encoding.MergeUpdateBytes` / `DiffUpdateBytes` (`internal/encoding/raw_update.go`): the updates read as yjs's lazy reader reads them (every struct in wire order, the delete set as written), the struct loop for any number of readers (`mergeStreams`), with the readers ordered as yjs orders them: a heap while the comparator is consistent, the port of V8 14.6's sort (`v8sort.go`, checked against Node 26 on 336 arrays) where a GC and an item tie at one clock, kept for log n sorts after the tie so ties that come and go cost what yjs's sorting costs. `DiffUpdateV2` is new. Decoding follows yjs's reader in three places it read differently: a GC is any struct whose content bits are 0 (`info & 0x1f`), a V1 parent info is a varuint, and a subdocument reference's options are what yjs keeps once it has read them (gc only when false, autoLoad only when true, meta unless null, other keys dropped, a string `opts.guid` for the GUID), which applying an update gets too. Fixtures: `testdata/merge-update-fixtures.json` (134 scenarios).
- **Conversions, state vectors and meta of an update (1.53.0):** `ConvertUpdateFormatV1ToV2` / `V2ToV1` share this entry's content differences (2) and V2 budget; V2 to V1 also writes an undefined or BigInt embed or format value as null or a number, where yjs throws. V2 to V1 has no cap on the output's bytes: a V2 update within its struct budget converts to a few V1 bytes a struct (the 42-byte dense fixture to 5,983,500 bytes, past the server's default 4 MiB message limit). `EncodeStateVectorFromUpdate(V2)` and `ParseUpdateMeta(V2)` decode content as these do, so legacy `ContentJSON` and a V2 string split inside a surrogate pair are refused there too, where yjs reads them. All of them keep clients and clocks above 2^53 exact, where yjs reads them into JavaScript numbers and rounds them (client 2^53+1 becomes 2^53).
- **Remaining:** (1) yjs's own result depends on the JavaScript engine where three to seven inputs tie at a GC and an item: V8 12 (Node 22) runs such short arrays through TimSort's run detection, V8 14 (Node 26, current Chrome) sorts them by binary insertion alone; ygo follows V8 14.6. (2) Content is re-encoded as ygo encodes it: a whole number read as a float stays a float (yjs rewrites it as an integer; the Б5 decision), an escaped lone surrogate in a V1 embed or format value is replaced, a non-string `opts.guid` leaves the GUID as written (yjs writes a number's string form, makes a random GUID for undefined, and throws for null), and inputs ygo refuses are refused: legacy `ContentJSON` (content ref 2), which ygo does not decode in V1 or V2, invalid UTF-8, a V2 string split inside a surrogate pair, a varuint past 64 bits (lib0 reads it as a float; ygo read it wrapped before 1.50.0). (3) A struct two V2 inputs repeat counts twice against the merge's budget, so two identical inputs dense enough to pass max(their bytes, `V2StructFloor`) together are refused, where the old merge held them once. (4) V2 cannot write a zero-length delete range (yjs throws); ygo returns an error. (5) Where inputs keep a GC and an item tied at one clock while many other readers merge, every step sorts every reader, as yjs's every step does; that sorting is bounded at 16 comparisons a byte of the inputs, at least 16,777,216, past which the merge returns `ErrUpdateTooDense` where yjs keeps sorting.

### Item.Repair ParentID (resolved)

- **Was:** Repair returned `ErrParentIDUnresolved` for any ParentID reference.
- **Resolved by:** ParentID arm in `internal/block/repair.go` looks up the parent Item via `ctx.GetItem`, asserts the Content is KindType, and binds `it.Parent = {Kind: ParentBranch, Branch: parent.Content.Branch}`. Missing parents queue in `encoding.Pending` and retry on subsequent Drain passes. Tests in `internal/types/nested_test.go` cover Map-in-Map, Array-in-Map, Text-in-Map, Map-in-Array, deeper hierarchies, wire round-trip, cross-client convergence, and out-of-order delivery.

### Pending update buffer (resolved)

- **Was:** `Update.Apply` returned `ErrMissingDependency` whenever an item's Origin / RightOrigin / Parent-by-ID pointed at a clock the local store had not seen, aborting the whole apply.
- **Resolved by:** `internal/encoding/pending.go` adds `Pending` (per-doc queue of blocks + delete-set entries keyed by client, sorted by clock). `Update.Apply` now folds missing-dep items into Pending and runs `Pending.Drain` in a loop until fixed point. Pending state lives on `doc.Doc` via the opaque `pendingState any` slot (accessed through `TransactionMut.PendingState` / `SetPendingState` so the doc package does not import encoding). Top-level helper `encoding.ApplyUpdate(d, raw)` opens a write txn, decodes, applies, and commits. Inspection helpers: `encoding.HasPending`, `encoding.GetPending`, `encoding.MissingSV` (returns the SV a peer should fetch to drain the queue). 7 tests cover out-of-order delivery, stuck-pending MissingSV, DS-before-item retry, idempotency.
- **Remaining gap:** none for the MVP path. Optimization opportunities exist (batch the Drain inner loop with dependency-bucketed retry instead of per-client linear scan; emit a "this update added nothing" signal so callers can skip the retry pass when the pending buffer is already empty) but they are pure-perf and unblocked by benchmarks.

### Any TLV missing arrays / objects / buffers / bigint / float32

- **Where:** `internal/encoding/any_codec.go`.
- **What:** `EncodeAny` and `DecodeAny` cover null/undefined, bool, string, int (≤ 31 bits), int64-or-larger-as-float64, float64. Tags 116 (binary), 117 (array), 118 (object), 122 (bigint), 124 (float32) are unsupported — DecodeAny returns `ErrUnsupportedAnyTag`; EncodeAny panics for the corresponding Go types.
- **Impact today:** Map.Set with primitive values round-trips. Map.Set with `[]any` arrays, `map[string]any` objects, or `[]byte` (use ContentBinary for binary instead) does not.
- **When to address:** with the Array shared type (which forces full Any coverage end-to-end), or when a real adopter hits the limitation.

### DeleteSet split-on-boundary (resolved)

- **Was:** delete-set apply called `txn.Delete(it)` on the whole item when a wire range covered only a SUBSET of its clocks. Receivers of a partial-delete from a peer who had previously split an item lost MORE than the sender intended; cross-client convergence broke for any pattern where one side has a single contiguous item and the other ApplyDelta's a sub-range delete.
- **Resolved by:** new `applyDeleteRange` helper in `internal/encoding/pending.go` calls `txn.MaterializeCleanStart` (splits at range start) and `txn.MaterializeCleanEnd` (splits at range end-1) before `txn.Delete`. The Drain loop routes every delete-set range through it. 4 dedicated regression tests in `internal/encoding/delete_split_test.go` cover split-at-start (preserve prefix), split-at-end (preserve suffix), split-at-both-ends (preserve prefix + suffix around middle delete), and whole-item degenerate case. `TestApplyDelta_CrossClient_Converges` re-enabled to the full insert+format+partial-delete+insert scenario and passes.

### Update.Apply does not handle Skip blocks — PARTLY RESOLVED (2026-09-05, v1.19.0)

- **Where:** `internal/encoding/update.go` `Update.Apply`.
- **What:** Skip wire records (BLOCK_SKIP_REF_NUMBER = 10) reserve clock space without semantics. We decode them but Apply drops them, so re-encoding from the resulting store does not reproduce them.
- **Both triggers have since fired.** V2 encoding landed, and JS Yjs was measured emitting Skip in V1: `yjs@13.6.32` `mergeUpdates` writes a Skip run for every hole in a client's sequence, for the ordinary case of merging a set that spans a gap. It is not rare, it is the normal shape of a merged update.
- **What is resolved:** the merge path now EMITS Skip runs. `EncodeStateAsUpdateWithPending` (`internal/encoding/merge.go`) encodes the store together with the pending buffer and writes a Skip for each hole between them, in both wire formats, so `MergeUpdates` / `MergeUpdatesV2` reproduce what yjs produces and no longer drop the blocks behind a gap. Cross-language fixtures hand our output to yjs on every push.
- **Remaining gap:** `Apply` still drops an incoming Skip rather than recording the reserved range, so a Skip that arrives and is never followed by the real blocks leaves no trace in the store. That costs nothing today - the blocks behind the hole queue in the pending buffer and carry their own clocks - but it is why re-encoding a document is still not byte-identical to the update that built it when Skips were involved.
- **When to address:** if a scenario turns up where the reserved range itself has to survive a store round trip.

### Content encoding for Embed / Format / Type / Doc / Move / JSON not implemented

- **Where:** `internal/encoding/content_codec.go`.
- **What:** EncodeContent panics on these kinds; DecodeContent returns "unsupported content kind". Map.Get's `extractValue` already handles the read side (returns nil for unknown kinds), so wire-decoded items of these kinds would integrate but be invisible to Map readers.
- **When to address:** Embed with JS Y.Map embedding objects; Format with Y.Text rich-text; Type with nested shared types (Array/Map/Text inside another); Doc with subdocs; Move with Y.Array.move(); JSON is legacy (yrs supports decode, encode is rare).

### Cross-language JS Yjs → Go direction (resolved)

- **Was:** missing `testdata/gen/gen-yjs-update.mjs` + Go fixture test.
- **Resolved by:** Phase B3 fixture wiring. `testdata/yjs-updates.json` captures 8 scenarios (empty doc, single set, multi-key set, all primitive value types, LWW chain, set+delete, set→delete→set, unicode keys/values). `internal/encoding/fixture_test.go::TestFixtures_DecodeApplyJSYjsUpdates` decodes each via DecodeUpdate, applies to a fresh Doc via Update.Apply, and verifies the resulting Map state matches the expected JSON. All 8 pass under `-race`. CI workflow's `fixtures` job regenerates and runs both lib0 and yjs-update tests on every push.
- **What this proves:** bytes that JS Yjs (yjs@13.6.31) produces via `Y.encodeStateAsUpdate(doc)` are byte-equivalent to what our DecodeUpdate accepts as input. The half of binary-protocol-compat that matters most for adoption — being able to receive updates from existing JS Yjs deployments — is verified end-to-end.

### Cross-language Go → JS Yjs direction (resolved)

- **Was:** only JS → Go direction proven. Bytes Go encoded via `EncodeStateAsUpdate` / `EncodeStateAsUpdateV2` had no JS-side validation; subtle wire-format divergence could pass Go round-trip yet fail on JS adopters.
- **Resolved by:** file-based fixture pipeline.
  - `cmd/gen-go-fixtures/` walks 21 scenarios (Map / Array / Text / XmlFragment, mixed primitive types, unicode, multi-byte, deletes) with pinned ClientIDs, captures bytes via both V1 and V2 encoders, writes `testdata/go-updates.json` + `testdata/go-update-v2-fixtures.json`.
  - `testdata/gen/validate-go-fixtures.mjs` reads both fixtures, applies via `Y.applyUpdate` / `Y.applyUpdateV2` against fresh `Y.Doc`s, verifies live state matches the expected snapshot recorded by Go. All 42 scenarios (21 V1 + 21 V2) pass.
  - CI fixtures job regenerates Go fixtures + runs validator on every push; git-diff drift check catches byte-level regressions.
- **What this proves:** binary-protocol compat in BOTH directions for V1 AND V2. JS clients can apply Go-encoded snapshots; Go clients can apply JS-encoded snapshots. Hocuspocus-compat server scenarios where JS clients download Go state are now wire-validated.

### Surrogate-pair split (resolved)

- **Was:** Content.splitString sliced by byte offset; mid-surrogate splits would emit invalid UTF-8.
- **Resolved by:** new `internal/utf16` package with `Length`, `ByteOffset`, `SplitAt`. `Content.Len(KindString)` now returns UTF-16 code unit count via `utf16.Length` (matches yrs `Item::new` and JS Yjs Item.Len semantics, gotcha 1 from types-text.md). `Content.splitString` calls `utf16.SplitAt` which performs the JS Yjs U+FFFD replacement on mid-surrogate splits (yrs has the same code commented out at `block.rs:1940-1948`; we follow JS Yjs not yrs per types-text.md gotcha 3). Test `TestText_InsertSurrogateSplit_UsesU_FFFD` proves the behaviour.

### Wire info bit 4 reserved, no decoder check

- **Where:** `internal/block/flags.go` (constants only) and the future update decoder.
- **What:** bit 4 (`0b0001_0000`) of the Item info byte is currently unused — content kinds max at 11 (`0b1011`), all presence flags live in bits 5-7. If a future Yjs version starts using bit 4, our decoder must NOT silently mask it.
- **Why deferred:** the V1 decoder doesn't exist yet.
- **When to address:** when implementing the V1 decoder.
- **Action item at that time:** assert `info & 0b0001_0000 == 0` and return a versioning error if it's set; carry the failure into a fixture-based regression test.

### ContentString storage layout: O(N) UTF-16 walk per slice

- **Where:** `internal/block/content.go` `Content.Str string`, `internal/utf16/utf16.go` `ByteOffset` / `SplitAt`.
- **What:** strings stored as Go `string` (UTF-8). UTF-16 offset → byte offset translation walks chars on every call. Same O(N) cost yrs accepts (`SplittableString::block_offset` walks `chars()` per call). Two faster layouts when benchmarks demand: `[]uint16` storage (zero-cost slicing, memory cost) or precomputed `[]uint16Index→byteIndex` index for blocks past N units.
- **Why deferred:** matches yrs's choice; cost is invisible until B3 (text-heavy) benchmarks land.
- **When to address:** after `dmonad/crdt-benchmarks` B3 port shows text editing in hot path. Pair with the "Text Insert / Delete walks twice" entry below.

### Any type is a placeholder (partially resolved)

- **Where:** `internal/block/stubs.go` `type Any = any`.
- **Was:** opaque `any` with encoder/decoder supporting only nil/bool/string/int*/float64.
- **Partially resolved by:** `internal/encoding/any_codec.go` now covers all common lib0 Any variants — `[]byte` (binary, tag 116), `[]any` (array, tag 117), `map[string]any` (object, tag 118; since 1.41.0 a decoded object keeps its key order in `block.KeyOrder`, and a Go-built one is written array-index keys first, then sorted), `float32` (tag 124), and BigInt (tag 122, `block.BigInt` both ways since v1.33.0). Per-variant round-trip tests in `any_codec_test.go`. B3.2 benchmark un-blocked and running.
- **Remaining:** `Any` is still a `type Any = any` alias rather than a tagged union; replacing it would be a public API change worth its own commit when the surrounding ergonomics make sense.
- **Cuts at a known block's references (1.41.1):** ygo makes the cuts yjs `Item.getMissing` makes that leave a trace (on items an undo brought back, between the halves of a surrogate pair) and all those of a block it knows in part, and skips the ones commit would merge back (`internal/encoding/pending.go`, `cutAtRefs`). Two cases still differ from yjs. (1) An update whose blocks name a right origin at or before their origin, which no Yjs writer produces, can integrate a later block of the same update elsewhere, since a skipped cut of an earlier known block is not there for it. (2) An update of many known blocks whose references point inside one long item an undo brought back makes each cut for good, as yjs does, and each costs time in proportion to the item: several seconds for 80,000 blocks in a review run, where yjs took about 1 s. Neither can come from a peer without the receiver's own undo history (2) or a malformed writer (1).
- **GC runs merged where yjs leaves them apart (found 18.11, resolved in 1.49.0):** after a receiver deletes a nested array under an UndoManager, calls `Clear()`, and the peer's delete of the parent arrives, ygo merged GC runs that yjs keeps apart. Entry "GC of a deleted type merges its children's runs further than yjs".
- **Key order, remaining (1.41.0):** an object read in Go and set again (`Get` then `Set`, `ToDelta` into `ApplyDelta`) is a Go map and loses its order; a subdocument's `meta` keeps the order a peer wrote (1.70.0), but one given as a Go map in `Options.Meta` is written sorted; gomobile renders values as JSON with `encoding/json`, sorted; a `__proto__` key read from a lib0 Any object stays a key, where yjs makes it the object's prototype. Orders are shared between the objects of one shape decoded from one update (`internal/encoding/order_table.go`) and across the small updates one document applies, as live edits are (`block.OrderSet`, updates of at most 64 contents with orders; at most 4,096 shapes and about 1 MiB per document, none of more than 512 bytes of keys, kept as long as the document, a copy of each shape's keys among them); objects each of a shape of their own hold one order each: for records of six keys, a fifth more memory as Map values, two fifths more as one Array item.

### What a document cannot integrate yet (1.65.0)

- **Where:** `internal/encoding/pending_export.go`, `ygo.Pending`, `ygo.PendingUpdate`, `ygo.PendingUpdateV2`.
- **What:** yjs keeps what it cannot integrate in `doc.store.pendingStructs` (V2 bytes and the clients waited on) and `doc.store.pendingDs` (V2 bytes); ygo reports the same as counts and as one update.
- **Where it differs:**
  - The update is the merged form (`mergeUpdatesV2` of an empty update, the pending structs and the pending delete set), not yjs's raw buffers: yjs can hold a leading Skip and touching delete ranges apart in them, which ygo's queue does not keep.
  - An update no yjs writer produces, whose items wait on each other across clients, leaves a different queue: yjs's integrateStack drops an item ygo keeps (`TestPendingUpdate_CyclicHistoryBoundary`).
  - The accessors take the document's read lock: call them after `ApplyUpdate` returns, not from an observer or an update callback. gomobile has no accessor yet.

### Values written from Go: where they still differ from yjs (1.64.0)

- **Where:** `internal/types/map.go` (`Set`, `valueContent`), `internal/types/array.go` (`InsertRange`, `insertBetween`), `internal/types/xml.go` (`SetAttributeAny`), `internal/anyval/writable.go`.
- **Resolved in 1.64.0:** a value lib0 Any cannot write is refused before the document changes (it used to be stored and break every encode), and so is a container nested as deep as the decoders refuse; a `[]byte` is written as `ContentBinary`, an item of its own in an array insert; XML attributes of any type; `ToString` of the XML types is yjs's `toString` (`internal/jsview`, shared with the webhook).
- **Remaining:**
  - A Go caller can put `Undefined` or `BigInt` at the top of an array insert. yjs's `typeListInsertGenericsAfter` throws for both (undefined at once, BigInt after integrating the values packed before it); ygo writes them, and yjs reads them from a peer. Nothing a JavaScript writer can produce is written differently.
  - On a refused value yjs keeps the values of the insert it had already packed and integrated (all but an `undefined`); ygo checks the whole slice first and inserts none of it.
  - `SetAttributeAny` does not take a shared type or a subdocument, which yjs's `setAttribute` accepts (`ContentType`, `ContentDoc`). Reading one a peer wrote works: `GetAttributeAny` gives the wrapper, or a `SubdocRef` for a subdocument.
  - `ToString` cannot fail where yjs's `toString` throws (a null child in a fragment, an object value with its own `toString` key): it writes `null` / `[object Object]` and goes on. The webhook's strict conversion fails as yjs does.
  - An attribute named `__proto__` holding a shared type makes yjs's `toString` walk the type object's enumerable fields; ygo adds none.
  - A NaN is written with its bits, as lib0 writes back a NaN it read (yjs keeps the payload of a decoded NaN through get and set). Go's `math.NaN()` is `7ff8000000000001`, JavaScript's NaN `7ff8000000000000`: a Go writer that wants a JavaScript writer's bytes passes `math.Float64frombits(0x7ff8000000000000)`. ygo cannot tell a Go NaN from a decoded one, so it changes neither.
  - A `__proto__` key of an object value: lib0's readAny assigns object keys, so in a yjs reader it sets the prototype, and yjs writes the object back without it; ygo keeps it as a key, and writes it back (as the writer wrote it). `XmlElement.ToString` follows the reader (an attribute named `__proto__` and a `__proto__` key inside its value give the prototype's keys). A format value: V1 carries it as JSON, whose parser keeps `__proto__` an own key, and V2 as lib0 Any, whose reader makes it the prototype; ygo reads both as the own key V1 gives, so `toString` of such a format read from V2 differs from yjs's.
  - `ClientIDBits` is not reachable from the `server` package (documents open with the default width) or from gomobile.
  - gomobile (resolved in 1.64.1): the JSON setters read text as JSON.parse does and write whole numbers as integers; a NaN renders as null in its place. Object keys from JSON are still written in ascending order, as other objects built in Go.

### `undefined` and -0 in Any values (resolved in v1.33.0; a format value or embed that is undefined itself in v1.44.0)

- **Where:** `internal/encoding/any_codec.go` (`DecodeAny` / `EncodeAny`), `internal/anyval`, every renderer of Any values to JSON (types, gomobile).
- **Was:** two values lib0 keeps through a round trip, ygo did not.
  - lib0 tag 127, `undefined`, decodes to nil and is written back as null (126). yjs stores it from `Map.set(k, undefined)` and inside Any arrays and objects, and re-encodes it byte for byte. A JS peer reading a document after ygo compacted or relayed it gets `null` where the writer stored `undefined` (`v === undefined` changes; `map.has(k)` does not).
  - lib0 writes -0 as a varint with the sign bit (`7d40`), and decodes and re-encodes it so. ygo decodes through an `int64` and loses the sign: `Object.is(v, -0)` and `1/v` change for a JS reader, and the bytes change.
  - Probed against lib0 0.2.119 and yjs 13.6.33 on 3 November 2026 (`docs eb-1/ygo/tools/probe-r6.mjs`).
- **What a fix has to cover:**
  - A sentinel (`ygo.Undefined`) that the decoders return and the encoders write, V1 and V2.
  - yjs's `toJSON` keeps an undefined-valued key; `JSON.stringify` then drops it from objects and writes null in arrays. A `MarshalJSON` on the sentinel cannot drop its key, so the JSON renderers need their own handling.
  - V2 embeds and format attributes go through `anyval.IsTree` and `jsonValueForAny`, which take a lossy JSON path for values they do not know.
  - gomobile renders values and old values to JSON.
  - The reverse fixtures capture expected values as JSON, so a writer that emits null would pass a check built on them; the expectation needs its own tag.
  - Objects with more than one key cannot round-trip byte for byte anyway, since ygo sorts keys (README).
  - For -0, a representation that survives decode and encode without changing the documented rule that a whole-number float64 stays a float64.
  - A value nested deeper than 1000 levels (`anyval.MaxTreeDepth`) that ygo relays in V2 goes through its JSON text, so NaN and Infinity make it null, and a Uint8Array, an undefined or a BigInt inside it come out as JSON has them; V1, which is JSON, is right. The same values at fewer levels are carried as they are. Nothing real nests that deep.
  - Kept on purpose (decided for 1.40.0): a whole-number float64 set from Go as a Map or Array value is written as a float64 (tag 123), where lib0 writes a varint, so a Go peer reads it back as a float64 and not an int64. JavaScript peers read the same number either way. Pinned by `TestWholeFloat64_GoPeersReadAFloat64`.
- **Resolved by (v1.33.0):** `block.Undefined` and `block.BigInt` (exported as `ygo.Undefined` and `ygo.BigInt`), tag 125 with the sign bit decoding to a float64 negative zero and a negative zero encoding as `7d40`, BigInt equality before the number comparison in `strictEqual`, and `anyval.ForJSON` for every JSON renderer. Fixtures: `testdata/any-value-fixtures.json`.
- **Resolved by (v1.44.0):** a format attribute or an embed whose value is undefined itself is `block.Undefined{}`, kept by the V2 decoder and by the text API, written as tag 127 in V2, and given yjs's meaning at each place the formatting code reads a value: most reads coalesce it to null (`orNull`), `insertText` turns a requested undefined for a key in effect into null, `formatText`'s walk and the event delta's retained branch treat a requested undefined as not requested, `insertNegatedAttributes` steps over a marker whose value is undefined whatever its key, the gap cleanup compares it raw, the attributes in effect keep the key, and `ToDelta` keeps an undefined `ychange`. `InsertEmbed(Undefined{})` returns `ErrUndefinedEmbed` (yjs throws), `ApplyDelta` skips an undefined insert, `RestoreSnapshot` goes through V2 as yjs does. Fixtures: `testdata/format-undefined-fixtures.json`.
- **Remaining:** (1) V1 cannot carry such a value: yjs throws writing the document in V1, ygo writes null, so a V1 consumer reads null there, including the Go client's local log, which is V1. (2) yjs's event delta getter throws on an inserted undefined embed (`insert.length`); ygo's event carries `{Embed: Undefined{}}`. (3) `json.Marshal` of a delta writes null for `Undefined{}` (its `MarshalJSON`), gomobile's JSON drops an undefined attribute, as `JSON.stringify` does, and gives an undefined embed as `{"insert":null}`, which keeps its place in the delta (`JSON.stringify` would drop the key, and a Quill consumer would skip the op). (4) ygo's XML attributes hold strings only, where yjs accepts any value.

### V2 updates with more structs than bytes (resolved in 1.45.0)

- **Was:** `DecodeUpdateV2` bounded each client's struct count by the input length, which holds for V1 (every struct costs its info byte) and not for V2, whose run-length columns make structs without bytes of their own (GC, deleted content, empty nested types) nearly free: yjs writes 500 empty nested arrays in 32 bytes and a million deleted characters in 42, and ygo refused them (`lib0: truncated input`).
- **Resolved by:** a budget of `max(len, V2StructFloor)` structs per update (`V2StructFloor` = 1,048,576), summed over its clients and checked before each client's structs are decoded; past it `ErrUpdateTooDense`. A cached key read again costs its length against the same budget (yjs's decoder reads cached keys, its encoder writes none, and a writer of the decoded update writes the key each time). `ValidateUpdate`'s V2 diagnosis decodes within the input length (`LooksLikeUpdateV2`). `MergeUpdatesV2` holds at most max(the inputs' total length, `V2StructFloor`) structs, counted as each input is decoded (since 1.50.0, which merges the bytes, a struct two inputs repeat counts twice), and refuses a merge `ApplyUpdateV2` would refuse. Block clocks (V1 items too) and delete-set ranges are checked against the clock space before they add up, as in V1; a run of either may end at 2^53, as in yjs, and a delete set's ranges are sorted once per client, also across sections written for the same client again (inserting them one by one was quadratic). Fixtures: `testdata/v2-dense-fixtures.json`.
- **Remaining:** (1) The floor is a fixed policy, not a per-call setting. A V2 update past it that yjs reads (more than a million byteless structs in a run) is refused. (2) The allowance grows with the input length, padding included, at one struct a byte, as V1's does. (3) A later client's count is read after the clients before it are decoded, which the budget bounds. (4) The V2 decoder still refuses legacy `ContentJSON` (content ref 2), which yjs can write from a legacy state, and a string whose length ends inside a surrogate pair (`ErrSplitSurrogate`).

### Duplicate format markers from concurrent formatting (resolved in 1.46.0)

- See "Text deltas do not clean up formatting as yjs's delta getter does": `TextEvent.ReadDelta` deletes them as yjs's `event.delta` getter does.

### Forward-dependency stubs are empty types

- **Where:** `internal/block/stubs.go` (`Branch`, `Move`).
- **What:** placeholder `type X struct{}` definitions so the block package compiles. (`Doc` was previously here; now lives in `internal/doc`. The block-layer `Doc` stub is now only referenced by `block.Content.Doc` / `block.Content.ParentDoc` for `KindDoc` payloads, which is read-only data the block layer never inspects.)
- **Why deferred:** by design — the block layer references these only through pointers and never inspects their internals. Real definitions land with their owning layers.
- **When to address:** `Branch` with the types layer; `Move` post-MVP per ROADMAP. The `block.Doc` stub stays even after `internal/doc.Doc` lands, because the block layer can't depend on the doc layer (would cycle); we'll bridge them through an interface when sub-document support arrives.

## Public API surface

### gomobile bind subset (iOS resolved; Android NDK pending)

- **Was:** the marquee "pure-Go = gomobile bind works" claim was structurally correct (no CGO) but operationally untested; an adopter running `gomobile bind github.com/Deln0r/ygo` would find most of the rich API silently filtered out (`any` / `map` / callbacks / non-byte slices).
- **Resolved by (Go-side):** `gomobile/` package exposes the bindable subset only — `Doc` + `Awareness` wrappers with bytes-in/bytes-out methods (NewDoc / NewDocWithClientID / ApplyUpdate / EncodeStateAsUpdate / EncodeStateVector / EncodeDiff / HasPending / MissingSV / NewAwareness / SetLocalState / LocalState / RemoveLocalState / EncodeAll / Apply). 6 tests prove the bytes-only round-trip. Package builds clean with `CGO_ENABLED=0`.
- **Resolved by (iOS toolchain — May 2026):** `gomobile bind -target=ios,iossimulator` produces a valid `Ygo.xcframework` end-to-end on Xcode 16 + Go 1.26 / macOS 26 Apple Silicon. Both slices are real Apple frameworks: `ios-arm64/Ygo.framework` (6.6 MB, real-device) + `ios-arm64_x86_64-simulator/Ygo.framework` (13 MB universal). Auto-generated Objective-C headers (`Ygo.h`, `Gomobile.objc.h`, `Universe.objc.h`, `ref.h`) preserve all the Go doc-comments on every method. Adopters drop the xcframework into Xcode, import via the generated Swift bridge.
- **Resolved by (Android toolchain — May 2026):** `gomobile bind -target=android -androidapi 21` produces a valid 8.4 MB `.aar` containing native JNI libraries for all four standard Android architectures (`arm64-v8a` 3.8 MB / `armeabi-v7a` 3.7 MB / `x86_64` 4.1 MB / `x86` 3.7 MB) plus a `classes.jar` exposing `gomobile.Doc`, `gomobile.Awareness`, and `gomobile.Gomobile` package-facade Java classes. Drop into Android Studio's `app/libs/`, add `implementation files('libs/ygo.aar')` to `build.gradle`, `import gomobile.Doc;`. Verified on NDK 27.0.12077973 + Android SDK platform-21 + Android Studio Ladybug bundled JBR.
- **Both toolchain notes** — exact commands in [gomobile/README.md](/gomobile/README.md). `gomobile bind` needs `golang.org/x/mobile/bind` resolvable in the module graph; main `go.mod` deliberately does not carry the dep, so non-mobile adopters pull nothing extra, and adopters `go get golang.org/x/mobile/bind` in their fresh checkout before running bind. (Until 2026-08-13 the stated reason was that the dep would push the `go` directive past the then-1.22 floor; that floor is now 1.25, so the constraint is dependency hygiene rather than a version conflict.) Android specifically needs `-androidapi 21` because NDK 27 dropped support for API < 21; gomobile's default 16 fails otherwise.
- **Remaining gap (small):** **Typed mobile shared-type API** — if a real mobile adopter wants `Map.SetString` / `Array.PushStringSlice` etc., the gomobile package can be extended with monomorphic typed variants (~200-400 LOC depending on how many type combinations matter). Bytes-only API is sufficient for any adopter willing to do their own protocol-buffer / JSON serialization at the boundary.
- **When to address:** when a real mobile adopter brings a concrete typed-API use case.

## Sync protocol / WebSocket server

### Hocuspocus framing (client resolved in 1.36.0, server resolved on main)

- **What:** `@hocuspocus/provider` (2.15, 3.4, 4.8) cannot sync with the ygo server, and before 1.36.0 the Go client could not sync with `@hocuspocus/server` 4.8. Every Hocuspocus frame starts with `varString(documentName)` before the message type; ygo's frames start with the message type, as y-websocket's do. Found on 8 Nov 2026 by running the real clients: the two entries below were marked resolved against fixtures built without the document name, so they held only for y-websocket-style frames.
- **Resolved for the client in 1.36.0:** `client.Options.Hocuspocus`: the routing key on every frame, Auth with the sub-types and scope `@hocuspocus/common` uses (the numbers in `internal/sync` were in another order, which no client uses), the SyncStatus bookkeeping (`Client.Unsynced`), CLOSE both ways, stateless messages, and a QueryAwareness keepalive for server 4's idle timeout, which counts no client ping. The CI job `hocuspocus` runs it against servers 4.8, 3.4 and 2.15 next to the provider of each version.
- **Server resolved on main:** `Server.HocuspocusHandler()` and the empty-name path of `Handler()` serve document-prefixed frames. Per-key authentication, bounded pre-auth queues, shared transport, SyncStatus, read-only scopes, per-key CLOSE and session-aware routing are covered by server tests. CI runs providers 2.15.3, 3.4.4 and 4.8.0 against the server, including shared rooms with y-websocket clients.
- **Still open:** `onTokenSync` refresh on an established key, server-initiated token requests and Redis cluster opcodes. Token changes require closing and reopening the key.

### The y-websocket client sent offline edits twice on reconnect (resolved in 1.37.0)

- **What:** a local edit made while the y-websocket client is offline leaves a flush queued; on reconnect it goes out as an Update right after the client's SyncStep1, and again in the reply to the server's SyncStep1, which the server computed before the Update arrived. Harmless (updates are idempotent) but double the upload.
- **Resolved by:** both modes hold local edits until the client has answered the server's SyncStep1 (or, for a server that sends none, until its SyncStep2), and send no empty update.

### Hocuspocus extensions (resolved)

- **Was:** the full Hocuspocus envelope adds 5 message types beyond the bare y-websocket subset (Auth, Stateless, BroadcastStateless, Close, SyncStatus); `HandleFrame` silently dropped all of them.
- **Resolved by:**
  - `internal/sync/protocol.go` adds AuthSubType constants (PermissionDenied=0, Authenticated=1, Token=2; renumbered in 1.36.0 to Token 0, PermissionDenied 1, Authenticated 2, as `@hocuspocus/common` has them) and `CloseStatusUnauthorized = 4401`.
  - `internal/sync/framing.go` adds encoders + decoders for all 5 types. DecodeEnvelope populates Frame.AuthSub for Auth messages.
  - `internal/sync/handler.go` adds `OnAuthenticate(docName, token) error` and `OnStateless(docName, payload)` hooks plus `AuthFailed` flag. Auth handler decodes Token sub-type, invokes the callback; on deny sends AuthPermissionDenied + Close and sets AuthFailed. Stateless invokes the callback (no reply). BroadcastStateless also fans out via Broadcast. Close and SyncStatus accepted silently.
  - `server/server.go` exposes `Options.OnAuthenticate` and `Options.OnStateless`. The readLoop checks `AuthFailed` after each HandleFrame and tears down the WS with `CloseStatusUnauthorized` (4401) when set.
  - 7 unit tests in `internal/sync/hocuspocus_test.go` plus 3 E2E tests in `server/server_test.go` (deny → 4401 close, accept → Authenticated reply, broadcast-stateless fans out across two clients).
- **Connection-level read-only (resolved):** `server.Options.ReadOnly func(docName, r) bool` marks a connection read-only; the sync handler then drops inbound document mutations (SyncStep2 / SyncUpdate: no apply, no broadcast) while still serving reads (SyncStep1) and still accepting awareness. Enforced in `internal/sync/handler.go` via `Conn.ReadOnly`.
- **Token-scoped permissions resolved on main:** `OnAuthenticateRequest` grants a Hocuspocus key read-only access from its token and request. Per-field permissions remain outside the sync protocol.
- **Correction:** the original extension and fixture tests below used unprefixed frames. They did not establish compatibility with stock providers. The current provider CI job tests that path; legacy y-websocket Auth retains its original connection-close behavior.

### Cross-language y-websocket / Hocuspocus fixture (resolved)

- **Was:** byte-level wire format asserted only via hand-built fixtures in `framing_test.go` and pure-Go round-trip in `handler_test.go`.
- **Resolved by:** `testdata/gen/gen-sync.mjs` captures 6 envelope scenarios (SyncStep1 from empty + non-empty doc, SyncStep2 with array state, SyncUpdate incremental text insert, Awareness frame, QueryAwareness handshake) using y-protocols/sync + Hocuspocus outer-tag layout. `internal/sync/fixtures_test.go` decodes each via DecodeEnvelope and verifies Type / SyncSub / Payload match. Reverse-encode test for QueryAwareness (only deterministic-payload type) confirms byte-equality.

### Broadcast fan-out is O(N) per update, without batching (slow consumers resolved)

- **Where:** `server/server.go` `(*conn).broadcast`, `server/sendqueue.go`.
- **Resolved (1.28.0):** the write to each peer no longer runs on the broadcaster's goroutine. Each connection has a bounded send queue and its own writer goroutine; a broadcast only queues, so a slow or stuck client never delays its room, the awareness sweep or the backplane re-broadcast. A client that falls behind (`MaxSendQueue`, `MaxSendQueueBytes`, or a queued message older than `WriteTimeout`) is closed, with 1013 if it still reads (one that does not read is cut by its write deadline), and resyncs when it reconnects. Coalescing a slow client's queued updates into one, instead of closing it, was left out: it costs CPU and allocations on the slow path, only document updates merge, and the resync already recovers the document and presence.
- **Still open:** a broadcast queues one envelope per peer per update, with no batching window, so one fast producer in a very large room costs O(N) queue appends per update. Batch updates within a short window if a workload shows that cost dominating.

### yserve dropped a client whose ping came during a long write to it (resolved in 1.37.0)

- **What:** the server answers a WebSocket ping from its read loop, and the pong needs the connection's frame lock. coder/websocket gives up on the lock after 5 seconds, and the read error ends the connection, so a ping that arrives while the server spends more than 5 seconds writing one message to that client drops it. Browsers do not ping; the Go client does since 1.35.0, after half its `LivenessTimeout` without reading a byte, so it does not ping while a message to it is arriving. The window is a server write that starts as the ping goes out and takes more than 5 seconds.
- **Resolved by:** messages over 32 KiB go out as fragments of 32 KiB, so the frame lock is free between them and the pong goes out within one fragment's write. Checked with a client reading 8 MiB at 1 MiB/s that pings mid-write, and with the stock y-websocket clients (which reassemble fragments).

### A shared Store gets released content twice (checked 9 Dec 2026)

- **Where:** `server/server.go` `forwardApplied`, `internal/encoding/update.go` `Applied.Own`.
- **What:** in a cluster on one Store, each edit is stored once, by the instance its client sent it to; an instance does not store what the Backplane brings (reearth/ygo's `Server.PersistLocalOnly` since its v1.58.0, here the only behaviour). One case stores bytes twice. A client's update can release content another instance's client sent, which this instance holds waiting because it came over the Backplane before what it depends on. This instance then stores its commit, and the commit carries the released content. The other instance had already stored that content as it came, with its waiting part. One row per edit, the released bytes in two rows. Reading the log merges them, so nothing is lost or wrong; the log is larger until a compaction. The reverse case stores nothing twice: an update that waits is stored as it came, so the relayed update that releases it stores nothing more. reearth's flag has the mirror case: it stores a relayed commit that drained local content, so an edit is stored once "in the common case". Pinned by `TestServer_Backplane_SharedStoreStoresEachEditOnce`.
- **When to address:** if a cluster's log shows it. The fix is to store the part of the commit that came in this update, without what it released: the commit's update cut to the IDs the update carries.

### Server.Close leaves live connections open (Shutdown since 1.68.0)

- **Resolved by (1.68.0):** `Server.Shutdown` closes them first, as Hocuspocus's `destroy()` does. It refuses new connections, keys and HTTP sync requests (503), closes every WebSocket with 1001, waits for the handlers (their disconnect hooks included) and the HTTP requests running, then runs `Close`, and reports final flushes that failed (`ErrFlushFailed`). Every requirement below is met: the work runs on a goroutine of its own and each caller waits within its own ctx; handlers are counted from entry (`wsHandlers`, `httpHandlers`, sealed); admission is refused before a load and again right before the insert, and a document loaded for a refused connection is let go; Backplane deliveries (live and the drain of a load) are counted and sealed before the outbox wait; final flushes go through `flushDoc`, which counts failures and recovers a Store's panic. Plan and reviews: SERVER_SHUTDOWN_PLAN.md, repro/server-shutdown in the docs repo. `Close` keeps its contract.
- **Remaining:** `OnLoadDocument` has no context, so a load in it that never returns keeps a Shutdown from finishing (its caller still returns on its ctx). `OnLoadDocumentContext` (1.69.0) and the Store's load end when Shutdown begins; still not cut short are a wait for the server's document lock, and `persist.LoadDoc` replaying what `GetUpdates` returned. A Backplane delivery Close drops may be stored nowhere (its own instance publishes even when its Store failed). yserve calls `Shutdown` on SIGTERM since 1.68.1.
- **Where:** `server/server.go` `(*Server).Close`.
- **What (as it was, and still is for `Close` alone):** `Close` flushes every document, evicts the idle ones and closes the Backplane, but does not close connections that are still open; they keep editing in memory, and their updates still go to the Store if it is open. `http.Server.Shutdown` does not close them either, because WebSocket connections are hijacked. Until 1.68.1 yserve exited after `Close`, which ended them; it calls `Shutdown` now.
- **When to address:** when an adopter closes a server inside a process that keeps running. Closing them (1001, going away) changes what `Close` does to live clients, so it needs its own release note.
- **Also (8 Dec 2026, from the review of yserve's webhook flags; resolved by `Shutdown`, yserve 1.68.1):** with a webhook, the disconnect requests of connections still open at shutdown were never sent, where Hocuspocus's `Server.destroy()` closes every connection first, waits for their hooks and stores, then finishes. A `Server.Shutdown` doing that needs the `Close` lifecycle reworked first. Requirements from four plan review rounds (repro/yserve-webhook/astra_plan_r2.md to r4.md in the docs repo):
  - bound `Close` itself: `OnLoadDocument` holds docsMu without a context, and the versioning join is unconditional;
  - count WebSocket handler lifetime apart from `totalConns`, which y-websocket refusals and admitted connections drop before their close and hooks;
  - seal Backplane callbacks before the outbox wait: a callback can queue a follow-up after `waitOutboxes`, and unsubscribe does not join running callbacks;
  - count flush failures where the flush happens, recovered panics included;
  - unwind a document loaded for a connection refused at final insertion.

### CloseDocument closes whole Hocuspocus sockets (1.52.0, kept in 1.53.0)

- **Where:** `server/document.go` `closeDocument`.
- **What:** a forced `Server.CloseDocument` closes, with 1001, every Hocuspocus socket that holds the document, so the socket's other documents reconnect too. Hocuspocus 4.8's `closeConnections(name)` closes one document of a socket: it sends that document a CLOSE message and queues the key's later frames until a new Auth.
- **Why it stays:** closing one document is worse for the clients. Provider 2.15.3 throws on a CLOSE message (`MessageReceiver.apply`, no case for it). Providers 3.4.4 and 4.8.0 handle it but stay attached without syncing: `attach()` is a no-op while attached, so only the application's `detach()` and `attach()` bring the document back; until then its edits queue on the server, and a full queue closes the whole socket anyway. A closed socket makes every provider version reconnect and sync each of its documents against the reloaded copy, without the application doing anything.
- **What a per-document close would need** (worked out and reviewed while preparing 1.53.0): the session reads frames on one goroutine and owns its keys on another, which takes close requests between frames; an admission that waits for a closing document serves those requests while it waits (two sockets that each hold one closing document and wait to admit the other's deadlock otherwise); close requests that cannot block on a session that has ended; the closed key gated until a Token, with the gate bounded and kept after a refused authentication; flow control and the idle and auth timers kept as the single read loop has them.
- **When to address:** as an option, default off, if an adopter asks for Hocuspocus's per-document behaviour and handles the provider's `close` event.

### A Hocuspocus key is admitted on its first frame when no auth hook is set

- **Where:** `server/hocuspocus.go` `hocuspocusSession.handle`.
- **What:** without `OnAuthenticate` or `OnAuthenticateRequest`, a frame for a new key admits the key whatever its type. Hocuspocus's server queues a new key's frames until an Auth message, with or without hooks. Providers always send Auth first, so they see no difference; a client that does not is served where Hocuspocus would hold it.
- **When to address:** with a reason to hold hookless keys; it changes what minimal clients and tests that skip Auth get.

### A provider's CLOSE for a key still waiting to authenticate drops its queued frames

- **Where:** `server/hocuspocus.go` `hocuspocusSession.handle`, `MessageClose`.
- **What:** ygo drops the key's queued frames at once. Hocuspocus queues the CLOSE with them and, after a later Auth, replays it, which closes the new connection.
- **When to address:** if a provider is found to send CLOSE before its Auth and then authenticate on the same key.

### Hooks that close a document their own connection holds wait until their context ends

- **Where:** `server/hocuspocus.go` (`OnAuthenticate`, `OnAuthenticateRequest`, `OnConnect`, `OnDisconnect` run on the session's read loop), `server/server.go` `serveWS` (`OnConnect` runs after the connection is admitted), `server/document.go` `CloseDocument`.
- **What:** `CloseDocument(ctx, name, true)` waits for every connection of the document to be released, and a connection is released on the goroutine its hooks run on, after they return. So the call returns only when ctx ends, and never with a context that never ends, when it comes from: a hook of a Hocuspocus session that holds the document on any of its keys; a y-websocket `OnConnect` for its own document. A y-websocket `OnDisconnect` runs after the release and is not affected.
- **When to address:** with the session loop above for Hocuspocus; for y-websocket, by running `OnConnect` before admission. Until then, call `CloseDocument` from a hook on its own goroutine.

### What the server sends on for an update (1.62.0)

- **Where:** `Server.forwardApplied`, `encoding.ApplyUpdateReporting`.
- **What it does:** for each applied update the server sends on what it changed in its document, to the connections, the Store, the Backplane and the hooks alike: nothing when the document held all of it; the transaction's update (yjs's `update` event) when it held part; the bytes as given when it had none of them, when part of them waits in the pending buffer, or when a block it already had cut an item for good; then the update of each follow-up transaction the commit ran (the format cleanup). y-websocket and Hocuspocus send the document's `update` event in every case.
- **Where it differs from sending the update event:**
  - All of an update new: the bytes go on as given and nothing is encoded (encoding the transaction's update walks the first struct to cut it at the start clock: 14 µs on a 10,000-character item, and two more state vectors of every client). The bytes hold what the client's transaction wrote; a deletion the integration itself makes (a map key overwritten by a concurrent write) is not in them, as before 1.62.0, and every peer makes it on its own.
  - Part of an update parked: the bytes go on as given, so the Store and the other instances hold the parked part too (an eviction would lose it, and an instance that later integrates the missing update from the Backplane does not publish what that released). yjs servers send and store nothing for a parked update. The same parked update sent again goes on again: it is not known to be held.
  - Content released from the pending buffer goes on with the update that released it, in the transaction's update, whether or not its own bytes reached every destination.
- **The Store:**
  - A write made on the server's side (`Document.ApplyUpdate`, an HTTP sync POST) is given to the Store as received also when the document held it or part of it. Its caller is told the write was stored, and the store of the write that first brought the content may still be running or have failed, here or on another instance. Only connections' updates save the Store rows.
  - Once a `StoreUpdate` of a copy failed, the Store is behind until the whole document is stored: every server write does that besides its own rows and returns those stores' errors (so a write that changes nothing can return `ErrNotStored`), and a connection's update does at most once a second (an outage then costs one whole-document encoding a second per document).
- **Known gaps:**
  - A copy that is behind and gets no further update is unloaded as it is: what the Store refused is lost with it, as before 1.62.0. Storing the whole document when a copy is parked, unloaded or the server closes would close this.
  - The whole document does not bring a replay of the log a cut a known block made through a surrogate pair: the log holds the item under the same IDs, uncut, and a replay takes the document's copy for known. Only the cutting update's own bytes do. A server write repeated after `ErrNotStored` stores them; a connection's cutting update that the Store refused is not sent again, and a reload then shows the pair where the clients show two U+FFFD.
  - The order updates are sent on in is not the order they were applied in when two connections write at once (the lock is released before the queueing). An update can be stored before one it builds on; `Flush` refuses to compact in that window (`ErrIncompleteLog`) and the log replays in any order.
  - A format cleanup runs only in a copy that knows the text as a text: nested texts always, a root text only once the application named it (`TextIn` in `Document.Apply`). In a cluster each instance that runs a cleanup stores and publishes its own, usually the same deletion once per instance. A receiver's cleanup goes through an outbox of 1,024 changes per document, off the Backplane's delivery goroutine; past that they are dropped and counted in a log line, and a panic of a hook there is logged, not raised. `Close` waits for the outboxes; a document unloaded while its outbox still holds a change is not waited for, and the outbox applies the change to the copy loaded in its place.
  - A block released from the pending buffer that hangs off collected content goes on as a GC run; if its reference cut a surrogate pair here, a peer that never held the block makes no such cut (yjs servers behave the same).
  - No public function applies an update and reports what it changed (reearth's `ApplyUpdateV1Held`); a transport built on the core forwards from `Doc.OnUpdate`, which fires only for a transaction that changed something.
- **When to address:** the whole-document store on unload, if a user loses data to a Store outage; a public apply-and-report, if a custom transport asks for the parked case.

### Webhooks: where they depart from Hocuspocus 4 (1.63.0, create in 1.66.0)

- **Where:** `server/webhook`.
- **What:**
  - `create` (1.66.0, `OnSeed`) runs beside the first connection's sync, not before it as Hocuspocus's `onLoadDocument` does: a client that syncs while the request runs sees the document empty and gets the seed as an update, and a root a client writes first is not seeded. Blocking the sync would need barriers in both transports, a buffering reader for Hocuspocus's shared socket and eviction protection (plan review, `K14B_CREATE_PLAN.md`).
  - The seed is stored and reported to `OnChange` (so the change webhook posts the seeded document); Hocuspocus stores it with the next change and reports none. HTTP sync and server-side opens do not seed (Hocuspocus has no HTTP path).
  - The seed's items take a client ID derived from their bytes (53 bits, bit 52 set), where Hocuspocus draws a random one: two instances seeding one document from the same answer hold one copy. A real client using an ID in [2^52, 2^53) could meet it, with a chance of about 2^-52 per pair. A custom `ToYdoc` or an application `OnSeed` returning random IDs seeds twice in that case, as two Hocuspocus instances would.
  - A field that fails to convert leaves no root in ygo; Hocuspocus's empty check (`doc.get`) created the root, empty, which holds nothing on the wire.
  - An object-valued node attribute in the ProseMirror JSON is written with its keys in ascending order (a Go map, README); y-prosemirror writes the JSON's order. Two of its keys that differ only in a lone surrogate become one key there, where yjs keeps two entries. (Mark attributes keep both: their hash and their format value match yjs's bytes, though ygo reads such a format value back with the keys merged: "Wire details yjs reads that ygo does not", (2).) Attribute specs' `validate` is not run (StarterKit has none). A mark or node type named like an `Object.prototype` member (`toString`) is "not in this schema" here, where JavaScript's lookup finds the prototype's function and fails differently.
  - `requestHeaders` are the upgrade request's headers in Node's form (Hocuspocus 2 and 3); Hocuspocus 4 sends `{}` (its hooks get a web `Request`). Go's `http.Header` keeps no order, so the names are sorted, where Node keeps the order they came in; parameters keep theirs.
  - The document's roots are written in name order; Hocuspocus keeps the order the document first saw them. A root typed as Map or Array by server code is read as a fragment (ygo records no type for those roots, so it cannot tell them from an untyped one); Hocuspocus throws.
  - A connection's context is a Go value: an answer merged into it keeps no key order, and a context of the application's that is not a `map[string]any` is kept as it is with the answer dropped. A text answer is spread by characters as Hocuspocus does, but a character outside the Basic Multilingual Plane stays whole under its first index (JavaScript gives each half its own).
  - Retries are best effort: a request the receiver processed but answered too late is sent again (the same bytes); after the retries an update request's updates are dropped, and later updates may build on them. Past 16 MiB of a document's updates waiting (merged first), the oldest are dropped, with a line.
  - The format cleanup after a change keeps the change's context in the window; Hocuspocus empties it when the cleanup is the window's last change.
  - Per instance: a change that came over the Backplane is sent by the instance its client wrote to. Hocuspocus with Redis fires onChange on every instance.
  - In `toString` of a type inside a text (y-prosemirror writes it as the text node's text), a format whose key is `__proto__` is left out, where JavaScript's for...in would walk the prototype it sets.
- **When to address:** when a receiver depends on it.

### HTTP sync: what it does not do (1.54.0)

- **Where:** `server/http_sync.go`.
- **What:**
  - POST takes V1 updates only. A V2 body would be converted to V1 before it is applied and sent (connections are sent the bytes as given when all of them are new), and the conversion changes values yjs's V1 cannot carry and grows without a cap; there is no strict V2 validator either.
  - An ETag belongs to one loaded copy of a document. Without `DocIdleTimeout` a document no client holds is loaded for each request, so polls of it never get 304. A tag from the document's content would survive reloads, but kept per revision it could name a newer state than the body it came with.
  - No CORS headers; browsers on other origins need the adopter's middleware.
  - Document names are checked (empty, invalid UTF-8, control characters, over 1,024 bytes) for HTTP requests only; WebSocket requests take whatever `DocNameFn` returns.
- **When to address:** V2 POST with a strict V2 validator and a bound on the V1 size; content tags if pollers of documents no client holds ask for 304s.

### Redis backplane: what it does not do (redis/0.1.0)

- **Where:** `server/backplane/redis`.
- **What:**
  - A gap (a stream trimmed or expired past a reader, or Pub/Sub messages lost while a connection was down) is counted and logged, not healed: a document that stays resident keeps missing those updates (and every later update of the same clients waits for them) until it is reloaded from the Store. NATS core and JetStream behave the same.
  - Updates refused because the publish queue was full (`ErrQueueFull`, Redis unreachable for that many updates) are not sent; the server logs them (at most one line a second, with the count) and readers count them as gaps.
  - Its default logger is `slog.Default()` as it is when the backplane is built; the core reads it at each line.
  - Gaps are counted when a later entry of the same instance arrives: lost updates at the end of a stream, with nothing after them, are not counted.
  - On a Redis Cluster all Streams keys share one hash tag, so the backplane uses one shard. Sentinel and Cluster are not tested beyond refusing replica reads.
  - A Streams reader with more than 256 documents reads those past the first 256 without waiting, so their updates can take up to the read block (250 ms) to arrive.
  - Instances on Pub/Sub only and on Streams only do not see each other; moving goes through `NewBoth`.
  - Readers blocked in a read on a silent network outlive `Close` until the client's own timeouts end the read.
- **When to address:** healing gaps, with a server hook that reloads a document's stored state into the resident copy when an adapter reports a gap; per-slot reads if one shard becomes the limit.

### A backplane delivery can reach a document the server let go (resolved, narrowed)

- **Was:** the Backplane contract lets a call admitted just before unsub run after it (unsub does not wait, so onUpdate may unsubscribe; NATS core, JetStream after the 11 Dec 2026 fix, Redis and the in-memory backplane all work this way), and the JetStream adapter kept delivering for as long as nats.go took to tear its consumer down. Such a call applied the foreign update to the copy the server had let go: its observers ran, and a follow-up its commit made (a format cleanup) went through the outbox, which stores and publishes it, reports it to OnChange, and applies it to the copy loaded in its place (`sendOwnChange`). Nothing diverged, but a copy nobody serves did work with effects outside it. Found when `TestJetStream_UnsubStopsDelivery` failed in the local gates, 11 Dec 2026.
- **Resolved by:** each copy has a stop flag (`docState.bpStopped`), set under the registry lock as the copy leaves the registry and before every unsubscribe (CloseDocument unsubscribes before its final flush, while the copy is still registered as closing); a delivery to a stopped copy is dropped.
- **Remaining, accepted (checked 22 Dec 2026):** a delivery that read the flag before it was set still applies, and completes as in a resident copy: the copy changes, an observer an application registered on it (through `Document.Apply`) runs, a `Change.Doc` read later shows the update, and a follow-up its commit made is stored, published, reported and applied to the copy now resident. All of it is the document's real content: nothing diverges or is lost. Closing the window would take an eviction that waits for deliveries in flight, and an eviction can run inside one (an observer closing the document), where the wait could never end. Dropping such a follow-up instead would lose changes: one made before the copy was let go can be queued after it, and the instance a client wrote to may make no cleanup of its own (`TestRelay_ClusterCleanupOfTheReceiver`). `TestBackplaneResidency_DeliveryPastTheCheck` and `TestBackplaneResidency_QueuedBeforeLetGoGoesOut` keep both. A load that fails before its copy is registered only buffers what arrives; the buffer goes with it. The outbox's own reconciliation (`sendOwnChange` applying a change to the copy now resident) looks that copy up and applies without the flag: if it is let go in between, the change reaches it, and the Store holds the change when it was stored.

### JetStream backplane: a consumer reset can swap two deliveries (resolved)

- **Was:** the ordered consumer's `Consume` advances its cursor and releases its lock before it calls the adapter's handler; a reset in that gap (after a reconnect) resumed after the message still on its way, so the replacement consumer's next message reached onUpdate first. Reproduced on 15 Dec 2026: with message 3 held before its delivery and `ForceReconnect`, message 4 arrived first, 3 times out of 3 (`TestJetStream_OrderAcrossAReconnect` against the old code).
- **Resolved by (nats/Unreleased):** one delivery loop per subscription over the ordered consumer's `Messages()` / `Next`, which resets inside `Next` and hands out the next message only after onUpdate has returned. The loop alone stops its iterator (a Stop from unsub could race nats.go installing a replacement inside `Next`); resets make one attempt (`MaxResetAttempts: 1`), and when one fails the loop makes a new consumer after the last stream sequence `Next` returned.
- **Remaining:** unsub and Close wait for nothing, but the loop ends only after what it is in: a reset's one attempt (up to nats.go's 10 s request timeout) or the onUpdate call running. A connection the caller closes while the loop waits between failed rebuilds is noticed at the end of that wait (up to 10 s) and the attempt after it. Closing nc does not end the wait early: the loop waits on its own context, which only unsub and Close cancel.

### Server logging: what it does not do (1.55.0)

- **Where:** `server/log.go`, `docs/logging.md`.
- **What:**
  - Limited lines (one a second per event) report the lines skipped since the previous one on the next line; those skipped after the last failure are never reported. Under concurrency only the total is exact. The limit is per event, not per document, so a second document's failure within the second shows only in `suppressed`.
  - Store, `OnLoadDocument` and Backplane error text is logged as returned (bounded); an adapter that puts secrets in its errors puts them in the log. On the client, text the server chose (a permission-denied reason) is logged as received.
  - A malformed `OriginPatterns` entry is reported once at `New`, but coder/websocket also writes a line through the standard `log` package at every handshake that checks it.
  - Documents loaded and unloaded are not logged.
  - `yserve` and `ygo-server` take no log flags until their next release.
- **When to address:** a per-document limit if operators need every failing document named; document lifecycle lines if asked.

### Examples: what they do not cover

- **Where:** `examples/`.
- **What:**
  - The collab-editor page (CodeMirror with y-codemirror.next from esm.sh) is not run in CI: it was driven in headless Chrome by hand (two tabs typing, an emoji replaced, cursors, presence, no duplicate yjs); CI checks the served page, its pinned imports and the server side.
  - Resolved in 1.58.0: peer-sync exchanged bare state vectors and updates, since the core package had no public y-protocols framing. It now sends y-protocols messages with package [`protocol`](../protocol), which any transport can use.
- **When to address:** a browser job when the page grows.

### TestHocuspocusAwarenessBackplaneAndSweep failed once in CI

- **Where:** `server/hocuspocus_test.go` (`TestHocuspocusAwarenessBackplaneAndSweep`), CI run 46596378236 (Go 1.27.4, linux), 1 December 2026.
- **What:** the test failed in 0.01 s with "sweep did not remove presence": the second presence message the Hocuspocus key on the other instance received was not the sweep's removal (which cannot arrive before the one-second sweep interval) and left the relayed state in place. The commit changed no server code. 300 runs under `-race` at one and two CPUs (Go 1.26.3, macOS), 300 at two and four CPUs (Go 1.27.4, linux/arm64 in Docker) and 200 plain runs did not reproduce it; a rerun of the job passed; it had not failed in the 60 CI runs before.
- **When to address:** find which presence message a Hocuspocus key can receive right after a relayed one (a reproduction under Go 1.27 on linux first); until then a CI failure of this test is rerun.

### yserve: the HTTP sync token guards HTTP only

- **Where:** `cmd/yserve` (`-http-sync`, `-http-sync-token`).
- **What:** the WebSocket and Hocuspocus endpoints on the same URLs take no token (yserve has never authenticated them), so the token protects HTTP sync alone; yserve warns at start. `-origins` defaults to any origin for WebSocket, as before.
- **When to address:** a yserve flag for WebSocket authentication (a token checked in `OnConnect`/`OnAuthenticate`), then one token for both.

### Package attribution: where it departs from the yjs 14 beta (1.60.0)

- **Where:** package `attribution`.
- **What:**
  - A decoded IdMap whose attribute or name ID skips ahead is an error; yjs reads it into a list with an undefined entry and throws when it writes the map.
  - `InsertIntoIdSet(s, s)` (a set into itself) doubles its ranges once; in yjs it pushes onto the array it reads until the array is too long.
  - yjs's IdRanges share mutable range objects with an IdSet they were inserted into, so a later add to one can lengthen a range of the other; ygo copies ranges, and does not reproduce that.
  - A client whose ranges were all zero-length (an IdSet decoded from V1) has none once read; adding to it works in ygo, while yjs's IdRanges.add throws on the empty list.
  - Clocks, lengths and range ends past 2^53 and clients past 2^53-1 are refused by the decoders and by `UpdateIdRanges`, and are not yjs's in the operations: yjs holds them as JavaScript numbers and rounds them.
  - `UpdateIdRanges` (and so `Stamp`) refuses legacy `ContentJSON` and a V2 string cut inside a surrogate pair, as the core's update utilities do; yjs reads them.
  - A `__proto__` key in a decoded object value stays a key (as in the core's Any decoding); yjs makes it the prototype and drops it from the value, so such an attribute fingerprints and encodes differently.
  - Normalising a map's ranges (on its first read) is yjs's algorithm: many overlapping ranges with different attributes cost time and memory quadratic in their number. Decoding itself is bounded by its input.
  - `Stamp` with `OnChangeFrom` records the first stamped change, which the server's order decides: it calls `OnChangeFrom` after the broadcast, the `Store` write, a flush, the Backplane publish and `OnChange`.
  - A Go map in an attribute value goes out in JavaScript enumeration order of its keys (index keys, then the rest sorted), as the core writes maps; a JavaScript object keeps insertion order, so an object built in another order there fingerprints and encodes differently. A decoded value keeps its order.
  - `ContentIds` and `ContentMap` follow yjs main's composition; no published yjs has them to compare with.
  - Rendering (1.61.0): where yjs throws (a map key with no piece to render, in `diffDocsToDelta` with a collected next document and past a snapshot), `Render` leaves the key out, which for a snapshot also hides the key's value at the snapshot (yjs looks only at the key's current item); ygo's output for those 18 fixture cases is pinned in `testdata/attribution-render-divergent.json`; a map value held as string content renders its last character, where yjs renders its last UTF-16 unit; a subdocument's roots render by their content (text, map or array), where yjs renders each as the type the application asked for and a root nobody asked for as nothing; yjs's rendering can change the document's item content and its diff manager its own ranges, ygo changes nothing; `StaticDiff` is computed once, without yjs's observers and suggestions (`acceptChanges`, `rejectChanges`); a packed run of values renders one retain or delete per piece in yjs, so a run ygo's store squashed where yjs keeps it split would render with fewer pieces (no fixture shows it).
- **When to address:** when yjs 14 is final, re-check every format and rendering against it (regenerate both fixture sets with the final version), and port the live diff manager (suggestions) if it is still there.

### The sender of a change: what OnChangeFrom does not say (1.59.0)

- **Where:** `Options.OnChangeFrom`, `OnConnectContext`, `OnAuthenticateContext`.
- **What:**
  - The sender of the bytes, not the author of the items: a reconnecting client's SyncStep2 carries others' items, and those the server lacked are reported as its change; content that waited in the pending buffer is reported again with the update that released it, under that update's sender. Since 1.62.0 an update that changed nothing no longer fires (see "What the server sends on for an update").
  - A context replaces the previous one whole. Hocuspocus merges the objects its `onConnect` and `onAuthenticate` return; here the token's context wins over OnConnectContext's on a Hocuspocus key.
  - `AuthenticateInfo` has no `ConnID`: a key's connection is created when it is admitted, after its token is accepted.
  - A refused renewal drops the frames that reach the server afterwards; it cannot take back the provider's document. A provider that authenticates again (or a new token on the same socket) syncs what that document holds, edits made under the refused token included, and they are attributed to the new token, as a reconnecting client's are.
  - An update received from the Backplane fires neither hook (Hocuspocus fires `onChange` for Redis-relayed changes too); a token renewed with the older auth hooks is still only acknowledged.
  - Since 1.63.0 `Change.Doc` reads the copy of the document the change was made to, also later (package `server/webhook` sends it a while after); `OnDisconnectContext` gets a leaving connection's request and context; `CloseDocument` and `Close` wait for disconnect hooks already running, at most the close limit.
- **When to address:** the merge and a ConnID before admission when asked; the rest is by design.

### A panicking callback: where ygo departs from yjs (1.58.1)

- **Where:** `TransactionMut.Commit`, `Doc.OnAfterTransaction`, `Doc.OnUpdate`, `Doc.OnUpdateV2`, `Doc.OnSubdocs`.
- **What:** yjs calls observers with `callAll` (every one runs, the last exception goes on), and so does ygo. Document events in yjs (`afterTransaction`, `update`, `updateV2`, `subdocs`) go through lib0's `Observable.emit`, which stops at the first throwing listener; a throwing `update` listener also skips the rest of yjs's cleanup and leaves the document unable to clean up later transactions. ygo runs every handler of those events, finishes the commit and its follow-ups, releases the lock and then re-raises the last panic. Only the handlers' behaviour after a panic differs; the bytes, the order and the format cleanup decision are yjs's.
- **Also:** `runtime.Goexit` in a callback (a test helper's `t.FailNow`, say) cannot be stopped: the goroutine ends and the lock is released, but the rest of that commit (the other callbacks, the update handlers, the follow-ups) does not run, and a server path that applied the update does not forward it.
- **When to address:** not planned: stopping at the first handler would lose updates for persistence and relays registered after it; Goexit is the goroutine's own decision.

### MergeUpdates follows yjs where yjs hides text

- **Where:** `MergeUpdates`, `MergeUpdatesV2`.
- **What:** where an update's struct waits on a struct no update carries and starts before other structs on the same clocks (for example a long struct of a client next to that client's per-keystroke updates), yjs's `mergeUpdates` keeps the waiting struct on those clocks, and on reading, the text after it waits too: 20 keystrokes merge into 3 or 4 characters until the missing struct arrives. ygo writes yjs's bytes. `persist.MergeUpdates`, which compacts a Store's log, is not affected (it integrates the updates into a document and refuses a log with unmet dependencies), nor is `EncodeStateAsUpdate` of a document holding such a struct (its bytes and text match yjs's). reearth/ygo departs from yjs here (their 1.57.2).
- **When to address:** check whether a backplane lane's coalescing (`MergeUpdates` of a queued run) can meet this shape; report it to yjs if it is a yjs bug.

### Package protocol: what it does not do (1.58.0)

- **Where:** `protocol/`.
- **What:**
  - Hocuspocus' stateless messages (5 and 6) are read only as a type and the rest of the bytes; there is no reader or writer for their string.
  - The two auth dialects cannot be told apart by their bytes: y-protocols' permission denied reads as a Hocuspocus token message. The caller reads with the dialect of the server at the other end.
  - lib0 throws on a string that is not valid UTF-8. A token, reason or scope that is not is written with U+FFFD for each bad byte, so a peer can read it; a routing key that is not is refused (`ErrInvalidKey`), since a replaced key would name another document.
  - `ReadRecord` frames are this package's (a varuint length): neither y-websocket nor Hocuspocus defines a framing for byte streams, so both ends of a stream must use it.
  - A varuint past 2^53 is read whole, where lib0 throws: for a tag that changes only which error, and a length that large is refused as cut short.
- **When to address:** a stateless reader/writer when someone asks; the rest is by design.

### Persistence: every SyncUpdate is stored as a separate row

- **Where:** `server/server.go` `(*conn).maybePersist` calls `Store.StoreUpdate` per envelope.
- **What:** an active doc with 1000 small edits accumulates 1000 rows in the underlying store before any compaction runs. Flush runs only on the last-disconnect path (see `releaseConn`). For an always-connected doc, the log grows unbounded between server restarts.
- **When to address:** with an in-server auto-flush heuristic. Simple shape: per-doc counter, when N >= 200 schedule a Flush. Pre-condition: lift `Flush` to be safe under concurrent `StoreUpdate` (it already wraps everything in a SQLite transaction, but rest of the API surface should be audited).

### V2 update encoding (resolved)

- **Where:** `internal/encoding/{encoder_v2.go,decoder_v2.go,update_v2.go}`. Public `ygo.{EncodeStateAsUpdateV2,EncodeDiffV2,ApplyUpdateV2}`.
- **Resolved by:** 4 commits over 16 May 2026.
  1. `internal/lib0/rle.go` — RLE primitives (Rle / UintOptRle / IntDiffOptRle / StringEncoder) + 16 unit tests + 16 JS lib0 cross-language fixtures (`7634a53`).
  2. `internal/encoding/encoder_v2.go` + `decoder_v2.go` — column buffer plumbing, 15 round-trip tests (`9104ab8`).
  3. `internal/encoding/update_v2.go` — `Update.EncodeV2` / `Update.DecodeV2` / `ApplyUpdateV2` / `EncodeStateAsUpdateV2` / `EncodeDiffV2` + `EncodeContentV2` / `DecodeContentV2` + V2 DeleteSet diff stream. 10 tests cover Map / Array / Text / DeleteSet / XmlElement / cross-client / incremental diff / V1↔V2 incompat / bad-flag rejection / empty-doc baseline (`3f37287`).
  4. Cross-language V2 fixtures: `testdata/gen/gen-yjs-update-v2.mjs` captures `Y.encodeStateAsUpdateV2` for 29 scenarios (24 mirroring the V1 set + 5 RLE-flexing scenarios that exercise many-keys / large pushes / long strings / monotonic-delta runs). `internal/encoding/v2_fixtures_test.go::TestFixtures_DecodeApplyJSYjsV2Updates` decodes each via `DecodeUpdateV2`, applies via `Update.Apply` (shared with V1), verifies state. All 29 pass under `-race`. CI workflow extended.
- **What still defers:** Hocuspocus V2 sync envelope message codes (4 = SyncStep V2, 5 = SyncDone V2) are not wired into the server; current server uses V1 envelope codes (1/2/3). Adopters needing V2 sync would lift the envelope first. The V2 codec itself is wire-compat-proven in both directions via `cmd/gen-go-fixtures` + `validate-go-fixtures.mjs`.

## Awareness layer

### Cross-language JS y-protocols fixture (resolved)

- **Was:** awareness had only hand-built byte fixtures plus pure-Go round-trip tests; no proof against y-protocols' `encodeAwarenessUpdate` output.
- **Resolved by:** `testdata/gen/gen-awareness.mjs` captures 6 scenarios (name+color, cursor position, two clients, empty state, unicode, set-then-removed); `internal/awareness/fixtures_test.go` decodes each via Apply, verifies state map matches JS via structural JSON equality, plus reverse-direction encode test for single-client scenarios. Wired into CI's fixtures job; runs on every push. Also flagged a JS-impl quirk: `encodeAwarenessUpdate` iterates the caller-supplied client list which is normally `getStates().keys()` (excludes removed), so capturing removal entries requires explicitly passing `meta.keys()` instead.

### Apply reports self-eviction as removed (resolved in 1.31.0)

- **Was:** when a remote tried to evict the local client and the local clock was bumped instead, `Apply` reported the local client in `Summary.Updated` and fired no `OnChange`; the entry said this matched the reference, which it did not.
- **Resolved by:** the event classes y-protocols applyAwarenessUpdate reports, for every entry. Self-eviction is reported removed through both `OnChange` and `OnUpdate`, and the local state stays and goes out with the next heartbeat at the bumped clock. The other classes:
  - a client never seen is added;
  - a client seen before is updated, a revival included, and in `OnChange` only when its state differs;
  - a null from a client seen before is removed, also when it was removed already.

  `OnChange`'s `Updated` used to carry the added and removed clients too.

### Awareness clocks, order and events now follow y-protocols (resolved in 1.31.0)

- **Was:**
  - The first local state went out with clock 0. A y-protocols receiver that has not seen a client takes only a clock above 0 (its default), so a Go client stayed invisible to JavaScript peers until its next state.
  - `RemoveState` and `SweepOutdated` raised a remote client's clock, so the client's next state, one clock up, looked stale and was dropped.
  - `update` fired before `change`; listeners and "everyone" encodings followed Go map order, so the bytes of a snapshot changed from run to run.
- **Resolved by:**
  - The first state goes out at clock 1, as y-protocols' does after its implicit `{}` at 0, without creating a `{}` participant: a passive server room stays empty.
  - Removing a remote client keeps its clock, and the removal goes out at that clock, which receivers holding the state accept.
  - `change` fires before `update`; listeners run in registration order.
  - Clients keep the order their states appeared (`ClientIDs`, `EncodeLive`). `Encode(nil)` lists them in it, then the tombstones in removal order (the tombstone half is this package's own policy).
  - The fixture test that said it compared clocks now does.
- **Still different:**
  - ygo takes an unseen client's state at clock 0, which y-protocols ignores. Kept so that ygo clients from before 1.31.0, which send their first state at clock 0, are not hidden from a newer server for a heartbeat.
  - ygo has no implicit `{}` state, so a client's first `SetLocalState` is reported added where y-protocols reports its first `setLocalState` updated (its `{}` was there).

### Go client presence (resolved in 1.34.0, 1.35.0 and 1.37.0)

- **Was:** the `client` sent its awareness state once per change and never renewed it, so the server's sweep and every y-protocols peer removed an idle client 30 seconds after its last change. On a reconnect it sent the state at the clock the server had kept for the removal, which the server refused. It kept peers' states across a reconnect, so one that left in between stayed. A removal of itself (the server ending an older connection of it late) bumped its clock and sent nothing, though the entry above said the next heartbeat would carry it: there was none.
- **Resolved by:** the client renews its state at half of `Options.AwarenessTimeout`, checking every tenth of it (at least every 100ms); sends it one clock up on every new connection; drops peers' states and their clocks when an open connection closes (`Awareness.ForgetRemote`), after synced turns false, as y-websocket does, and leaves them alone on a failed dial; and sends its state again at once when it reads a removal of itself while the state is set.
- **Resolved in 1.37.0:** the client drops peers it has not heard from for `Options.PeerTimeout` (30 seconds by default), as y-protocols removes a remote state 30 seconds after its last update; it relied on the server's removal broadcasts before.
- **Resolved in 1.35.0:** the liveness check. y-websocket closes its socket after 30 seconds without a message (`messageReconnectTimeout`) and reconnects; the Go client noticed a connection that died without a FIN or RST only when TCP did, and its dial had no bound. Now `Options.LivenessTimeout` (30 seconds) drops a connection on which nothing was read, no write made progress and a ping went unanswered, counting bytes on the TCP connection rather than whole messages, so a transfer slower than the timeout is not cut. Not on js/wasm.

### Resolved: server-driven timeout sweep + presence DoS hardening

- **Was:** `SweepOutdated` was exposed on `internal/awareness/awareness.go` but no goroutine drove it. The awareness type follows yrs (the embedder owns the lifecycle); the y-protocols JS impl runs an internal `setInterval` every `outdatedTimeout/10`. With no driver, a long-lived room accumulated stale presence entries and tombstone keys without bound, and `Apply` accepted unlimited fabricated clientIDs — both memory-exhaustion vectors against an exposed WebSocket server.
- **Resolved by:** the awareness type stays passive (no surprise lifecycle), but the `server/` layer now drives eviction. `server/awareness_sweep.go` runs a ticker at `AwarenessTimeout/10` (floored 1s, matching the JS cadence) that, per live document, `SweepOutdated`s silent clients, broadcasts the removals, then `PurgeTombstones` (a new GC that deletes tombstone keys older than `2*timeout`, reclaiming map slots). Three new caps close the DoS vectors: `decodeUpdate` rejects an entry count above `MaxUpdateEntries` (65536) **before** the count-driven pre-allocation (the length-prefix amplification attack) and a per-entry payload above `MaxStatePayloadBytes` (64 KiB); `Awareness.SetMaxClients(n)` bounds the distinct clientIDs one room tracks (server default 4096, `Options.MaxAwarenessClients`), and `handleAwareness` re-broadcasts only the entries the cap actually accepted (re-encoded from state), so a flood neither bloats the server map nor propagates to cap-less browser peers. Lifecycle is clean: the sweep goroutine starts in `server.New` and is joined in `server.Close`.
- **Remaining:** library callers using `internal/awareness` directly still wrap `SweepOutdated`/`PurgeTombstones` in their own ticker (by design); only the bundled server auto-drives it.

## XML types (mostly resolved)

### Resolved: XmlFragment / XmlElement / XmlText shipped

- **Was:** missing XML wrapper layer; ProseMirror / Tiptap / BlockNote unusable as JS clients against a ygo server.
- **Resolved by:** `internal/types/xml.go` ships `XmlFragment`, `XmlElement`, `XmlText` wrappers. XmlElement carries nodeName + attributes (Map-like via `branch.Map`) + positional children (Array-like via `branch.Start`); XmlText embeds the regular Text wrapper to inherit all rich-text methods. ToString renderers produce HTML-like output with sorted attribute keys. 11 tests cover Element/Attribute/RemoveAttribute, nested DOM round-trip, empty-element render (self-closing until 1.23.0, which writes `<p></p>` as yjs does), rich-text inside XmlText, wire round-trip preserves structure, cross-client structural-edit convergence, Range over children. The wire-format machinery (`ContentType` with optional nodeName) was already in place from the nested-type commit.
- **Remaining:** `XmlHook` (legacy JS Yjs embed type carrying an arbitrary opaque value) is deferred — yrs marks it as legacy too. No adopter has asked.

## Encoding layer

### Resolved: unbounded decode allocation (length-prefix amplification DoS)

- **Was:** the V1/V2 update, snapshot, id-set, state-vector, and Any-content decoders pre-sized slices/maps from a wire-supplied element count (`make([]Block, 0, blockCount)`, `make([]Range, rangeCount)`, `make([]block.Any, count)`, `make(map[string]any, count)`) with no bound. A fuzz harness turned a 9-byte update into a multi-terabyte `make()` — a memory-exhaustion DoS reachable from any peer over the sync wire, since `ApplyUpdate` is the integration entry for untrusted remote changes.
- **Resolved by:** a shared `checkDecodeCount(count, remaining)` guard (`internal/encoding/update.go`) rejects any count exceeding the input bytes available to decode it — every element consumes >= 1 byte, so the bound never rejects a valid encoding (verified: cross-language fixtures pass, and a 3000-block/12 KB update is accepted). Applied at all nine count-driven sites across `update.go`, `update_v2.go` (incl. `DecodeContentV2` and `readDeleteSetV2`), `idset.go`, `state_vector.go`, `any_codec.go`, `content_codec.go`. The V2 struct count is the exception: run-length columns let a V2 struct cost less than a byte, and since 1.45.0 it is bounded by a struct budget per update instead (see "V2 updates with more structs than bytes"). Found by the new fuzz suite (`*_test.go` `FuzzDecodeUpdate` / `FuzzApplyUpdate` / `FuzzDecodeUpdateV2` / `FuzzDecodeSnapshot` + awareness / sync / relpos targets); crashers are committed as regression corpus under `testdata/fuzz/`, and `.github/workflows/fuzz.yml` fuzzes the decode paths nightly.
- **Remaining:** the V2 block loop can still iterate up to the struct budget (max(input length, 1,048,576), since 1.45.0) on drained column streams (bounded, not amplified) because the RLE column readers return zero values rather than erroring on drain; making them error on drain is a deeper change deferred as low-priority (the count bound already removes the DoS).

## Persistence layer

### GetStateVector replays the full update log every call

- **Where:** `internal/persist/persist.go` `GetStateVector`.
- **What:** the helper builds a fresh `Doc`, replays every stored update through `Update.Apply`, then encodes the resulting state vector. Cost is O(total update bytes) per call. y-leveldb sidesteps this by caching the state vector in a `(docName, "sv")` meta row updated alongside each `StoreUpdate`.
- **Impact today:** correctness is unaffected; large documents (many MB of updates) pay a measurable latency on sync-protocol SV exchanges.
- **When to address:** when sync server lands and SV requests become hot. Either (a) maintain a meta column updated transactionally with every `StoreUpdate`, or (b) auto-flush at N updates so the replay walks a single snapshot.

### No auto-flush trigger

- **Where:** `internal/persist/sqlite/sqlite.go` `(*Store).Flush`.
- **What:** compaction is opt-in. Callers that never call `Flush` accumulate one row per `StoreUpdate` indefinitely. The log stays correct (replay produces converged state) but storage grows linearly with edit count.
- **When to address:** with the sync-server layer, which is the natural place to insert a per-doc heuristic (e.g. "flush after every 100 stored updates"). Until then, library callers either schedule their own periodic flush or accept the growth.

### modernc.org/sqlite dependency pin is fragile — RESOLVED (2026-08-13)

- **Where:** `go.mod`.
- **Was:** to keep `go 1.22` minimum compat we pinned `modernc.org/sqlite v1.29.10` plus its transitive `modernc.org/libc@v1.49.3`, `modernc.org/memory@v1.8.0`, `modernc.org/gc/v3@v3.0.0-20240801135723-a856999a2e4a`, `golang.org/x/sys@v0.30.0`, and told dependabot to ignore newer versions of sqlite and `coder/websocket`. By August 2026 that meant shipping a SQLite build from May 2024 (27 months old) in the layer that stores adopters' documents, to stay compatible with a Go release upstream no longer supports.
- **Resolved by:** raising the module floor to `go 1.25` — the older of the two Go releases upstream still supports — and dropping every pin. `go mod tidy` then picked `modernc.org/sqlite v1.56.0`, `coder/websocket v1.8.15`, `libc v1.74.4`, `memory v1.11.0`, `x/sys v0.47.0`, and removed `gc/v3`, `golang-lru/v2`, `strutil` and `token` from the graph entirely. The dependabot ignore rules are gone, so these track upstream again. Verified across the full suite under `-race`, with the persistence layer additionally run at `-count=10` (WAL and busy-timeout still applied from our DSN; both `BEGIN IMMEDIATE` regression tests still pass).
- **Cost of the fix:** the CI matrix retired `1.22`/`1.23`/`1.24` and is now `1.25`/`1.26`; adopters on those older toolchains stay on ygo v1.15.0.
- **Next step (November 2026, 1.47.0):** the core module's floor went down to `go 1.23`: SQLite and its users (`persist/sqlite`, `gomobile`, `cmd/yserve`, `cmd/ygo-server`, two examples) are nested modules at `go 1.26`, so adopters on Go 1.23-1.25 can use the core; CI tests the core at 1.23 (`GOTOOLCHAIN=local`) and stable. The last `modernc.org/sqlite` at `go 1.23` (before v1.44) was not an option: ten months of SQLite fixes behind.
- **Before that (October 2026):** `modernc.org/sqlite` 1.60 requires Go 1.26, and 1.25 left upstream support when 1.27 shipped, so the floor moved to `go 1.26` with sqlite 1.60.1 (libc v1.77.1, pinned to the version sqlite's own go.mod names) in the nested modules too; the CI matrix is `1.26` and `stable`. Adopters on Go 1.25 stay on ygo v1.22.x.

## Doc / Transaction layer

### A root typed in the transaction that integrated content into it while untyped

- **Where:** `TransactionMut.GetOrCreateBranch` and the `*In` accessors (`ygo.TextIn` and the others), `dispatchEvents`, the UndoManager's capture gate.
- **What:** yjs replaces an untyped root's placeholder object when `getText` first types it, and the transaction's changed entry keeps the placeholder, so a change made while the root was untyped reaches no observer of the typed root and no UndoManager scoped to it in that transaction. ygo types the same branch, so in that transaction such a change would reach both. It needs content integrated into the untyped root and the root typed in one transaction. Through the public API that cannot happen: an update applies in a transaction of its own, which cannot be opened inside another, and a root gets local content only through a typed wrapper. A root that got content in an earlier transaction and is typed later behaves as in yjs.
- **When to address:** if an internal caller ever applies an `Update` and types its root in one transaction.

### TransactionMut.Commit lifecycle (resolved)

- **Was:** Commit only released the write lock; squash, GC, observers, subdocument events and update emission were all missing.
- **Resolved by:** each step as its layer landed: commit-time squash with apply-side partial-overlap slicing (June 2026), GC of deleted content and nested subtrees, observers ordered as yjs fires them (1.21.0), subdocument lifecycle events, and per-transaction update events (`Doc.OnUpdate` / `OnUpdateV2`, 1.22.0). The order is documented on `TransactionMut.Commit` and follows yjs `cleanupTransactions` since October 2026 (entry "Commit-time squash runs before after-transaction handlers").

### GC of deleted nested-type subtrees (resolved)

- **Where:** `internal/doc/transaction.go` `(*TransactionMut).gcDeleted` + `gcNestedChildren`; `internal/store/client_blocks.go` `ReplaceWithGC`, and the merges in `mergeDeleted` / `MergeSession`.
- **What it was:** commit-time GC freed the content of a deleted leaf item but left a deleted nested type's children live in the store, byte-diverging from yjs (which collapses the whole subtree). Convergence always held; the gap was a re-encode carrying child items yjs had dropped.
- **Resolved by:** when a deleted item is a `KindType`, `gcDeleted` calls `gcNestedChildren`, which walks the branch's positional children (`Branch.Start` via Right) and keyed children (`Branch.Map` winners plus their overwritten Left-chain), recursing depth-first into nested-of-nested types, and replaces each child cell with a GC cell via `ReplaceWithGC`. The reference item itself still becomes `ContentDeleted`. The GC cells merge where yjs merges structs (since 1.49.0 only there, entry "GC of a deleted type merges its children's runs further than yjs"), so the children encode as yjs encodes them. Cross-language fixtures in `nested_gc_test.go` / `testdata/gen/gen-nested-gc.mjs` cover Map-in-Map, Array-in-Map, two-level nesting, and a nested type in an Array (positional parent); all byte-match `yjs@13.6.31`.

### Transaction lifetime not enforced

- **Where:** `internal/doc/transaction.go` `Transaction`, `TransactionMut`.
- **What:** yrs uses a `'doc` lifetime parameter on `Transaction<'doc>` so the borrow checker rejects code that retains a transaction past the doc's lifetime or past the explicit drop. Go has no equivalent. A caller can capture the `*Transaction` returned by `Doc.ReadTxn()` in an outer variable and use it after `Close()`, dereferencing a doc whose lock is no longer held.
- **Why deferred:** runtime checks (e.g. `t.closed` panic on every method) add overhead and noise. The contract is documented in the type doc; mature OSS Go projects (`database/sql.Tx`, `bbolt.Tx`) take the same documentation-only approach.
- **When to address:** if a real bug surfaces that's traceable to retained-after-close. Add a `valid bool` plus panic-on-stale-access; the cost is one branch per method.

### Origin observer dispatch not wired

- **Where:** `internal/doc/transaction.go` `TransactionMut.Origin`.
- **What:** yrs's transactions carry an `Origin` opaque value that observers see in events, used to e.g. tell local edits apart from remote-applied updates (`transaction.rs:1210-1288`). We expose the field but do not yet have an observer subsystem to thread it through.
- **When to address:** with the observer subsystem (paired with the V1 update emit step in the commit lifecycle).

### Subdoc tracking not implemented (resolved)

- **Resolved by:** the transaction's subdocument sets and `OnSubdocs` (see "Subdocument lifecycle events differ from yjs").
### Doc options surface is minimal

- **Where:** `internal/doc/doc.go` `Options`.
- **What:** yrs's `Options` carries an encoder version and a few other fields ygo does not. ygo has `DisableGC`, `ClientID`, `ClientIDBits`, `GUID` and, since the subdocument work, yjs's `autoLoad`, `meta`, `collectionid` and `shouldLoad` (`AutoLoad`, `Meta`, `CollectionID`, `DeferLoad`).
- **When to address:** option by option, when something consumes the value.

### ID and Item width: uint64 vs yrs u32

- **Where:** `internal/block/id.go` `ID.Clock uint64`; `internal/block/item.go` `Item.Len uint64`.
- **What:** yrs uses `u32` for clock and len; we use `uint64`. Costs 4 bytes per ID and per Item, accepts wire values up to 2^64-1.
- **Why intentional:** lib0 varuints can carry values up to 64 bits. Yrs would error on a clock above 2^32; we accept it. This is a defensive widening, not a bug.
- **When to revisit:** if memory profiling shows ID storage dominating allocations on large docs. Unlikely.

## Process / tooling

### Local pre-push lint (resolved on this commit)

- **Was:** CI lint kept rejecting pushes because local pre-push only ran `go vet` + tests, not gofmt and not golangci-lint. Two repeat incidents (`5d68d3c` gofmt; `085269d`/`58360cf`/`b1b117f` unused symbols). Local brew installs golangci-lint v2 while CI uses v1.64.8 — configs incompatible.
- **Resolved by:**
  1. CI workflow now pins `version: v1.64.8` (was `latest`). Reproducible.
  2. Root `Makefile` exposes `make check` (gofmt + vet + test + lint) and `make lint-install` (`go install ...@v1.64.8`) for the matching local linter.
- **Remaining:** add a `pre-push` hook installer once collaborators arrive. Tracked separately if needed.

### TestClient_SlowUploadNotCut has a thin margin on a loaded runner (14 Dec 2026)

- **Where:** `client/liveness_test.go` `TestClient_SlowUploadNotCut`.
- **What:** the test uploads 8 MiB through a proxy at 2 MiB/s with a 3-second `LivenessTimeout`. Once the client has handed the last piece to the kernel, nothing counts as progress until the socket's buffer has drained through the proxy and a pong comes back; on Linux that buffer can hold a few MiB, so the drain alone can take most of the 3 seconds. On 14 Dec it dropped the connection once in CI (the Go 1.23 leg, `-race`, the whole module's tests running beside it; 10.1 s) and passed on the rerun. It passed 8 of 8 in a Linux container limited to 2 CPUs with `-race`, at the commit and at the one before (6.0-6.2 s each), and 6 of 6 on macOS under load: a timing margin, not a change in the client. The default timeout, 30 seconds, leaves the same drain plenty of room.
- **When to address:** if it fails again: count the kernel's send buffer as pending progress, or give the test a timeout above the drain time of a full buffer at the proxy's rate.

### TestClient_AwarenessBackAfterStaleConnectionEnds failed once in CI (16 Dec 2026)

- **Where:** `client/awareness_renew_test.go` `TestClient_AwarenessBackAfterStaleConnectionEnds`; the server's removal of a connection's awareness clients (`releaseConn`, `sync.Conn.Disconnect`).
- **What:** in CI's race and coverage step on main at 18c3121, b did not see client a removed within 5 seconds after a's stale connection (half-open behind a proxy, a already reconnected) was closed; every earlier step had taken 0.27 s, so it was not a slow runner. Not reproduced in 750 runs: 300 with `-race` on macOS, 300 with `-race`, coverage and `-cpu 1,2`, 300 in a Linux container limited to 2 CPUs on Go 1.27 with race and coverage; not seen in the 200 CI runs before. The change at that commit touches subdocument Loads only. The test now reports, on that timeout, a's clock for itself before and after, b's clock and state for a, and how many awareness updates b got after the close: whether the server sent no removal (b got nothing) or b did not take one.
- **When to address:** when it fails again, from that report.

## Benchmarks

### B3.2 (Many clients set Object in shared Map) currently skipped

- **Where:** `benchmarks/b3_test.go` `BenchmarkB3_2_ManyClientsSetObject`.
- **What:** the upstream B3.2 spec writes a JSON `{a:1, b:"x"}` object as the Map value. Our `EncodeAny` does not support `map[string]any` payloads (panics with "unsupported value type"). The same gap blocks any Any TLV containing arrays / objects / buffers / bigint / float32.
- **Why deferred:** Any TLV was scoped to scalars in the MVP — see "Any type is a placeholder" entry above. Closing this unblocks B3.2 (and unlocks objects-as-values for adopters using Map for JSON-shaped configuration).
- **When to address:** with the broader Any TLV variant work. Implementation: extend `internal/encoding/any_codec.go` to handle the upstream lib0 Any tag set (tags 116-127 covering array / object / undefined / float32 / bigint / buffer).

### Cross-implementation benchmark harness (vs yrs) (resolved)

- **Resolved by:** [`benchmarks/cross`](/benchmarks/cross): the B1-B4 workloads as tapes both engines replay (ygo and yrs 0.28.2), a correctness check in CI (job `cross-yrs`: the same canonical documents, each engine reaching them from the other's V1, V2 and updates) and a timed run (`run.py bench`); results in BENCHMARKS.md, "Same-machine comparison with yrs".
- **Remaining:** yjs is not a player of the harness (its B4 numbers are measured separately, above that section). Results are from one machine.

### Slower than yrs: where (13 Dec 2026, updated 14 Dec)

- **Where:** BENCHMARKS.md, "Same-machine comparison with yrs" (ygo 540d821, yrs 0.28.2, Apple M3).
- **What:** against DESIGN.md's goal of 2x:
  - B3.1-B3.3, 489 documents each setting a key and sending their state to one: 2.05 to 2.09 times (about 8 before 14 Dec). What is left is the per-document and per-transaction allocation and the collection it drives: the transaction struct, `AddChangedType`'s maps, a new `IdSet` and `Pending` per applied update, `NewDocWithOptions` and `WithRoot` (each 6-12% of the bytes B3.1 allocates). Making the `IdSet` and changed-keys maps lazy took 4.5% of the bytes and about 2% of the time: under the 5% a change had to show (PERF_B3_B19 plan), not taken;
  - B3.4: 2.05 times (2.5 before). Each of the 489 clients parses the whole merger's state, so parsing dominates (`decodeBlock` and `decodeUpdateInto`: 64% of the bytes);
  - encoding B3.2, whose values are objects: 2.85 times (V1), 3.2 (V2). Go maps have no insertion order, so every encoding of an object sorts its keys into JavaScript's order (`anyval.ObjectKeys`: 28% of that encoding); yrs keeps the order;
  - V2 encoding: up to 3.0 times (B1.3, B2.1), over 2 on about half the workloads;
  - parsing: 1.0 to 3.2 times, over 2 on about half the workloads; a decoded number is boxed into an interface, an allocation per value;
  - prepends (B1.3, B1.10, B2.1): about 1.5 times.
- **When to address:** as performance work; the harness measures any change (`python3 benchmarks/cross/run.py bench B3.1`).

### A transaction's update is emitted when a live clock moved; yjs asks its afterState (14 Dec 2026)

- **Where:** `internal/encoding/transaction_update.go` `transactionChanged`; yjs `writeUpdateMessageFromTransaction` (`src/utils/Transaction.js`).
- **What:** both write a transaction's structs from the store as it is when the update is encoded (yjs `writeClientsStructs(store, beforeState)`). yjs emits the update only when the transaction deleted something or its `afterState`, taken at its cleanup, differs from `beforeState`; ygo emits it when any clock moved since the transaction started. They differ only when a transaction added no struct itself and a follow-up opened during its Commit adds structs before its update is encoded: yjs emits no update for that transaction, ygo emits one holding the follow-up's structs, which the follow-up's own update carries again. No public API opens such a follow-up, and ygo's own follow-ups (the format cleanup) only delete. The state vector snapshots (Unreleased) keep this as it was.
- **When to address:** if a follow-up that inserts is ever opened from a transaction that changed nothing.

## Client / mobile / server layers (added 2026-06-12 sprint)

### gomobile bind is not run in CI (resolved)

- **Was:** `gomobile bind -target=ios/android` was verified by hand; CI only compiled the package under pure Go.
- **Resolved by:** CI job `gomobile-android` binds the AAR and checks the generated Java API; job `gomobile-ios` (since 12 Dec 2026) binds the xcframework for device and simulator and runs the Swift tests in `gomobile/swift` on an iOS simulator. What that leaves out is in "iOS CI: what it does not cover".

### gomobile Map is string-keys / string-values only

- **Where:** `gomobile/types.go` `Map.SetString` / `GetString`.
- **What:** the bindable Map exposes only string values. Non-string values written by JS peers (numbers, nested types, embeds) read back as the empty string rather than a typed value, because `any` cannot cross the gomobile bind boundary.
- **Why deferred:** a typed-value bridge needs a tagged-union encoding (e.g. JSON per value) that adopters can decode on the UI side; out of scope for the first app-level SDK cut.
- **When to address:** when a mobile adopter needs to read non-string map values; add `GetJSON(key)` returning the value as a JSON blob, mirroring the bytes-level approach.

### gomobile awareness can only encode all clients

- **Where:** `gomobile/gomobile.go` `Awareness.Encode` (package-doc note).
- **What:** the per-client `[]uint64` selector of `internal/awareness.Encode` cannot cross the bind boundary, so the mobile wrapper exposes only encode-all. Fine for the common "broadcast my one entry" path the Client uses, but a caller wanting to encode a specific subset cannot.
- **When to address:** if a mobile adopter needs selective awareness encoding; add a single-ID convenience method.

### client offline persistence: delete-set redundancy and disk-full durability

- **Where:** `client/persist.go` (`persistNow`).
- **What:** the offline-first local store persists `EncodeDiff(doc, watermark)` on each change, which always re-emits the FULL delete set. For a delete-heavy document each persisted blob redundantly carries every prior deletion, so the log grows faster than the new content alone. Mitigated by `Flush` compaction every 64 writes and on Close; replay is idempotent, so it never corrupts state, only bloats the log between flushes.
- **Also:** on a `StoreUpdate` failure (e.g. disk full) mid-session the loop reports the error (via `OnError`, else a log line) and schedules one paced retry; but if the FINAL edit before shutdown fails to write and the retry also fails, that edit is absent from the local store (prior persisted state is intact, since `StoreUpdate` is atomic-on-error). This is a durability edge, not a replay-correctness bug.
- **Why deferred:** an exact per-transaction incremental encoder (new structs + only THIS txn's deletions, not the whole delete set) would remove the redundancy; a bounded retry queue with persistent backoff would harden the disk-full edge. Both are more machinery than the current sqlite-on-device target warrants.
- **When to address:** if a profiled mobile workload shows log growth between flushes, or if a durability-critical deployment needs guaranteed last-write persistence (then add a write-ahead acknowledgement).

### server auto-versioning assumes a single writer

- **Where:** `server/versioning.go` (dirty-set sweep).
- **What:** auto-versioning marks a document dirty on each persisted update from THIS server process, then versions dirty documents on a timer. A document written by a different process sharing the same database (multi-node / external writer) is not observed and would be under-versioned.
- **Why deferred:** the single-binary deployment yserve targets is single-writer by design (SQLite file lock). Multi-writer versioning needs a storage-level change feed.
- **When to address:** when a clustered / multi-writer deployment story lands (it would also need the Redis-relay path we do not yet have).

## Open questions captured but not resolved

The following are flagged in `docs/yrs-port-notes/block.md` § "Open questions" — re-read at the time the relevant code is touched:

1. **`BlockRange::last_id` off-by-one wart in yrs** (`clock + len` vs `Item::last_id`'s `clock + len - 1`). Affects skip blocks / delete set encoding; verify against Yjs wire format when porting the encoder.
2. **`ITEM_FLAG_MARKED` "not used atm"** — kept as a constant for bit-position equivalence with future Yjs versions; before declaring it dead, grep yrs for usage.
3. **`small-client` feature in yrs** (32-bit ClientID) — we accept 53-bit ClientIDs on the wire and generate 32-bit ones (as yjs); ignore this code path.
4. **`Item::PartialEq` semantics** — Go `EqualByID` matches by ID only, mirroring how yrs's derived equality reduces through `ItemPtr::PartialEq`. If full structural equality (content + flags + neighbours) is needed for tests, add a separate `EqualDeep` helper rather than overloading `EqualByID`.
5. **Format-attribute integration is a stub in yrs** (`@todo searchmarker`). For rich text we may need to consult upstream Yjs directly rather than trust yrs's path.

## How this file evolves

- Resolve an item: delete the entry. The git history preserves it. Do not strike-through; keep the file short.
- New deferral: add an entry. Always include the four headings (Where / What / Why / When to address) plus a Reference if upstream code or docs exist.
- A deferral that ages past 6 months without resolution becomes a candidate for either resolving or formally moving to "out of scope" status in DESIGN.md.
