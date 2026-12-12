// Package gomobile is the bytes-in/bytes-out subset of the ygo API
// designed to survive `gomobile bind`. The full public API at
// github.com/Deln0r/ygo exposes Go types that gomobile cannot
// bind (the `any` interface, callbacks, generic maps), so iOS /
// Android consumers import this package instead and exchange
// state with their UI layer via byte arrays.
//
// What gomobile filters out and we work around:
//
//   - Function parameters of `any` / `map[K]V` / `chan T` / `func(...)`
//     are silently skipped from the generated binding. ygo.Map.Set
//     takes `value any`; gomobile produces a Map type with no Set.
//   - Slices of non-byte types (e.g. `[]any`, `[]string`) are
//     skipped. ygo.Array.ToSlice() returns `[]any`.
//   - Generics break the bind step entirely.
//   - Callback registration (Sub, OnUpdate, OnChange) is skipped;
//     this package takes listener interfaces instead (ObserveUpdates,
//     ObserveChanges), which gomobile does bind.
//
// What survives:
//
//   - Opaque struct pointers (Doc, this package's wrapper types).
//   - Methods that take/return `string`, `int`, `int8` to `int64`,
//     `uint8`, `bool`, `float*`, `[]byte`, and `error`. Wider unsigned
//     integers do not, so a client ID (uint64 in Go) has an int64 form:
//     NewDocWithClientID64, Doc.ClientID64, NewAwarenessWithClientID64,
//     Awareness.ClientID64, Client.ClientID64.
//   - Bytes-in/bytes-out wire-format operations: this package
//     exposes those plus a tiny Doc wrapper.
//
// The package exposes two API levels:
//
//   - App level (types.go, client.go): Text (insert / delete /
//     cursors), Map (string keys and values), UndoManager, and
//     Client — a complete background sync provider (WebSocket,
//     handshake, reconnect) so a Swift / Kotlin app only renders UI
//     and edits the Doc. Reads run under internal read transactions,
//     safe against the background client. Doc.WithOrigin gives a
//     handle whose edits carry an origin, which an UndoManager made
//     from it tracks.
//
//   - Wire level (this file): bytes-in/bytes-out y-protocols flow —
//     encode local state to bytes, apply remote bytes (with an origin
//     via ApplyUpdateWithOrigin), receive each transaction's update
//     through ObserveUpdates, bring your own transport.
//
// gomobile bind verification: CI runs `gomobile bind -target=android`
// and `-target=ios,iossimulator` on every push to main and every pull
// request, and runs the Swift tests in gomobile/swift on an iOS
// simulator (swift/check.sh). The package also compiles as pure Go, to
// guarantee no inadvertent CGO leak via dependencies.
//
// In Swift and Objective-C, the bytes a listener receives are valid only
// during the call: gobind passes Go's memory without copying. Decode or
// copy them before the callback returns. Kotlin and Java get a copy.
package gomobile

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"sync"

	"github.com/Deln0r/ygo"
)

// Doc is the gomobile-bindable opaque handle for a ygo CRDT
// replica. Construct via NewDoc / NewDocWithClientID64. All
// shared-type operations route through wire-format bytes — push
// updates in via ApplyUpdate, pull state out via
// EncodeStateAsUpdate.
//
// Concurrency: safe for use from multiple goroutines /
// gomobile-bound callers. Each method opens its own transaction
// internally; gomobile callers do not see Transaction or
// TransactionMut directly.
type Doc struct {
	inner *ygo.Doc
	// origin tags every edit made through this handle and the shared
	// types taken from it ("" for none); see WithOrigin.
	origin string
	shared *docShared
}

// docShared is the state every handle of one document shares: the
// current update listener, and the one document handler that calls it,
// registered once. Replacing the listener swaps the pointer under mu,
// so every update reaches exactly one listener, the current one;
// unregistering and registering a handler per listener left a gap in
// which a commit reached neither.
type docShared struct {
	mu              sync.Mutex
	updateListener  UpdateListener
	updatesObserved bool
	// updatesUnsub removes the core handler ObserveUpdates registered, and
	// updatesDrops is the document's ListenerDrops when it did: a
	// subdocument's destroy (the removal, then its echo) drops the
	// document's handlers, and a count that moved since means register
	// again.
	updatesUnsub func()
	updatesDrops uint64

	subdocsListener SubdocsListener
	subdocsObserved bool
	subdocsUnsub    func()
	subdocsDrops    uint64
}

// NewDoc returns a fresh Doc with a random ClientID.
func NewDoc() *Doc {
	return wrap(ygo.NewDoc())
}

