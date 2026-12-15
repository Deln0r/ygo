# gomobile binding

App-level mobile SDK for ygo via [`gomobile bind`](https://pkg.go.dev/golang.org/x/mobile/cmd/gomobile),
the official Go cross-compilation toolchain for iOS and Android.

The main `ygo` package exposes an idiomatic Go API (`any`,
callbacks, generics) that `gomobile bind` cannot generate
bindings for. This subpackage wraps those types with a bind-safe
surface so an iOS / Android app can edit a document and render UI
while sync runs in the background.

## API levels

- **App level** — editable `Text` (`InsertAt` / `DeleteAt` / `String`,
  UTF-16 indices) and `Map` (string keys/values), `UndoManager` (with
  origin-scoped `WithOrigin` handles),
  cursor anchors (`Text.EncodeCursor` / `ResolveCursor`), and a sync
  `Client` (`NewClient` / `Connect` / `Listener`) that connects to a
  yserve or y-websocket server.
- **Wire level** — bytes-in / bytes-out (`ApplyUpdate`,
  `ApplyUpdateWithOrigin`, `EncodeStateAsUpdate`, `EncodeDiff`,
  `ObserveUpdates`) for adopters bringing their own transport.

## Offline-first storage

`Client.EnableOfflineStore(dbPath)` (call before `Connect`) persists the
document to a pure-Go on-device SQLite file. The document loads from it
on connect so the app is usable with no network, every change is saved,
and edits made offline sync up when a connection is next established:

```go
c := gomobile.NewClient("wss://collab.example.com", "note", doc)
c.EnableOfflineStore(appSupportDir + "/note.db")
c.Connect()
```

Pass the app's document path (e.g. `applicationSupportDirectory` on iOS).
No CGO, so the SQLite database needs no native library.

## Hocuspocus servers

`Client.SetHocuspocus(token)` (call before `Connect`) makes the client
speak the Hocuspocus protocol, for `@hocuspocus/server` 2, 3 and 4. The
URL is the server's, without the document name:

```go
c := gomobile.NewClient("wss://collab.example.com", "note", doc)
c.SetHocuspocus(userToken)
c.SetAuthListener(auth) // OnAuthenticated(scope), OnPermissionDenied(reason)
c.Connect()
```

`SetToken` replaces the token for the next connect or the server's
next token request. `Scope()` is `"read-write"` or `"readonly"` once the
server accepted the token; `Unsynced()` is the number of updates the
server has not yet confirmed. After a refused token the client tries
again no sooner than 30 seconds later; call `Close` to stop, which is
safe from the `AuthListener` (its calls run on goroutines of their own).
`AuthListener` is separate from `Listener`, so existing listeners keep
compiling.

## Observing changes

`Text.ObserveChanges` and `Map.ObserveChanges` deliver the exact change
of each transaction as a **Quill-style delta in JSON** — the shape a
native editor (or Quill / ProseMirror) applies directly, so the UI
updates only what changed instead of re-rendering the whole document:

```go
text := doc.Text("note")
text.ObserveChanges(listener) // listener.OnTextChange([]byte)
// delivers e.g. [{"retain":3},{"insert":"hi","attributes":{"bold":true}}]
```

Implement `TextChangeListener` / `MapChangeListener` /
`ArrayChangeListener` in Swift or Kotlin.
Callbacks run while the document lock is held: on the thread that made
the change, or on a background goroutine for what the Client receives.
Dispatch to the main thread before touching UI. Reading the document
from inside a callback (`GetMap`, `String`, any other call) deadlocks:
copy or decode the bytes, return, then read.

In Swift and Objective-C the bytes a listener receives are valid only
during the call: gobind hands Go's memory over without copying. Decode
them (`JSONSerialization`, `String(data:encoding:)`) or copy them
(`Data([UInt8](bytes))`) before the callback returns; a `Data` kept as
it arrived may read memory Go has reused. Kotlin and Java get a copy.

A shared type in a value (a nested Map, Array or Text, an XML node, a
subdocument) is `null` in every listener, as `GetJSON` reads it: read it
through `GetMap` / `GetArray` / `GetText`. The one exception is an XML
element or XmlText inserted as a child or an array item, which the deep
listeners and the XML listeners give as a snapshot of its subtree (below).
A map listener's `oldValue` is
there for an update or a delete, `null` for a stored null, and left out
for an undefined value, as `JSON.stringify` leaves it out.

### Deep listeners

`ObserveDeepChanges` on a `Text`, `Map` or `Array` takes a
`DeepChangeListener` and reports the type and every shared type nested in
it, one call per transaction, with the path to each changed type (yjs
`observeDeep`). For a text these are the types a peer embedded in it
(`ytext.insertEmbed(i, new Y.Map())`), which gomobile cannot read
otherwise:

```json
[{"path":[],"kind":"map","keys":{"title":{"action":"add","value":"a"}}},
 {"path":["list",2],"kind":"array","delta":[{"retain":1},{"insert":["x"]}]},
 {"path":["body"],"kind":"text","delta":[{"insert":"hi"}],"keys":{}}]
```

A path segment is a map key, an array index, or a text's UTF-16 index.
`kind` is `text` (the delta as `ObserveChanges` gives it, and `keys` for
the text's attributes), `map` (`keys`, adding `value`, the value after the
transaction), `array` (an inserted XML element or XmlText comes as a
snapshot of its subtree, as in the XML deep listener, where
`ObserveChanges` gives `null`; an inserted XML fragment is `null`) or `xml` (see
[Listening to an XML tree](#listening-to-an-xml-tree)). Events come
sorted by path length, as in yjs; a type created in the transaction is
reported only by its parent's event. Each handle holds one deep listener
apart from its `ObserveChanges` one; a new one replaces it, `nil`
detaches it, and another handle of the same type (`GetMap` returns a new
one each call) cannot detach it.

## Undo and origins

Every edit commits with the origin of the `Doc` handle it was made
through. `doc.WithOrigin("local")` returns a handle on the same document
whose edits, and the edits of every `Text` / `Map` taken from it, carry
`"local"`; an `UndoManager` created from that handle tracks `"local"`.
Apply a collaborator's bytes with an origin of their own and Undo never
reverts their work:

```go
local := doc.WithOrigin("local")
body := local.Text("body")
um := local.NewTextUndoManager("body")

body.InsertAt(0, "hi")                       // undoable
doc.ApplyUpdateWithOrigin(fromPeer, "remote") // not
um.Undo()
```

On the plain handle (origin `""`, meaning none) edits carry no origin,
and a manager created from it tracks exactly that. Plain `ApplyUpdate`
also commits with no origin, so it is captured too, as yjs's
`applyUpdate` without an origin is: use `ApplyUpdateWithOrigin` for
remote bytes. `um.AddTrackedOrigin(o)` / `um.RemoveTrackedOrigin(o)`
change the set afterwards (`""` stands for no origin). The built-in
`Client` applies remote updates with an origin of its own, so they are
never captured.

## Sending updates over your own transport

`doc.ObserveUpdates(listener)` calls `listener.OnUpdate(update, origin)`
after every transaction that changes the document, with a V1 update
holding exactly that transaction's changes, as yjs emits on
`doc.on('update')` (known exceptions in
[Compatibility](../docs/compatibility.md#known-differences)). Send it to peers or append it to a log; skip the
ones whose origin says they came from a peer. `origin` is the string
from `WithOrigin` / `ApplyUpdateWithOrigin`, `""` otherwise. One
listener per document; `ObserveUpdates(nil)` detaches it. Like the
change listeners it runs while the document lock is held.

## Rich text

`Text.ApplyDelta` is the write side of the round trip — the same
Quill-style delta `ObserveChanges` delivers, applied in one
transaction. A native editor produces a delta on user input and hands
it straight in:

```go
text.ApplyDelta([]byte(`[{"retain":3},{"insert":"hi","attributes":{"bold":true}}]`))
```

An insert value is a string (text) or a JSON object (an embed such as
an image); indices and retain / delete counts are UTF-16 units. For
discrete toolbar actions there are direct calls: `Format(index, length,
attributesJSON)` (bold a selection, `{"bold":null}` clears a key),
`InsertWithAttributes(index, text, attributesJSON)`, and
`InsertEmbed(index, embedJSON)`. Pair these with `ObserveChanges` and a
native editor renders and edits formatted text end to end.

A listener's delta is a notification, and one with `{"insert":null}` (a
null or undefined embed, or a shared type a peer embedded) cannot be
applied back: `ApplyDelta` refuses a null insert, as yjs `applyDelta`
does.

Inserts follow yjs. Text inserted without attributes (`Insert`, or
`InsertWithAttributes` with empty or `null` attributes) takes the
formatting in effect at the index, so typing at the end of a bold run
continues it and typing at its start does not. Text inserted with an
attributes object carries exactly those attributes, and `{}` means none:
other formatting in effect is closed around it. Embeds, and delta inserts
without `attributes`, carry no formatting unless they name it.

## Map, Array, and nested types

Beyond `Text`, the SDK binds the full shared type set. Values cross the
binding as JSON, so they carry numbers, booleans, strings, and plain
arrays / objects — byte-compatible with JS Yjs. A value is read as
`JSON.parse` reads the text and written as yjs writes that value (a whole
number as an integer); reads render as `JSON.stringify` writes, a NaN or
infinity a peer stored as `null` in its place, binary content as base64,
and a nested type as `null`. Object keys are written in ascending order.

```go
m := doc.Map("meta")
m.SetJSON("count", []byte(`7`))      // typed scalar; GetJSON reads it back
list := doc.Array("items")
list.PushJSON([]byte(`{"id":1}`))    // InsertJSON / GetJSON / ToJSON / DeleteAt
```

Types nest. `Map.SetMap` / `SetArray` / `SetText` and `Array.InsertMap`
/ `InsertArray` / `InsertText` create a child and return its handle;
`GetMap` / `GetArray` / `GetText` read an existing one back (returning
nil if the slot holds a different type), so an app builds and walks a
tree of collaborative objects.

## XML (ProseMirror / Tiptap)

`Doc.XmlFragment` is the root of an XML document tree — the model
ProseMirror and Tiptap map onto. `XmlElement` carries a node name,
attributes, and ordered children. `SetAttribute` / `GetAttribute` /
`AttributesJSON` handle string attributes; `SetAttributeJSON` /
`GetAttributeJSON` / `AttributesAnyJSON` handle attributes of any type,
as yjs `setAttribute` / `getAttribute` / `getAttributes` do (BlockNote
stores `level`, `checked`, `start` and `colwidth` as numbers, booleans and
arrays), and `HasAttribute` counts both; `XmlText` is a rich-text leaf whose `Text()`
handle exposes the full `ApplyDelta` / `Format` surface. `String`
renders the subtree as HTML-like markup:

```go
frag := doc.XmlFragment("prose")
p := frag.InsertElement(0, "paragraph")
p.SetAttribute("align", "center")
h := frag.InsertElement(1, "heading")
h.SetAttributeJSON("level", []byte(`2`)) // GetAttributeJSON("level") == `2`
p.InsertText(0).Text().InsertAt(0, "hello")
// frag.String() == `<paragraph align="center">hello</paragraph><heading level="2"></heading>`
```

An `XmlText` has attributes of its own too (`SetAttributeJSON` /
`GetAttributeJSON` / `AttributesJSON` / `RemoveAttribute`, yjs
`setAttribute` on a `YXmlText`).

### Listening to an XML tree

`XmlFragment.ObserveChanges` / `XmlElement.ObserveChanges` take an
`XmlChangeListener`; `ObserveDeepChanges` takes an `XmlDeepChangeListener`
and reports the node and everything under it, with paths. One listener of
each kind per handle; a new one replaces it, nil detaches. An event is the
core's `XmlEvent` (yjs YXmlEvent) as JSON:

```json
{"delta":[{"retain":1},{"insert":[{"nodeName":"p","attributes":{"align":"center"},
  "children":[{"nodeName":"#text","attributes":{},"delta":[{"insert":"hello"}]}]}]}],
 "keys":{"class":{"action":"update","oldValue":"a","value":"b"}},
 "childListChanged":true,"attributesChanged":["class"]}
```

An inserted child comes as a snapshot of its whole subtree taken in the
same transaction, so a native editor can build it without reading the
document again; its descendants get no events of their own, as in yjs.
`keys` adds `value`, the attribute's value after the transaction. A deep
listener gets an array of events, each with `path` and `kind` (`xml`,
`text` with a Quill `delta` and the XmlText's attribute `keys`, or `map` /
`array` for a shared type a peer put in an attribute), the array
[Deep listeners](#deep-listeners) give. Listeners run while the document
lock is held: hand the JSON off and return.

## Subdocuments

A document nested in a Map or an Array is a subdocument, as in yjs: the
parent holds a reference, and the subdocument's content syncs on its own
(a `Client` of its own, `ObserveUpdates` on it):

```go
sub, _ := gomobile.NewDocWithOptionsJSON([]byte(`{"guid":"notes-1","autoLoad":true,"meta":{"title":"Notes"}}`))
doc.Map("files").SetSubdoc("notes", sub)

doc.ObserveSubdocs(listener) // OnSubdocs(e): e.Added(i), e.Removed(i), e.Loaded(i), e.JSON()
same := doc.Map("files").GetSubdoc("notes") // same.IsSameDocument(sub) == true
```

The options are yjs's (`guid`, `autoLoad`, `meta`, `collectionid`,
`shouldLoad`, `gc`); an unknown key is an error. Any `Doc` this package
returns for a subdocument shares its listeners with every other `Doc` of it
(compare them with `IsSameDocument`, not `===`). `Load` marks a
subdocument to load and is safe inside a listener. A removed reference is
reported twice (yjs destroys its handle in a transaction of its own), and
the handle's listeners are dropped then; setting one again works.

## Collaborator presence and live cursors

The sync `Client` carries an awareness (presence) channel for ephemeral
per-user state — who is online, their name, their cursor. Publishing
your own and observing everyone else's is the full round trip for
rendering live remote cursors.

**Publish** your state with `SetAwarenessState`, typically a small JSON
object with your name and a cursor encoded from the text you are editing:

```go
cur, _ := doc.Text("note").EncodeCursor(index, 0) // anchor at a position
state, _ := json.Marshal(map[string]any{
    "name":   "ian",
    "cursor": base64.StdEncoding.EncodeToString(cur),
})
client.SetAwarenessState(state)
```

**Observe** everyone else with `Client.ObservePresence`. The listener
receives the whole room as a JSON object keyed by clientID, and fires on
every change — a cursor move, a join, a leave:

```go
client.ObservePresence(listener) // listener.OnPresenceChange([]byte)
// delivers e.g. {"42":{"name":"ian","cursor":"BASE64..."},"77":{"name":"sam"}}
```

For each peer, base64-decode its `cursor` and call `Text.ResolveCursor`
to map it to a local index — the position stays correct even after
concurrent edits shift the text. Skip your own entry: its key is
`Client.ClientID64()` in decimal (Kotlin `clientID64()`, a `Long`;
Swift `clientID64()`, an `Int64`). Call `Client.PresenceStates()` for the initial
paint before the first change arrives. A peer that disconnects or calls
`RemoveAwarenessState` drops out of the next snapshot.

Implement `PresenceListener` in Swift or Kotlin. Callbacks run on a
background goroutine; dispatch to the main thread before touching UI.

## iOS xcframework build

```bash
# One-time setup
go install golang.org/x/mobile/cmd/gomobile@latest
go install golang.org/x/mobile/cmd/gobind@latest
$(go env GOPATH)/bin/gomobile init

# In a fresh checkout of github.com/Deln0r/ygo (gomobile is a module of
# its own, Go 1.26; see "Note on go.mod" for binding an unreleased core):
cd gomobile
go get golang.org/x/mobile/bind   # gomobile build dependency
$(go env GOPATH)/bin/gomobile bind -target=ios,iossimulator \
    -o /tmp/Ygo.xcframework .
```

Produces a `.xcframework` containing:
- `ios-arm64/Ygo.framework` (~6.6 MB) — real-device slice (arm64)
- `ios-arm64_x86_64-simulator/Ygo.framework` (~13 MB) — simulator slice (arm64 + x86_64, fat)
- Auto-generated Objective-C headers in each slice's `Headers/` dir
  (`Ygo.h`, `Gomobile.objc.h`, `Universe.objc.h`, `ref.h`)

Drag the `.xcframework` into Xcode under "Frameworks, Libraries,
and Embedded Content"; the auto-generated Swift bridging header
exposes `GomobileDoc`, `GomobileAwareness` and helpers like
`GomobileNewDoc`, `GomobileNewDocWithClientID64`.

CI builds it on every push to `main` and every pull request (job
`gomobile-ios`, macOS 26 with the image's Xcode), links the Swift tests
in [`swift/`](swift/) for a device, and runs them on an iOS simulator:
text, map, XML and subdocument listeners, client IDs, errors thrown to
Swift, and edits from several threads. `swift/check.sh` does the same by
hand, in a temporary directory, without changing the checkout. In Swift,
a gobind listener protocol carries a `Protocol` suffix
(`GomobileTextChangeListenerProtocol`), since the class that wraps a Go
listener has the same name.

## Android AAR build

CI runs this bind on every push to `main` and every pull request. From v1.8.0 to v1.31.0 it failed:
`XmlFragment.ToString` and `XmlElement.ToString` became a second
`toString()` in the generated Java. Since v1.32.0 the methods are
`String` (Swift `string()`, Kotlin and Java `toString()`), as on `Text`
and `XmlText`.

```bash
# One-time: install NDK + at least one SDK platform via sdkmanager.
# (Android Studio's first-launch wizard installs the SDK but not NDK.)
SDK=$HOME/Library/Android/sdk
export JAVA_HOME="/Applications/Android Studio.app/Contents/jbr/Contents/Home"
$SDK/cmdline-tools/latest/bin/sdkmanager --install "ndk;27.0.12077973"
$SDK/cmdline-tools/latest/bin/sdkmanager --install "platforms;android-21"

# Per-build:
export ANDROID_HOME=$SDK
export ANDROID_NDK_HOME=$SDK/ndk/27.0.12077973
cd gomobile
go get golang.org/x/mobile/bind   # gomobile build dependency

$(go env GOPATH)/bin/gomobile bind \
    -target=android \
    -androidapi 21 \
    -o /tmp/ygo.aar .
```

Produces an `.aar` (Android archive) containing native JNI libraries
for all four standard Android architectures: `arm64-v8a` (modern
devices), `armeabi-v7a` (older 32-bit), `x86_64` and `x86` (emulators).

Plus `classes.jar` exposing the Java surface:
- `gomobile.Doc` — the CRDT document handle (NewDoc / ApplyUpdate
  / EncodeStateAsUpdate / EncodeStateVector / EncodeDiff /
  HasPending / MissingSV / PendingJSON / PendingUpdate /
  PendingUpdateV2: what the document cannot integrate yet, as counts
  with the client IDs as decimal strings, and as bytes)
- `gomobile.Awareness` — the presence layer
- `gomobile.Gomobile` — package-level static helpers
  (`newDoc()`, `newDocWithClientID64(long)`,
  `newAwarenessWithClientID64(long)`)
- `go.Seq` + supporting runtime classes

Drop the `.aar` into your Android Studio project's
`app/libs/` directory, add `implementation files('libs/ygo.aar')`
to `build.gradle`, and `import gomobile.Doc;` from Kotlin or
Java. CI builds the AAR on every push to `main` and every pull
request; it was last used in an Android Studio project by hand on NDK
27.0, the Android Studio JBR (Java 21) and Go 1.26.3 on macOS 26
(10 Nov 2026).

**NB on `androidapi 21`**: NDK 27 dropped support for API levels
below 21 (Android 5.0 Lollipop). Without the explicit
`-androidapi 21` flag, gomobile defaults to 16 and fails with
"unsupported API version". 21+ covers >99% of Android devices
in service.

## Note on `go.mod`

Since 1.47.0 `gomobile` is a module of its own (it uses the SQLite store,
which needs Go 1.26; the core module needs 1.23), using only the core's
public API, and requiring the core and `persist/sqlite` at the version it
was released with. To bind a checkout whose core is not released yet, point
the module at it first: `go mod edit -replace github.com/Deln0r/ygo=..
-replace github.com/Deln0r/ygo/persist/sqlite=../persist/sqlite` (CI does
this; do not commit it).

`gomobile bind` requires `golang.org/x/mobile/bind` to be present
in the module's dependency graph at build time. The gomobile `go.mod`
deliberately does NOT carry this dep, so adopters who never touch
mobile pull nothing extra. Adopters running their own
`gomobile bind` should `go get golang.org/x/mobile/bind` in
their fresh checkout before the bind step (see commands above);
the dep is build-time only, no runtime cost.