// WithOrigin returns a handle on the same document whose edits carry
// origin: every Text, Map, Array, rich-text and XML mutation made through
// it, or through a shared type taken from it, commits with that origin.
// An UndoManager created from it tracks that origin, so
//
//	local := doc.WithOrigin("local")
//	um := local.NewTextUndoManager("body")
//	local.Text("body").InsertAt(0, "hi")             // captured
//	doc.ApplyUpdateWithOrigin(fromPeer, "remote")  // not captured
//
// undoes the user's own typing and never a collaborator's. The handle's
// origin is fixed, so concurrent callers using different handles cannot
// mislabel each other's edits. "" is the plain handle, no origin.
func (d *Doc) WithOrigin(origin string) *Doc {
	return &Doc{inner: d.inner, origin: origin, shared: d.shared}
}

// writeTxn opens a write transaction carrying this handle's origin.
func (d *Doc) writeTxn() *ygo.TransactionMut {
	txn := d.inner.WriteTxn()
	txn.Origin = originValue(d.origin)
	return txn
}

// originValue maps the string origins of this package to transaction
// origins: "" is no origin (nil).
func originValue(origin string) any {
	if origin == "" {
		return nil
	}
	return origin
}

// NewDocWithClientID returns a fresh Doc with the given ClientID, for
// deterministic tests. The ID does not stay fixed: once an update
// advances it, loading this device's own saved state included, the
// document takes a new random ID (see ClientID), as yjs does. Do not
// use it as a stable device identifier.
//
// Swift and Kotlin do not see it (gobind binds no uint64): they call
// NewDocWithClientID64.
func NewDocWithClientID(clientID uint64) *Doc {
	return wrap(ygo.NewDocWithOptions(ygo.Options{ClientID: clientID}))
}

// NewDocWithClientID64 is NewDocWithClientID for Swift and Kotlin. The ID
// must be in [1, 2^53-1] (ygo.MaxClientID): zero would make the document
// draw a random ID, and a JavaScript peer misreads an ID above 2^53-1.
// Another ID returns an error and no document.
//
// gobind also makes it a constructor (Kotlin Doc(id), Swift
// GomobileDoc(clientID64:)). The Swift initializer returns nil without
// the error's text; the function form (Gomobile.newDocWithClientID64,
// GomobileNewDocWithClientID64) reports it.
func NewDocWithClientID64(clientID int64) (*Doc, error) {
	if err := checkClientID("NewDocWithClientID64", clientID, 1); err != nil {
		return nil, err
	}
	return wrap(ygo.NewDocWithOptions(ygo.Options{ClientID: uint64(clientID)})), nil
}

// ClientID returns this replica's client identifier. It changes when an
// applied update advances it: another replica uses the same ID, or this
// document's own history was loaded into it. The document then takes a
// new random ID, as yjs does, so its next edits cannot collide. A
// document inserted into another as a subdocument takes its parent's ID,
// as in yjs. Swift and Kotlin call ClientID64.
func (d *Doc) ClientID() uint64 { return d.inner.ClientID() }

// ClientID64 is ClientID for Swift and Kotlin: the same ID as an int64,
// or -1 for an ID above 2^63-1. Only the Go-only NewDocWithClientID can
// give a document such an ID; random IDs have at most 53 bits.
func (d *Doc) ClientID64() int64 { return clientID64(d.inner.ClientID()) }

// clientID64 converts a client ID for Swift and Kotlin: -1 for an ID
// above math.MaxInt64.
func clientID64(id uint64) int64 {
	if id > math.MaxInt64 {
		return -1
	}
	return int64(id)
}

// checkClientID reports a client ID outside [lowest, ygo.MaxClientID].
func checkClientID(fn string, id, lowest int64) error {
	if id < lowest || uint64(id) > ygo.MaxClientID {
		return fmt.Errorf("gomobile: %s: client ID %d is outside [%d, %d]", fn, id, lowest, ygo.MaxClientID)
	}
	return nil
}

// ApplyUpdate decodes raw V1 wire bytes and integrates them into
// the doc. Items whose dependencies the local store has not yet
// seen queue in the per-doc pending buffer and integrate
// automatically on subsequent ApplyUpdate calls that satisfy them.
//
// Returns an error only for malformed wire bytes; missing-
// dependency cases queue silently and are queryable via HasPending
// / MissingSV.
func (d *Doc) ApplyUpdate(rawBytes []byte) error {
	if err := ygo.ApplyUpdate(d.inner, rawBytes); err != nil {
		return fmt.Errorf("ApplyUpdate: %w", err)
	}
	return nil
}

// ApplyUpdateWithOrigin is ApplyUpdate with origin as the transaction's
// origin, whatever the handle's own. Apply a collaborator's updates with
// an origin of their own ("remote", say): plain ApplyUpdate commits with
// no origin, which a default UndoManager captures, so Undo would revert
// the collaborator's edit. Update listeners receive the origin too.
func (d *Doc) ApplyUpdateWithOrigin(rawBytes []byte, origin string) error {
	if err := ygo.ApplyUpdateWithOrigin(d.inner, rawBytes, originValue(origin)); err != nil {
		return fmt.Errorf("ApplyUpdate: %w", err)
	}
	return nil
}

// UpdateListener receives each committed transaction as a V1 update.
// Implement it in Swift / Kotlin and pass it to Doc.ObserveUpdates.
type UpdateListener interface {
	OnUpdate(update []byte, origin string)
}

// ObserveUpdates registers l to receive, after every transaction that
// changes the document, a V1 update holding exactly that transaction's
// changes (the yjs doc.on('update') event): send it to peers or append
// it to a log. origin is the transaction's origin when it is a string
// (WithOrigin, ApplyUpdateWithOrigin) and "" otherwise, including undo
// steps and the built-in Client's transactions.
//
// One listener per document: this replaces the listener registered
// before through any handle of it, and nil detaches. Like the change
// listeners it is called while the document lock is held: hand the
// bytes off and return, do not call back into the document
// synchronously.
func (d *Doc) ObserveUpdates(l UpdateListener) {
	sh := d.shared
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.updateListener = l
	if l == nil {
		return
	}
	// Registered once, and again only after a subdocument's destroy
	// dropped the document's handlers (ListenerDrops moved); replacing the
	// listener otherwise only swaps the pointer the handler reads.
	drops := d.inner.ListenerDrops()
	if sh.updatesObserved && sh.updatesDrops == drops {
		return
	}
	if sh.updatesUnsub != nil {
		sh.updatesUnsub() // a no-op when the destroy dropped it
	}
	sh.updatesObserved, sh.updatesDrops = true, drops
	sh.updatesUnsub = d.inner.OnUpdate(func(update []byte, origin any) {
		sh.mu.Lock()
		cur := sh.updateListener
		sh.mu.Unlock()
		if cur != nil {
			s, _ := origin.(string)
			cur.OnUpdate(update, s)
		}
	})
}

// EncodeStateAsUpdate returns wire-encoded V1 bytes carrying the
// doc's full state. Apply to a peer doc to bring it up to speed.
// Interoperates with JS Yjs Y.encodeStateAsUpdate output.
func (d *Doc) EncodeStateAsUpdate() []byte {
	return ygo.EncodeStateAsUpdate(d.inner)
}

// EncodeStateVector returns wire-encoded V1 state vector — what
// the y-sync protocol's SyncStep1 sends. The peer replies with
// the diff.
func (d *Doc) EncodeStateVector() []byte {
	return ygo.EncodeStateVector(d.inner)
}

// EncodeDiff returns the wire-encoded V1 update carrying blocks
// this doc has that the remote (per remoteSV bytes) does not. A
// nil remoteSV is treated as the empty state vector — emit
// everything.
//
// remoteSV is the V1 wire-encoded form of the remote's state
// vector (same shape EncodeStateVector produces). Pass straight
// from a sync-protocol message; the function decodes internally.
func (d *Doc) EncodeDiff(remoteSV []byte) ([]byte, error) {
	out, err := ygo.EncodeDiff(d.inner, remoteSV)
	if err != nil {
		return nil, fmt.Errorf("EncodeDiff: remoteSV decode: %w", err)
	}
	return out, nil
}

// HasPending reports whether the doc has any queued items
// awaiting causal dependencies (items that arrived via ApplyUpdate
// before their Origin / RightOrigin / Parent ID was visible
// locally).
func (d *Doc) HasPending() bool {
	return ygo.HasPending(d.inner)
}

// MissingSV returns the wire-encoded V1 state vector to ask a peer
// with for what this doc's pending buffer waits on: for each client a
// queued block or delete needs, the clock the doc has for it. Send to a
// peer as a re-fetch request; its diff against it carries the rest.
//
// An empty return ([]byte{0x00}, the encoded-empty-SV) means the
// pending buffer is empty.
func (d *Doc) MissingSV() []byte {
	return ygo.MissingSV(d.inner)
}

// PendingJSON reports what the doc holds that it cannot integrate yet,
// as JSON: {"structs":N,"deleteRanges":N,"missingFor":["<client>",...]}.
// structs and deleteRanges count the pending buffer (ygo.Pending);
// missingFor names the clients the pending structs wait on, ascending, as
// decimal strings (a client ID can pass 2^53, which JSON numbers in
// Kotlin's and Swift's default parsers do not keep exactly), [] when none.
// Delete ranges that wait add no client to it. Call it after an apply,
// not from an observer.
func (d *Doc) PendingJSON() []byte {
	st := ygo.Pending(d.inner)
	ids := make([]string, len(st.MissingFor))
	for i, c := range st.MissingFor {
		ids[i] = strconv.FormatUint(c, 10)
	}
	out, err := json.Marshal(struct {
		Structs      int      `json:"structs"`
		DeleteRanges int      `json:"deleteRanges"`
		MissingFor   []string `json:"missingFor"`
	}{st.Structs, st.DeleteRanges, ids})
	if err != nil {
		// Ints and strings always marshal.
		panic(err)
	}
	return out
}

// PendingUpdate returns what the doc holds that it cannot integrate yet as
// one V1 update (ygo.PendingUpdate); nil when nothing waits. Its length
// measures what a peer left waiting.
func (d *Doc) PendingUpdate() []byte {
	return ygo.PendingUpdate(d.inner)
}

// PendingUpdateV2 is PendingUpdate in the V2 encoding.
func (d *Doc) PendingUpdateV2() []byte {
	return ygo.PendingUpdateV2(d.inner)
}

// Awareness is the gomobile-bindable handle for the y-protocols
// Awareness presence layer. Independent of any Doc; the local
// clientID is passed at construction. Embedders typically pair
// an Awareness with a Doc and use d.ClientID() as the awareness
// clientID; the awareness keeps it when the doc later takes a new
// one (Doc.ClientID).
//
// All state is exchanged as raw JSON bytes. Mobile UIs that need
// typed access (cursor positions, user names) JSON-parse on the
// caller side after pulling via LocalState (a Client's
// PresenceStates gives everyone's).
type Awareness struct {
	inner *ygo.Awareness
}

// NewAwareness returns a fresh Awareness for the given clientID. Swift
// and Kotlin do not see it (gobind binds no uint64): they call
// NewAwarenessWithClientID64.
func NewAwareness(clientID uint64) *Awareness {
	return &Awareness{inner: ygo.NewAwareness(clientID)}
}

// NewAwarenessWithClientID64 is NewAwareness for Swift and Kotlin. The
// ID must be in [0, 2^53-1] (ygo.MaxClientID; zero is kept as given, as
// y-protocols does). Another ID returns an error and no Awareness. As
// with NewDocWithClientID64, the constructor gobind makes (Kotlin
// Awareness(id), Swift GomobileAwareness(clientID64:)) returns nil in
// Swift without the error's text; the function form reports it.
func NewAwarenessWithClientID64(clientID int64) (*Awareness, error) {
	if err := checkClientID("NewAwarenessWithClientID64", clientID, 0); err != nil {
		return nil, err
	}
	return &Awareness{inner: ygo.NewAwareness(uint64(clientID))}, nil
}

// ClientID returns the local awareness clientID. Swift and Kotlin call
// ClientID64.
func (a *Awareness) ClientID() uint64 { return a.inner.ClientID() }

// ClientID64 is ClientID for Swift and Kotlin: the same ID as an int64,
// or -1 for an ID above 2^63-1 (only the Go-only NewAwareness gives one).
func (a *Awareness) ClientID64() int64 { return clientID64(a.inner.ClientID()) }

// SetLocalState replaces the local client's awareness state with
// the given raw JSON bytes. Nil clears the state (equivalent to
// RemoveLocalState). The clock bumps on every call — even no-op
// equal sets — per the y-protocols 15-second heartbeat invariant.
func (a *Awareness) SetLocalState(jsonBytes []byte) {
	a.inner.SetLocalState(jsonBytes)
}

// LocalState returns the local client's current state JSON bytes,
// or nil if the state has not been set / has been removed.
func (a *Awareness) LocalState() []byte {
	state, ok := a.inner.LocalState()
	if !ok {
		return nil
	}
	return state
}

// RemoveLocalState marks the local client offline. The wire-
// format representation is an entry with JSON "null"; the local
// entry is kept (with state cleared) so the clock survives
// subsequent revival races.
func (a *Awareness) RemoveLocalState() {
	a.inner.RemoveLocalState()
}

// Encode returns the V1 wire bytes for the awareness states of
// the given clientIDs. Pass an empty clientIDs slice to encode
// every known client.
//
// Note: gomobile-bound callers cannot pass `[]uint64` directly
// (slices of non-byte types are skipped). Use EncodeAll for the
// common "send everything" case; for per-client encoding adopters
// must wrap one ID at a time or extend this package.
func (a *Awareness) EncodeAll() []byte {
	return a.inner.Encode(nil)
}

// Apply integrates a wire-encoded awareness update. The origin
// string is forwarded to subscribers — but since callback
// registration is not gomobile-bindable, mobile callers typically
// pass an empty string.
//
// Returns an error only for malformed wire bytes.
func (a *Awareness) Apply(rawBytes []byte, origin string) error {
	_, err := a.inner.Apply(rawBytes, origin)
	if err != nil {
		return fmt.Errorf("Apply: %w", err)
	}
	return nil
}
