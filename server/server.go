// Package server implements a WebSocket sync server for ygo documents
// that speaks the y-websocket and Hocuspocus protocols.
//
// The server exposes an http.Handler that adopters mount on their
// own http.ServeMux at any path prefix. Per port-note §"Go
// translation choices" — every adopter already has an HTTP server,
// so we layer on top rather than impose our own runtime. cmd/yserve
// wraps this for stand-alone use.
//
// Wire format: y-websocket frames, a message type followed by its
// payload (0=Sync, 1=Awareness, 3=QueryAwareness). The server also
// handles Hocuspocus's message types (Auth, Stateless,
// BroadcastStateless, Close, SyncStatus). HocuspocusHandler serves
// document-prefixed frames and multiple documents on one socket. Handler
// also serves Hocuspocus when DocNameFn returns an empty name.
//
// Per-document state lives in a map keyed by docName (by default the
// URL path below the mux pattern the handler is mounted on; see
// Options.DocNameFn). Documents are loaded lazily on the
// first connection and evicted after the last connection closes (or,
// with Options.DocIdleTimeout, after the idle window lapses);
// if a persist.Store is configured, every applied update is
// persisted and a final snapshot is written at eviction time.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo/internal/awareness"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/internal/utf16"
	"github.com/Deln0r/ygo/persist"
	"github.com/Deln0r/ygo/server/backplane"
)

// Options configures a Server. The zero value is valid: in-memory
// state only, no persistence, no auth, docName taken from the URL path
// (see DocNameFn).
type Options struct {
	// Store optionally persists every applied update keyed by
	// docName. When set, new documents load their history on first
	// connect (drain through the pending buffer if necessary).
	// When nil, documents are in-memory only and lost on the last
	// disconnect.
	Store persist.Store

	// DocNameFn extracts the docName from the WS upgrade request. The
	// default is the whole URL path below the ServeMux pattern the
	// handler is mounted on, slashes included: mounted at "/collab/",
	// "/collab/team-a/doc" is "team-a/doc". Without a pattern it is the
	// whole path without its leading slash, as y-websocket's reference
	// server takes req.url.slice(1). Only net/http's ServeMux records the
	// pattern (r.Pattern, not under GODEBUG=httpmuxgo121=1). Behind
	// another router or a proxy that keeps a prefix, mount on a ServeMux
	// at that prefix or strip it here, e.g.
	//
	//	DocNameFn: func(r *http.Request) string {
	//		return strings.TrimPrefix(r.URL.Path, "/collab/")
	//	},
	DocNameFn func(r *http.Request) string

	// OriginPatterns lists the allowed Origin headers for CORS-
	// style WS upgrade rejection. Defaults to an empty list which
	// rejects all browser cross-origin connections; pass "*" to
	// allow any origin (development only — relaxes browser
	// same-origin protection). Forwarded verbatim to coder/websocket
	// AcceptOptions.
	OriginPatterns []string

	// OnAuthenticate checks a Hocuspocus key's token before loading its
	// document or admitting it to the room. A denial sends PermissionDenied
	// and keeps the socket open for a retry. OnAuthenticateRequest takes
	// precedence when set. Legacy Auth envelopes on y-websocket connections
	// still use this hook; stock y-websocket clients must use OnConnect.
	OnAuthenticate syncpkg.AuthHandler

	// OnAuthenticateRequest checks a new Hocuspocus key's token with the
	// upgrade request and returns its read-only permission. ReadOnly can
	// additionally restrict it. Established keys keep their permission until
	// closed; token refresh requires closing and re-opening the key.
	// Like OnConnect, hooks run on the socket's read goroutine; keep them fast.
	OnAuthenticateRequest func(r *http.Request, docName, token string) (readOnly bool, err error)

	// IdleTimeout closes a Hocuspocus socket after this long without an
	// inbound message. Zero or negative selects 60 seconds. It does not
	// change y-websocket connections.
	IdleTimeout time.Duration

	// AuthTimeout is the absolute deadline for establishing the first
	// Hocuspocus key, unaffected by incoming traffic. Zero or negative
	// selects 60 seconds. After the first admission only IdleTimeout applies.
	AuthTimeout time.Duration

	// OnStateless handles Hocuspocus's Stateless and BroadcastStateless
	// message types, on the same frames as OnAuthenticate.
	// Receives docName + payload string for both MessageStateless
	// and MessageBroadcastStateless envelopes. Long-running work
	// should be dispatched off-thread — this runs on the conn's
	// read goroutine.
	//
	// MessageBroadcastStateless also fans out to other conns on
	// the doc's Hocuspocus keys regardless of whether the callback is set.
	OnStateless syncpkg.StatelessHandler

	// OnConnect, when set, is called once a connection has been admitted
	// to its room (past the per-doc and global caps) but before the
	// initial sync is sent. It receives a stable per-connection id
	// (unique for the server's lifetime), the docName, and the original
	// upgrade *http.Request, so an adopter can gate on headers, cookies,
	// TLS state, or remote address — request context that the token-only
	// OnAuthenticate does not see. Returning a non-nil error rejects the
	// connection: it is torn down and the WS is closed with
	// StatusPolicyViolation on y-websocket. Hocuspocus sends PermissionDenied
	// for that key and keeps the socket. OnDisconnect does NOT fire for it. A
	// panic inside OnConnect is also torn down cleanly (the room slot is
	// released, no leak) and likewise does not fire OnDisconnect. This
	// runs on the connection's serve goroutine (so it runs concurrently
	// across connections); keep it fast. On Hocuspocus sessions it runs
	// once per document key.
	OnConnect func(connID, docName string, r *http.Request) error

	// OnDisconnect, when set, is called when a connection that OnConnect
	// accepted (or any admitted connection, if OnConnect is nil) is
	// released, with the same connID and docName passed to OnConnect.
	// It pairs one-to-one with a successful admission, so an adopter can
	// keep a balanced per-connection ledger. It runs on the connection's
	// serve goroutine after the room teardown; keep it fast.
	OnDisconnect func(connID, docName string)

	// OnDisconnectContext is OnDisconnect with the connection's upgrade
	// request and the context attached to it (DisconnectInfo). It fires
	// where OnDisconnect fires, after it (a panic in OnDisconnect skips it),
	// on the same goroutine.
	OnDisconnectContext func(DisconnectInfo)

	// ReadOnly, when set and it returns true for a connection, marks
	// that connection read-only: the server drops any document update it
	// sends (the update reaches neither the document nor other peers),
	// while still delivering updates to it and accepting its awareness
	// (presence). Decide from the request the way OnConnect gates
	// admission (a JWT claim, header, or path). A read-only client
	// should also disable editing in its UI; the server enforcement is
	// the backstop. Nil means every connection is read-write.
	ReadOnly func(docName string, r *http.Request) bool

	// OnChange, when set, is called after a document update is applied
	// and queued to every connection of the room (it does not wait for them
	// to receive it), with the docName and a V1 update of what it changed
	// in the document. Since 1.62.0 that is what the server sends on, to
	// the connections, the Store and the Backplane too, and it is not
	// always the bytes received:
	//
	//   - an update the document already held (the SyncStep2 of a client
	//     that connects, an update delivered twice) changes nothing and is
	//     not reported, sent or stored (a write made on the server's side,
	//     Document.ApplyUpdate or an HTTP sync POST, is still stored as
	//     received: its caller is told so);
	//   - one it held in part goes on as the part it did not hold, the
	//     bytes Doc.OnUpdate reports for the transaction;
	//   - the bytes go on as given when the document had none of them (an
	//     edit just made, the usual update), or when part of them waits
	//     for content the document lacks;
	//   - a format cleanup the server's document ran after the update
	//     goes on next, as an update of its own.
	//
	// Use it for side effects on edits (search indexing, webhooks, audit,
	// external persistence). It fires for every document mutation whether
	// or not a Store is configured, and NOT for an update a read-only
	// connection sent (that is dropped before it is applied) nor for
	// awareness or handshake frames. It runs
	// synchronously on the originating connection's read goroutine, so
	// keep it fast and dispatch long-running work elsewhere; a panic
	// tears down that connection. When a Store is also configured,
	// OnChange runs after the StoreUpdate attempt and fires even if that
	// StoreUpdate failed (the document already changed in memory and on
	// peers; the failure is logged), so do not treat an OnChange call as
	// confirmation of durable persistence. Treat the update slice as
	// valid only for the duration of the call; copy it if you retain it.
	OnChange func(docName string, update []byte)

	// OnChangeFrom is OnChange with what is known of the change's sender
	// (Change): the connection, its socket and upgrade request, the value
	// OnConnectContext or OnAuthenticateContext attached to it, or the
	// origin of an HTTP sync POST or a server-side write. It fires where
	// OnChange fires, after it (a panic in OnChange skips it), on the same
	// goroutine; an update received from the Backplane fires neither, as it
	// fired on the instance its client wrote to. The format cleanup after
	// an update is the server's own change (SourceServer, nothing of a
	// connection), also when the update came from the Backplane: both
	// hooks then run on a goroutine of the document's own, where a panic
	// is logged and has no connection to end.
	OnChangeFrom func(Change)

	// OnConnectContext is OnConnect returning a value to attach to the
	// connection, passed with its changes (Change.Context). When set, it is
	// called instead of OnConnect, with the same timing and contract: an
	// error or a panic tears the connection down without OnDisconnect, and
	// a connection it admitted gets OnDisconnect. On a Hocuspocus key whose
	// token OnAuthenticateContext accepted, the token's context is kept.
	OnConnectContext func(ConnectInfo) (any, error)

	// OnAuthenticateContext checks a Hocuspocus key's token, like
	// OnAuthenticateRequest, and returns the context to attach to the key's
	// connection with its permission (AuthResult). When set, it is called
	// instead of OnAuthenticateRequest and OnAuthenticate, and a key is not
	// admitted, nor any frame of it handled, before it accepted a token. A
	// token sent again on an admitted key (a provider renewing it) calls it
	// once more with Refresh set: accepted, its result replaces the key's
	// context and permission together (Options.ReadOnly still applies);
	// refused, the key gets PermissionDenied and the document's CLOSE, the
	// socket's other keys untouched, and the key's frames are dropped until
	// it is admitted again (a token accepted and OnConnectContext or
	// OnConnect passed) or the client closes it. With the older hooks a
	// renewed token is only acknowledged and the key keeps its permission.
	OnAuthenticateContext func(AuthenticateInfo) (AuthResult, error)

	// OnLoadDocument, when set, is called the first time a document is
	// loaded into memory (a cache miss), after any Store history has been
	// applied, with the docName. It lets an adopter seed or load initial
	// content from a source other than the Store. A returned V1 update is
	// applied to the fresh document; a returned error aborts the load and
	// the connection is closed with StatusInternalError, leaving no
	// document registered.
	//
	// The returned update is applied in memory and is not itself
	// persisted, so it re-applies on every first load (including after an
	// eviction). For that to be safe the seed MUST be deterministic with
	// STABLE item IDs across calls — build it from a fixed reserved
	// ClientID with fixed clocks, or return the same bytes each time. A
	// seed built from a fresh/random ClientID each call (the default of
	// doc.NewDoc) will, together with a Store, both duplicate its content
	// on every reload and strand persisted client edits that referenced
	// the seed (their origin never reappears). Prefer the Store for
	// durable content; use this hook for stable, regenerable seeds.
	//
	// It runs synchronously under the internal document-registry lock, so
	// it must be fast and MUST NOT call back into the Server (Stats,
	// Close, or opening another connection) or it will deadlock. While it
	// runs, all connection admission and document eviction across the
	// server are stalled, not just this document's creation.
	OnLoadDocument func(docName string) ([]byte, error)

	// OnLoadDocumentContext is OnLoadDocument with a context; when set it
	// is called instead (as the other Context hooks are). The context, also
	// the Store's load's, ends with the caller's: an OpenDocument, Apply or
	// ApplyUpdate ctx, an HTTP sync request whose client went away (not a
	// WebSocket client that went away: its handler holds the request until
	// the load returns). It also ends when Shutdown begins: a load that
	// then fails (it returns an error, or a seed that does not apply)
	// refuses its connection (1001), HTTP request (503) or server operation
	// (ErrServerClosed) without logging a load failure. A load that
	// succeeds anyway goes on: its connection is refused at admission, a
	// server operation gets its document. The context only asks; a hook
	// that ignores it still holds Shutdown, and the load runs under the
	// server's document lock, which no context shortens.
	OnLoadDocumentContext func(ctx context.Context, docName string) ([]byte, error)

	// ClientIDBits is the width of the random client IDs the server's
	// documents draw (ygo's Options.ClientIDBits): 0 is 32, otherwise 32
	// to 53, as yrs draws them. The IDs the server's documents draw (for
	// its own writes and format cleanups, and after a collision) take this
	// width; more bits make instances of a cluster less likely to draw the
	// same one. A seed (OnLoadDocument, OnSeed) keeps the IDs its producer
	// wrote. New panics on another value.
	ClientIDBits int

	// OnSeed, when set, is called once each time a document becomes
	// resident (again after an eviction and reload), when the first
	// WebSocket or Hocuspocus connection is admitted to it: after
	// OnConnectContext / OnConnect and authentication accepted that
	// connection, so a refused client never seeds. It runs in a goroutine
	// of its own, outside every server lock, and the connection's sync
	// starts without waiting for it: a client that syncs meanwhile sees the
	// document unseeded and gets the seed as an update. ctx ends when the
	// server closes. HTTP sync requests and server-side opens (OpenDocument,
	// Apply, ApplyUpdate) do not seed.
	//
	// Each returned Seed is applied, in its order, as a server write of the
	// same residency (stored, sent to the room, published, reported to
	// OnChange / OnChangeFrom, passed to OnServerWrite as Op "seed"), and
	// only if its root is still empty: no item ever reached it, deleted ones
	// included, so a write that came first wins. A result for a document no
	// longer resident, or after Close began, is dropped. An error is logged
	// ("seed failed") and nothing is applied. Package server/webhook builds
	// its create event on it.
	OnSeed func(ctx context.Context, info SeedInfo) ([]Seed, error)

	// OnServerWrite, if non-nil, is called before each server write
	// (Apply, ApplyUpdate, on the Server or a Document) with what it is
	// about to write; a non-nil error refuses the write (ErrWriteRefused
	// wraps it) before anything changes. It cannot refuse a write already
	// committed. It runs on the caller's goroutine, without server locks.
	OnServerWrite func(ctx context.Context, w ServerWrite) error

	// OnHTTPRequest decides who may use HTTPSyncHandler: it runs for every
	// request, before its body is read or its document loaded, with the
	// document's name and whether the request writes (POST). A nil error
	// lets the request through; an *HTTPError chooses the response's
	// status, any other error is 403. The WebSocket hooks (OnConnect,
	// OnAuthenticate) do not cover HTTP requests, so without this hook
	// HTTPSyncHandler refuses every request (403); an open server passes a
	// function that returns nil. ReadOnly also applies: a request it marks
	// read-only may not POST.
	OnHTTPRequest func(r *http.Request, docName string, write bool) error

	// VersionInterval enables periodic auto-versioning: every
	// interval, each document that received updates since the last
	// sweep is captured as a named version ("auto") via
	// persist.SaveVersion. Requires Store to also implement
	// persist.VersionStore (the sqlite backend does); ignored with a
	// logged notice otherwise. Zero disables auto-versioning.
	VersionInterval time.Duration

	// KeepVersions prunes each auto-versioned document to its newest
	// N versions after every capture. Zero keeps every version
	// (history grows unbounded; prune externally).
	KeepVersions int

	// AwarenessTimeout bounds how long a silent presence entry
	// survives before the server sweeps it: any non-local awareness
	// client whose last update is older than this is marked offline
	// and the removal is broadcast to the room. The sweep also
	// garbage-collects tombstones older than twice this value,
	// reclaiming memory from churned clients. Zero selects the
	// y-protocols default (30s). Healthy clients heartbeat well
	// inside the window (y-websocket every 15s), so the sweep only
	// evicts the wedged.
	AwarenessTimeout time.Duration

	// MaxAwarenessClients bounds the distinct presence clientIDs a
	// single room tracks, capping the memory one peer can force by
	// flooding fabricated clientIDs. Zero selects a safe default
	// (4096); a negative value disables the cap. New clients beyond
	// the cap are dropped; already-tracked clients keep updating.
	MaxAwarenessClients int

	// MaxForeignAwarenessClients partitions the MaxAwarenessClients budget
	// by origin: it bounds how many of a room's presence slots relayed
	// presence (cursors of clients on OTHER instances, carried over the
	// Backplane) may occupy, reserving the remainder for this instance's
	// local clients. Once relayed presence fills this many slots, further
	// brand-new foreign clientIDs are dropped while local clients keep
	// being admitted up to MaxAwarenessClients, so a presence flood arriving
	// over the Backplane cannot starve new local clients of a slot. The
	// local floor is MaxAwarenessClients minus this value (it is zero only
	// when this value is set at or above MaxAwarenessClients, see below).
	//
	// Zero selects a default that reserves about 1/8 of the (bounded) cap for
	// local clients (foreign may use the rest), always leaving at least one
	// local slot when the cap has room for one. A negative value disables the
	// partition, so relayed presence again shares the full cap with local
	// clients. A value at or above MaxAwarenessClients is clamped to it, which
	// leaves no local reservation. A positive value is still honored when
	// MaxAwarenessClients is unlimited (it bounds relayed presence while local
	// presence stays unbounded); the zero default imposes no sub-cap in that
	// case. Ignored without a Backplane (there is no relayed presence).
	MaxForeignAwarenessClients int

	// ReadLimit sets the maximum WebSocket message size in bytes that
	// the server will read from a single client frame. Zero selects
	// 4 MiB. A larger message closes the connection with 1009, and a
	// client that resends it on reconnect never gets through, so raise
	// this above the largest document a client may send in one sync
	// (e.g. 128 << 20 for 128 MiB). Set to -1 for unlimited.
	ReadLimit int64

	// WriteTimeout bounds how long one frame of a write to one peer may
	// take, done by that connection's own writer goroutine: a peer that has
	// stopped reading (full TCP send buffer, half-open) is closed once a
	// frame to it has not gone out for this long (after the socket buffers
	// fill), and nobody else waits meanwhile. A large message goes out in
	// 32 KiB fragments, each of which restarts the clock, so a client is not
	// cut however long the whole message takes as long as each fragment
	// goes out in time (3.2 KiB/s at the default). It also bounds how long
	// a message may wait in a connection's send queue before the writer
	// takes it, counted from when it was queued or, if later, from the end
	// of the last reply written to that connection (its initial sync, a
	// presence snapshot, a Hocuspocus SyncStatus): one that has waited
	// longer means the client has fallen behind its room, and the
	// connection is closed with websocket.StatusTryAgainLater (1013, reason
	// "send queue stalled") so the client reconnects and resyncs. A
	// broadcast can so wait up to about twice WriteTimeout plus the write
	// of the reply before it. The close frame a connection closed for
	// falling behind gets is a write too: one that cannot go out within
	// WriteTimeout ends the close (the client's reply to a frame it took
	// keeps its usual time). Zero selects a safe default (10s).
	WriteTimeout time.Duration

	// MaxSendQueue bounds the messages queued to one connection on behalf of
	// its room (updates, presence and stateless broadcasts from other
	// connections, sweep and disconnect tombstones, backplane re-broadcasts)
	// that its writer has not yet taken. Every connection has its own queue
	// and writer goroutine, so a slow or stuck client never delays the
	// others; one whose queue already holds this many messages when another
	// arrives has fallen behind and is closed: with
	// websocket.StatusTryAgainLater (1013, reason "send queue full") once the
	// message being written to it completes, or, if it does not read at all,
	// by that write's WriteTimeout, which drops the connection without a close
	// code. Its queued messages are dropped: a reconnecting client resyncs the document
	// and presence through the ordinary handshake, but stateless messages it
	// missed are not resent. The connection's own replies (the initial sync,
	// SyncStep2, auth and ping replies) are not counted: its read loop waits
	// for each to be written, so it has at most one queued. Zero selects a
	// safe default (4096); a negative value disables the bound. Stats reports
	// the queued messages per document and SlowClientsClosed.
	MaxSendQueue int

	// MaxSendQueueBytes bounds, like MaxSendQueue, the bytes of the messages
	// queued to one connection on behalf of its room and not yet taken by
	// its writer. It is a backlog threshold checked before each message is
	// queued, not a message size limit: one message is never refused for its
	// size, but a connection whose queue already holds this many bytes when
	// another message arrives is closed as for MaxSendQueue, so a
	// large message followed by another before the writer takes the first
	// can trip it. Size it above the bursts a room may send, including
	// messages relayed over the Backplane. Zero selects 16 MiB, or four times
	// ReadLimit when that is larger; a negative value disables the bound. Per
	// connection the queue holds at most this plus one message beyond it,
	// besides the message being written and one reply: these are
	// per-connection limits, not a server memory bound (size the server with
	// MaxConns and MaxConnsPerDoc).
	MaxSendQueueBytes int64

	// MaxConnsPerDoc bounds the number of simultaneous WebSocket
	// connections to a single document, capping the goroutines and
	// memory one peer can pin by opening many sockets to the same room.
	// Zero selects a safe default (4096); a negative value disables the
	// cap. A connection beyond the cap is rejected at the upgrade with
	// websocket.StatusPolicyViolation; connections already in the room
	// keep working. A connection already admitted is never displaced by a
	// flood; between two still being admitted, the one admitted second is
	// refused, whichever handshake finished first (the room is decided
	// after the handshake, unlike MaxConns). Hocuspocus counts each key
	// separately; a refused key closes its socket with 1013.
	MaxConnsPerDoc int

	// MaxDocs bounds the number of distinct documents the server holds
	// in memory at once, capping the docStates (and Store loads) a peer
	// can force by connecting to many fabricated docNames. Unlike the
	// per-room caps above, this defaults to UNLIMITED (zero or negative):
	// a global document count scales with deployment size, so a default
	// cap would silently break a large multi-tenant server. Operators
	// fronting untrusted clients should set a positive bound. Documents
	// evict when their last connection departs (or, with DocIdleTimeout,
	// when the idle window lapses), so the cap tracks concurrently
	// resident rooms - active plus idle-warm - not lifetime document
	// count. A
	// connection that would create a document past the cap is refused at
	// the upgrade with websocket.StatusTryAgainLater (1013); an already
	// resident room is always admitted. The cap is decided after the
	// handshake: between two connections each creating a room, the one
	// admitted second is refused, whichever handshake finished first.
	MaxDocs int

	// MaxConns bounds the total number of simultaneous WebSocket
	// connections the server holds across all documents at once: a
	// server-wide ceiling that complements the per-room MaxConnsPerDoc.
	// Like MaxDocs, it defaults to UNLIMITED (zero or negative), because a
	// total-connection count scales with deployment size and a default cap
	// would silently break a large server. Operators fronting untrusted
	// clients should set a positive bound sized to their memory and
	// file-descriptor budget. A connection that would exceed the cap is
	// refused at the upgrade with websocket.StatusTryAgainLater (1013)
	// before its room is created or loaded, so a rejected connection
	// neither orphans a fresh document nor forces a Store load; connections
	// already established keep working and the newest socket is the one
	// refused. A connection counts from the moment its upgrade request
	// reaches the handler, before its handshake completes, so a client whose
	// handshake completed is never refused in favour of one that arrived
	// later; it stops counting when it departs or is refused, so the cap
	// tracks live load, not lifetime connections. A Hocuspocus socket counts
	// once, including before its first key is authenticated; its document
	// keys do not consume additional slots.
	MaxConns int

	// DocIdleTimeout keeps a document resident in memory for this long after
	// its last connection departs, instead of evicting it immediately. A
	// reconnect inside the window reuses the live document — no Store reload,
	// no backplane resubscribe — which turns the page-refresh reconnect from a
	// full load into a map lookup. The document is flushed to the Store at the
	// moment it goes idle, so durability is the same as eviction; with a
	// Backplane, foreign updates keep applying while it is idle, so it stays
	// warm AND current. Zero (the default) preserves the existing behaviour:
	// evict as soon as the last connection leaves.
	DocIdleTimeout time.Duration

	// MaxIdleDocs bounds how many idle documents (kept resident by
	// DocIdleTimeout) stay in memory at once. When a document goes idle past
	// the bound, the least-recently-idle one is evicted immediately. Zero
	// means unbounded (within DocIdleTimeout); ignored when DocIdleTimeout is
	// zero. Note that idle documents still count toward MaxDocs — size the two
	// caps together, or a burst of idle rooms can hold slots new rooms need.
	MaxIdleDocs int

	// FlushEvery compacts a document's persisted update log (Store.Flush)
	// after every N successfully stored updates, bounding how long the
	// per-update log grows between compactions. The flush runs synchronously
	// on the read goroutine that stored the Nth update, once per N updates, so
	// the cost amortizes. Zero (the default) disables automatic compaction;
	// the log still compacts on idle, eviction and Close, exactly as before.
	FlushEvery int

	// Backplane, when set, fans document updates between this server and
	// other instances that share it, so a horizontally-scaled deployment
	// (several servers behind a load balancer) converges on the same
	// document. For every document a server holds resident it Subscribes to
	// foreign updates (applying them to its in-memory copy and
	// re-broadcasting to its own clients) and Publishes each update its own
	// clients apply. Nil means single-instance: updates reach only the
	// clients connected to this server (plus the shared Store, if any).
	//
	// A foreign update is applied and re-broadcast locally but is NOT
	// re-persisted (the originating instance already persisted it to the
	// shared Store), does NOT fire OnChange (that fires once, on the
	// instance whose client made the edit), and is NOT re-published (which
	// would echo). So instances on a Backplane share one Store, and each
	// needs it set: an instance without a Store stores nothing its clients
	// send, and the others do not store it either. An instance with a Store
	// of its own would lack the edits other instances' clients made. Each
	// change is stored as it is applied, with no batching window (an edit
	// a client's update releases can be stored twice: docs/tech-debt.md).
	//
	// Presence/awareness is also carried, so clients see the cursors of
	// peers on other instances: a presence update is relayed to every
	// instance holding the document, and a clean disconnect propagates an
	// explicit tombstone. Presence is best-effort (the underlying protocol
	// is lossy): a foreign entry stays alive while the owning client's
	// heartbeats keep propagating and is otherwise evicted by each
	// instance's own timeout sweep, so a dropped heartbeat can briefly show
	// a stale or missing cursor until the next one lands. All instances in a
	// cluster must run a matching ygo version (already implied by the shared
	// Store) — the backplane framing is not version-negotiated.
	//
	// Carrying presence widens the reach of a presence flood — a client
	// flooding fabricated presence IDs on one instance has them relayed to
	// every instance holding the document — but relayed presence is admitted
	// under a separate origin-partitioned sub-cap (MaxForeignAwarenessClients),
	// so it occupies at most that many of each room's presence slots and, as
	// long as that sub-cap leaves a local reservation (it is below
	// MaxAwarenessClients, the default), cannot deny a newly-connecting LOCAL
	// client its slot; the flood's fabricated IDs still consume foreign slots
	// cluster-wide until they age out (self-healing when the flooder departs).
	// Lower MaxForeignAwarenessClients to shrink a flood's foreign footprint, or
	// front untrusted clients with your own presence validation, if this matters.
	//
	// SHARED STORE REQUIRED. Because a foreign update is applied only in
	// memory and never re-persisted by the receiving instance, every
	// instance sharing a document MUST be backed by the SAME Store (one
	// database, not a per-instance file). The backplane carries live deltas;
	// the shared Store is the source of truth an instance loads from when a
	// document first becomes resident (and reloads after an eviction). With
	// per-instance Stores a document silently loses every cross-instance
	// edit on the next eviction+reload, and a newly-resident instance cannot
	// obtain a document another instance already edited only in memory. Do
	// not run multi-instance without a shared Store.
	//
	// BACKPRESSURE. Publish delivers to each peer instance in order and
	// never drops an update (dropping a delta would diverge a peer). A peer
	// instance re-broadcasts a foreign update by queuing it to its local
	// connections, which never waits for their sockets, so a slow or stuck
	// client on one instance does not hold back the publishing client's
	// edits on another; that client is closed when it falls behind its own
	// queue (see MaxSendQueue and WriteTimeout). A backplane whose delivery
	// itself stalls still applies backpressure to the publishing client.
	Backplane backplane.Backplane

	// Logger receives the server's log lines: failures to store, flush,
	// version, load or relay a document (Warn or Error), connections closed
	// for being too slow, refusals at a limit (Warn, at most one line a
	// second per kind), and at Debug the connection lifecycle, frames that end
	// a connection and refused authentication. nil uses slog.Default(), read
	// at each line. Tokens, headers, query strings, update bytes and the text
	// of authentication refusals are never logged; Store and OnLoadDocument
	// error text is. docs/logging.md lists every line.
	Logger *slog.Logger
}

// defaultWriteTimeout bounds a per-peer write, and how long a message may
// wait in a send queue, when Options.WriteTimeout is unset.
const defaultWriteTimeout = 10 * time.Second

// Default send-queue bounds, applied to the zero value of
// Options.MaxSendQueue and Options.MaxSendQueueBytes.
const (
	defaultMaxSendQueue      = 4096
	defaultMaxSendQueueBytes = 16 << 20

	// defaultReadLimit is the per-message read limit when
	// Options.ReadLimit is zero. Four times it is the send queue's byte
	// default, so the two defaults stay in step.
	defaultReadLimit = 4 << 20
)

// Server is the http.Handler implementation. Construct with New
// and mount via Handler(). Safe for concurrent use.
type Server struct {
	opts Options

	// logSlots limit the lines a client or an outage can repeat (see
	// logLimited); deferredLogs holds lines raised under docsMu, guarded by
	// it; testNow replaces the limiter's clock in tests.
	logSlots      [numLogEvents]logSlot
	deferredLogs  []deferredLog
	deferredCount atomic.Int32
	testNow       func() int64

	docsMu sync.Mutex
	docs   map[string]*docState
	// closed flips in Close under docsMu. releaseConn's park branch checks
	// it so a disconnect racing (or arriving after) Close evicts instead of
	// parking into a registry no sweeper will scan again.
	closed bool

	// totalConns counts WebSocket connections across all documents, from
	// before their handshake to their release, backing the global
	// Options.MaxConns cap. reserveConn takes a slot with a compare-and-swap,
	// so the count never passes the cap and a reservation never waits on
	// docsMu; releaseConn (or the handler, for a connection that was not
	// admitted) gives it back.
	totalConns atomic.Int64

	// afterAccept, when set (tests only), runs right after a successful
	// WebSocket handshake in serveWS and serveHocuspocus.
	afterAccept func()

	// slowClientsClosed counts connections chosen for closing because they
	// fell behind their send queue (Stats.SlowClientsClosed).
	slowClientsClosed atomic.Int64

	// ops counts the server's own document operations (open Documents,
	// CloseDocument) so Close can wait for them to finish their effects
	// before it flushes and closes the Backplane. Add only under docsMu
	// while closed is false.
	ops sync.WaitGroup
	// stopMu serializes the Backplane's close between Close calls that
	// overlap. The loops' stops are once-only (versionOnce, awarenessOnce,
	// idleOnce).
	stopMu                               sync.Mutex
	versionOnce, awarenessOnce, idleOnce sync.Once
	// closeCalls counts the Close calls running, which Shutdown waits for
	// before it reads the final flushes' failures.
	closeCalls hookCount
	// bpCallbacks counts the Backplane deliveries applying (both the live
	// path and the drain of what came during a load); Close seals it.
	bpCallbacks hookCount
	// Shutdown's state. refusing is set once Shutdown began (refusingCh
	// is closed with it); wsHandlers and httpHandlers count the handlers
	// running, sealed by Shutdown; transports are the WebSockets accepted,
	// which Shutdown closes (transportsMu is a leaf lock).
	refusing                 atomic.Bool
	refusingCh               chan struct{}
	wsHandlers, httpHandlers hookCount
	transportsMu             sync.Mutex
	transports               map[*transport]struct{}
	shutdownOnce             sync.Once
	// loadCtx ends when Shutdown begins, ending the loads in progress.
	loadCtx      context.Context
	loadCancel   context.CancelFunc
	shutdownDone chan struct{}
	shutdownErr  error
	// flushing counts the final flushes running (flushDoc), and
	// flushFailures those that failed or panicked.
	flushing      hookCount
	flushFailures atomic.Int64
	// closedCh is closed when Close begins, waking server operations that
	// wait for a closing document.
	closedCh chan struct{}

	// leaving counts the connections between their release and the end of
	// their disconnect hooks, server-wide: Close waits for them, also for
	// one whose document its release already unloaded.
	leaving hookCount

	// seeding counts the OnSeed calls running; seedCtx is their context,
	// ended by Close (seedCancel), which then waits for them at most the
	// close limit.
	seeding    hookCount
	seedCtx    context.Context
	seedCancel context.CancelFunc

	// outboxes counts the documents' outbox goroutines that are running
	// (queueOwnChange) and outboxIdle, when not nil, is closed as the
	// last one exits: Close waits for them before it flushes and closes
	// the Backplane they publish on. Guarded by outboxMu.
	outboxMu   sync.Mutex
	outboxes   int
	outboxIdle chan struct{}

	// closeLimit bounds every close the server starts
	// (defaultCloseHandshakeLimit; tests shorten it).
	closeLimit time.Duration

	// Auto-versioning state (see versioning.go). versionDirty holds
	// the docNames updated since the last sweep; the stop/done pair
	// manages the ticker goroutine's lifecycle.
	versionMu    sync.Mutex
	versionDirty map[string]struct{}
	versionStop  chan struct{}
	versionDone  chan struct{}

	// Awareness-sweep state (see awareness_sweep.go). The stop/done
	// pair manages the eviction ticker goroutine's lifecycle.
	awarenessStop chan struct{}
	awarenessDone chan struct{}

	// Idle-doc sweep state (see idle_sweep.go); runs only when
	// Options.DocIdleTimeout is positive.
	idleStop   chan struct{}
	idleDone   chan struct{}
	idleCancel context.CancelFunc
}

// Default awareness-hardening parameters, applied to the zero value
// of the matching Options fields. The timeout matches y-protocols'
// outdatedTimeout; the client cap is generous for any real room while
// bounding a flood.
const (
	defaultAwarenessTimeout    = 30 * time.Second
	defaultMaxAwarenessClients = 4096
	defaultMaxConnsPerDoc      = 4096
)

// resolveForeignAwarenessCap turns the raw MaxForeignAwarenessClients option
// into the foreign presence sub-cap the Awareness layer enforces (0 = no
// sub-cap). maxClientsOpt is MaxAwarenessClients after its own zero-default has
// been applied (negative still meaning unlimited).
//
//   - foreignOpt < 0 disables the partition (foreign shares the full cap).
//   - foreignOpt == 0 (the default) reserves ~1/8 of a BOUNDED cap for local
//     clients, but always leaves a floor of at least one local slot when the cap
//     has room for one (effMax >= 2); a single-slot cap cannot reserve. Under an
//     unbounded total cap the default imposes no sub-cap, since there is no
//     memory bound to take a fraction of.
//   - foreignOpt > 0 is honored verbatim, clamped to a bounded total cap. It is
//     honored even under an unbounded total cap: bounding relayed presence while
//     leaving local presence unbounded is a valid memory choice. A value at or
//     above the total cap leaves no local reservation (the operator's choice).
func resolveForeignAwarenessCap(maxClientsOpt, foreignOpt int) int {
	effMax := maxClientsOpt
	if effMax < 0 {
		effMax = 0 // total presence unbounded
	}
	switch {
	case foreignOpt < 0:
		return 0 // partition disabled: foreign shares the full cap
	case foreignOpt == 0:
		if effMax <= 0 {
			return 0 // unbounded total -> impose no foreign sub-cap
		}
		reserved := effMax - effMax/8 // reserve ~1/8 of the cap for local clients
		if reserved >= effMax {
			// The 1/8 rounded to zero (effMax < 8): still reserve one slot so
			// the local floor is never zero when the cap can spare one.
			reserved = effMax - 1
		}
		return reserved
	default:
		if effMax > 0 && foreignOpt > effMax {
			return effMax
		}
		return foreignOpt
	}
}

// New returns a Server with the given options. The returned Server
// is ready to accept WS connections; call Handler() to obtain the
// http.Handler that performs the upgrade.
func New(opts Options) *Server {
	if b := opts.ClientIDBits; b != 0 && (b < 32 || b > 53) {
		panic(fmt.Sprintf("server: Options.ClientIDBits is %d; want 0 or 32 to 53", b))
	}
	if opts.DocNameFn == nil {
		opts.DocNameFn = defaultDocName
	}
	if opts.AwarenessTimeout == 0 {
		opts.AwarenessTimeout = defaultAwarenessTimeout
	}
	if opts.MaxAwarenessClients == 0 {
		opts.MaxAwarenessClients = defaultMaxAwarenessClients
	}
	opts.MaxForeignAwarenessClients = resolveForeignAwarenessCap(opts.MaxAwarenessClients, opts.MaxForeignAwarenessClients)
	s := &Server{
		opts:         opts,
		docs:         map[string]*docState{},
		closeLimit:   defaultCloseHandshakeLimit,
		closedCh:     make(chan struct{}),
		refusingCh:   make(chan struct{}),
		transports:   map[*transport]struct{}{},
		shutdownDone: make(chan struct{}),
	}
	s.seedCtx, s.seedCancel = context.WithCancel(context.Background())
	s.loadCtx, s.loadCancel = context.WithCancel(context.Background())
	s.warnBadOriginPatterns()
	s.startVersioning()
	s.startAwarenessSweep()
	s.startIdleSweep()
	return s
}

// Handler returns the http.Handler that performs the WebSocket
// upgrade and routes the resulting connection through the sync
// state machine. Mount it on a mux pattern such as "/" or
// "/collab/{docName}".
func (s *Server) Handler() http.Handler {
	return s.countedWS(s.serveWS)
}

// Stats is a point-in-time snapshot of server load returned by Stats.
type Stats struct {
	// Documents is the number of documents resident in memory: rooms with
	// at least one live connection, plus rooms kept warm by DocIdleTimeout
	// after their last connection departed.
	Documents int
	// IdleDocuments is how many of Documents are currently idle-resident
	// (kept warm by DocIdleTimeout, zero connections). Always zero when
	// idle keep-warm is off.
	IdleDocuments int
	// Connections is the total number of live WebSocket connections
	// across all resident documents (Hocuspocus counts document keys).
	Connections int
	// Docs is the per-document breakdown, one entry per resident document,
	// sorted by Name for a stable read. Documents is len(Docs) and
	// Connections is the sum of their Connections. Ranging over it lets an
	// adopter surface hot rooms without its own accounting.
	Docs []DocStat
	// SlowClientsClosed counts the connections the server chose to close
	// for falling behind their room since it started: a send queue at
	// Options.MaxSendQueue or MaxSendQueueBytes, or a queued message older
	// than Options.WriteTimeout. Each is counted once, when chosen; one that
	// does not read at all may end through its write deadline instead of
	// the 1013 close.
	SlowClientsClosed int64
}

// DocStat is the per-document line of a Stats snapshot.
type DocStat struct {
	// Name is the docName of a resident document.
	Name string
	// Connections is the number of live document connections on it.
	// Each Hocuspocus routing key counts separately, even on a shared socket.
	Connections int
	// QueuedMessages and QueuedBytes sum what is queued on the document's
	// connections and not yet taken by their writers, replies included. A
	// value that stays high points at a client that cannot keep up.
	QueuedMessages int
	QueuedBytes    int64
}

// Stats returns a point-in-time snapshot of resident documents and live
// connections, including a per-document breakdown (Stats.Docs). It is safe
// for concurrent use and cheap: it walks the document registry under the
// registry lock, taking each document's connection lock only briefly.
// Adopters typically poll it to feed their own metrics, health, or
// capacity surfaces (pair it with the OnConnect and OnDisconnect hooks for
// event-level accounting). Lock order docsMu -> connsMu matches the rest
// of the server.
func (s *Server) Stats() Stats {
	s.docsMu.Lock()
	defer s.docsMu.Unlock()
	st := Stats{
		Documents:         len(s.docs),
		Docs:              make([]DocStat, 0, len(s.docs)),
		SlowClientsClosed: s.slowClientsClosed.Load(),
	}
	for name, ds := range s.docs {
		line := DocStat{Name: name}
		ds.connsMu.RLock()
		line.Connections = len(ds.conns)
		for c := range ds.conns {
			n, b := c.queue.backlogForRoute(c.route) // the queue lock is a leaf under connsMu
			line.QueuedMessages += n
			line.QueuedBytes += b
		}
		ds.connsMu.RUnlock()
		st.Connections += line.Connections
		if !ds.idleSince.IsZero() {
			st.IdleDocuments++
		}
		st.Docs = append(st.Docs, line)
	}
	sort.Slice(st.Docs, func(i, j int) bool { return st.Docs[i].Name < st.Docs[j].Name })
	return st
}

// Flush compacts docName's persisted update log into a single snapshot
// through the configured Store, forcing a durable checkpoint on demand
// without evicting the document or disturbing its live connections. It is
// the explicit form of the compaction the server already performs when a
// document is evicted or the server closes.
//
// Every applied update is persisted incrementally as it arrives, so Flush
// does not push unsaved in-memory state; it consolidates what is already
// stored, keeping the log compact and the next load fast. Call it before a
// backup, or on a schedule for hot documents.
//
// With no Store configured it is a no-op returning nil, as is a docName
// the Store has never seen. It is safe to call on a live document: a
// concurrent edit that commits mid-flush never loses data - when an
// update's causal dependency has not itself been stored yet (normal for a
// moment, because updates are applied and broadcast before they are
// persisted), Flush refuses to compact and returns
// persist.ErrIncompleteLog with the log untouched; retry shortly. Under
// heavy concurrent writes to the same document Flush may return a
// transient store error, in which case retry. It takes no server lock, so
// it never blocks connection admission or eviction.
func (s *Server) Flush(ctx context.Context, docName string) error {
	if s.opts.Store == nil {
		return nil
	}
	return s.opts.Store.Flush(ctx, docName)
}

// Close flushes every resident document through the configured Store,
// evicts the idle ones (a document with live connections stays until its
// last connection leaves), and closes the configured Backplane connection.
// It does not close connections that are still open: they keep working
// until their clients leave, and http.Server.Shutdown does not close
// them either, because WebSocket connections are hijacked from the HTTP
// server. A process that exits after Close ends them; Shutdown closes
// them first. The disconnect hooks of connections that already left are
// waited for (within ctx, at most the close limit, 15 seconds by default);
// CloseDocument with force closes a document's connections and waits for
// theirs.
//
// Backplane deliveries stop when Close has waited for the server's
// operations, before the changes the documents queued (their outboxes)
// are waited for: a delivery that comes later is dropped, and a
// connection still open gets no more relayed updates (it got none after
// the Backplane's close before either). The background loops (versioning,
// the awareness and idle sweeps) are waited for within ctx; one still
// running is reported in the error, and a later Close waits for it again.
// Close may run again, and from several goroutines at once.
//
// Returns the first error encountered while flushing or closing the
// backplane, but continues past errors so partial failure leaves no
// leaks.
func (s *Server) Close(ctx context.Context) error {
	s.closeCalls.add()
	defer s.closeCalls.done()
	// No new server operation starts from here (they check closed when
	// they pin), and those already running finish their effects - store,
	// publish, fan-out - before the flush and the Backplane close below.
	s.docsMu.Lock()
	if !s.closed {
		s.closed = true
		if s.closedCh != nil { // a Server not made by New (white-box tests)
			close(s.closedCh)
		}
	}
	s.docsMu.Unlock()
	var firstErr error
	// Seeds stop first: their context ends, and a result that comes later
	// is dropped (closed is set); a seed that ignores its context is waited
	// for at most the close limit.
	if s.seedCancel != nil {
		s.seedCancel()
	}
	seedCtx, cancelSeeds := context.WithTimeout(ctx, s.closeLimit)
	if err := s.seeding.wait(seedCtx); err != nil && ctx.Err() != nil && firstErr == nil {
		firstErr = fmt.Errorf("server: waiting for seeds: %w", err)
	}
	cancelSeeds()
	opsDone := make(chan struct{})
	go func() {
		s.ops.Wait()
		close(opsDone)
	}()
	select {
	case <-opsDone:
	case <-ctx.Done():
		firstErr = fmt.Errorf("server: waiting for open documents: %w", ctx.Err())
	}
	// Backplane deliveries stop here, and those already applying finish,
	// so none queues a change after the outboxes are waited for. Relayed
	// updates stop a few steps before the Backplane's close below: a
	// connection still open after Close gets no more of them either way.
	s.bpCallbacks.seal()
	if err := s.bpCallbacks.wait(ctx); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("server: waiting for Backplane deliveries: %w", err)
	}
	// The changes the documents made themselves after Backplane messages
	// are stored and published by their outboxes: before the flush and
	// the Backplane close below.
	if err := s.waitOutboxes(ctx); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("server: waiting for documents' own changes: %w", err)
	}
	// Disconnect hooks already running (a connection that left on its own,
	// or one CloseDocument closed) finish before the server does, so a
	// webhook closed after the server sends what they report: within ctx
	// and at most the close limit, as CloseDocument waits for them.
	hooksCtx, cancelHooks := context.WithTimeout(ctx, s.closeLimit)
	if err := s.leaving.wait(hooksCtx); err != nil && ctx.Err() != nil && firstErr == nil {
		firstErr = fmt.Errorf("server: waiting for disconnect hooks: %w", err)
	}
	cancelHooks()
	// Each loop is told to stop once, whichever Close comes first; every
	// Close then waits for the loops within its own ctx, outside any lock,
	// so one Close stuck on a loop holds no other.
	s.signalVersioning()
	s.signalAwarenessSweep()
	s.signalIdleSweep()
	for _, l := range []struct {
		done <-chan struct{}
		name string
	}{{s.versionDone, "versioning"}, {s.awarenessDone, "the awareness sweep"}, {s.idleDone, "the idle sweep"}} {
		if err := waitLoop(ctx, l.done, l.name); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.docsMu.Lock()
	names := make([]string, 0, len(s.docs))
	var parked []*docState
	for name, st := range s.docs {
		names = append(names, name)
		// Drain idle-parked documents now: with the sweeper stopped nothing
		// else would ever evict them, and their backplane subscriptions must
		// not outlive the server. Docs with live connections tear down via
		// their own releaseConn as usual.
		// Retained documents (server writes without a Store) end here too.
		if (!st.idleSince.IsZero() || st.retain) && st.pins == 0 && st.closing == nil {
			st.connsMu.Lock()
			if len(st.conns) == 0 {
				s.retireLocked(st)
				parked = append(parked, st)
			}
			st.connsMu.Unlock()
		}
	}
	s.docsMu.Unlock()
	for _, st := range parked {
		st.stopBackplane()
		// The final flush for these names happens in the walk below.
	}

	for _, name := range names {
		if s.opts.Store != nil {
			if err := s.flushDoc(ctx, name); err != nil {
				s.logFlushFailed(name, "close", err)
				if firstErr == nil {
					firstErr = fmt.Errorf("flush %q: %w", name, err)
				}
			}
		}
	}
	// Close this server's backplane connection, stopping every subscription
	// it still holds (a graceful conn drain would unsub each on eviction,
	// but Close may run before that; closing the connection is idempotent
	// and stops any that linger). The connection is this server's own; the
	// shared hub or broker outlives it.
	if s.opts.Backplane != nil {
		// One at a time: a Backplane may be closed more than once, not
		// from two goroutines at once.
		if err := s.closeBackplane(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("backplane close: %w", err)
		}
	}
	return firstErr
}

// closeBackplane closes the Backplane, one Close at a time. Its panic is
// returned as an error: the lock is let go, and the Close (or Shutdown)
// running it goes on.
func (s *Server) closeBackplane() (err error) {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	done := false
	defer func() {
		if !done {
			err = fmt.Errorf("panicked: %v", recover())
		}
	}()
	err = s.opts.Backplane.Close()
	done = true
	return err
}

// backplaneDelivery applies one Backplane delivery unless Close sealed
// them, counted while it runs.
// retireLocked removes st from the registry and stops its Backplane
// deliveries (bpStopped), so a handler the backplane still calls after
// the copy is let go does not apply to it, also before its unsubscribe
// runs off-lock. The caller holds docsMu.
func (s *Server) retireLocked(st *docState) {
	delete(s.docs, st.name)
	st.bpStopped.Store(true)
}

// stopBackplane stops st's Backplane deliveries and its subscription.
func (st *docState) stopBackplane() {
	st.bpStopped.Store(true)
	if st.backplaneUnsub != nil {
		st.backplaneUnsub()
	}
}

// deliverBackplane applies a Backplane message to state unless the server
// let state go (bpStopped). A call that read the flag before it was set
// still applies, with its follow-ups: the server does not wait for
// deliveries in flight, as an eviction can run inside one (a hook or
// observer closing the document), and the follow-ups are real changes
// (docs/tech-debt.md).
func (s *Server) deliverBackplane(state *docState, update []byte, logf logFunc) {
	s.backplaneDelivery(func() {
		if state.bpStopped.Load() {
			return
		}
		if testAfterDeliveryCheck != nil {
			testAfterDeliveryCheck(state)
		}
		s.applyBackplaneMessage(state, update, logf)
	})
}

// testAfterDeliveryCheck, set by tests only, runs in deliverBackplane
// between the stop check and the apply.
var testAfterDeliveryCheck func(*docState)

func (s *Server) backplaneDelivery(apply func()) {
	if !s.bpCallbacks.tryAdd() {
		return
	}
	defer s.bpCallbacks.done()
	apply()
}

// flushDoc is a final Store.Flush of a document: its last before it is
// let go or the server closes (settle's park, an eviction, Close's walk).
// It is counted while it runs (flushing) and when it fails (flushFailures),
// for Shutdown's report. A panic of the Store is recovered and returned as
// an error, so the goroutine flushing (a connection's release, the idle
// sweep, CloseDocument's worker, Shutdown's) goes on with its cleanup.
func (s *Server) flushDoc(ctx context.Context, name string) (err error) {
	s.flushing.add()
	defer s.flushing.done()
	done := false
	defer func() {
		if !done {
			err = fmt.Errorf("Store.Flush panicked: %v", recover())
		}
		// ErrIncompleteLog is transient, not a failure (logFlushFailed
		// does not log it either).
		if err != nil && !errors.Is(err, persist.ErrIncompleteLog) {
			s.flushFailures.Add(1)
		}
	}()
	err = s.opts.Store.Flush(ctx, name)
	done = true
	return err
}

// hookCount counts work Close waits for. Unlike a WaitGroup it may grow
// again while a wait runs.
type hookCount struct {
	mu     sync.Mutex
	n      int
	zero   chan struct{} // closed when n drops to 0 while someone waits
	sealed bool          // tryAdd refuses once set
}

// tryAdd counts one more unless the count is sealed: what it counts is
// then refused, never counted after a wait saw zero.
func (h *hookCount) tryAdd() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sealed {
		return false
	}
	h.n++
	return true
}

// count is how many are counted now.
func (h *hookCount) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n
}

// seal makes tryAdd refuse from now on.
func (h *hookCount) seal() {
	h.mu.Lock()
	h.sealed = true
	h.mu.Unlock()
}

func (h *hookCount) add() {
	h.mu.Lock()
	h.n++
	h.mu.Unlock()
}

func (h *hookCount) done() {
	h.mu.Lock()
	h.n--
	if h.n == 0 && h.zero != nil {
		close(h.zero)
		h.zero = nil
	}
	h.mu.Unlock()
}

// wait waits until the count is 0, or ctx ends.
func (h *hookCount) wait(ctx context.Context) error {
	for {
		h.mu.Lock()
		if h.n == 0 {
			h.mu.Unlock()
			return nil
		}
		if h.zero == nil {
			h.zero = make(chan struct{})
		}
		zero := h.zero
		h.mu.Unlock()
		select {
		case <-zero:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// disconnected calls OnDisconnect and then OnDisconnectContext for an
// admitted connection that left docName.
func (s *Server) disconnected(c *conn, docName, socketID string, r *http.Request) {
	if s.opts.OnDisconnect != nil {
		s.opts.OnDisconnect(c.idForLog, docName)
	}
	if s.opts.OnDisconnectContext != nil {
		s.opts.OnDisconnectContext(DisconnectInfo{
			ConnID:   c.idForLog,
			SocketID: socketID,
			DocName:  docName,
			Request:  r,
			Context:  c.appCtx.get(),
		})
	}
}

// maxConnsPerDoc resolves the per-document connection cap from options:
// zero selects the default, a negative option disables the cap
// (returned as -1, which addConn treats as unlimited). Resolved lazily
// per call rather than normalized in New, so Options stays a faithful
// record of caller input and the -1 unlimited sentinel is preserved.
func (s *Server) maxConnsPerDoc() int {
	switch {
	case s.opts.MaxConnsPerDoc == 0:
		return defaultMaxConnsPerDoc
	case s.opts.MaxConnsPerDoc < 0:
		return -1
	default:
		return s.opts.MaxConnsPerDoc
	}
}

// maxSendQueue resolves the per-connection fan-out message bound: zero
// selects the default, a negative option disables it (-1).
func (s *Server) maxSendQueue() int {
	switch {
	case s.opts.MaxSendQueue == 0:
		return defaultMaxSendQueue
	case s.opts.MaxSendQueue < 0:
		return -1
	default:
		return s.opts.MaxSendQueue
	}
}

// maxSendQueueBytes resolves the per-connection fan-out byte threshold: zero
// selects 16 MiB, or four times a larger positive ReadLimit, so raising
// ReadLimit raises it too; a negative option disables it (-1).
func (s *Server) maxSendQueueBytes() int64 {
	switch {
	case s.opts.MaxSendQueueBytes == 0:
		b := int64(defaultMaxSendQueueBytes)
		if rl := s.opts.ReadLimit; rl > b/4 {
			if rl > math.MaxInt64/4 {
				return math.MaxInt64
			}
			b = 4 * rl
		}
		return b
	case s.opts.MaxSendQueueBytes < 0:
		return -1
	default:
		return s.opts.MaxSendQueueBytes
	}
}

// maxConns resolves the global connection cap from options: zero or
// negative means unlimited (returned as -1), mirroring MaxDocs, because a
// server-wide connection count scales with deployment size. A positive
// value is the cap. Resolved lazily per call so Options stays a faithful
// record of caller input.
func (s *Server) maxConns() int {
	if s.opts.MaxConns <= 0 {
		return -1
	}
	return s.opts.MaxConns
}

// defaultDocName returns the URL path below the ServeMux pattern the
// request matched, or the whole path without its leading slash when
// there is no pattern or the path does not start with it (the handler
// used directly, or behind http.StripPrefix). It keeps every remaining
// segment: dropping one would put the rooms "team-a/doc" and
// "team-b/doc" in one document.
func defaultDocName(r *http.Request) string {
	p := r.URL.Path
	if prefix := patternPathPrefix(r.Pattern); prefix != "" && strings.HasPrefix(p, prefix) {
		return p[len(prefix):]
	}
	return strings.TrimPrefix(p, "/")
}

// patternPathPrefix returns the mount point of a ServeMux pattern: its
// literal path up to the first wildcard, cut after the last slash and
// unescaped as r.URL.Path is. "GET example.com/collab/{doc...}" gives
// "/collab/"; the exact patterns "/ws/doc" and "/ws" give "/ws/" and "/",
// so their names stay "doc" and "ws". It returns "" for an empty pattern.
func patternPathPrefix(pattern string) string {
	if i := strings.IndexAny(pattern, " \t"); i >= 0 {
		pattern = strings.TrimLeft(pattern[i:], " \t")
	}
	i := strings.IndexByte(pattern, '/')
	if i < 0 {
		return ""
	}
	pattern = pattern[i:]
	if j := strings.IndexByte(pattern, '{'); j >= 0 {
		pattern = pattern[:j]
	}
	pattern = pattern[:strings.LastIndexByte(pattern, '/')+1]
	if u, err := url.PathUnescape(pattern); err == nil {
		pattern = u
	}
	return pattern
}

func (s *Server) serveWS(w http.ResponseWriter, r *http.Request) {
	docName := s.opts.DocNameFn(r)
	if docName == "" {
		s.serveHocuspocus(w, r)
		return
	}

	if refuseUpgradeWithBody(w, r) {
		s.logHandshake(transportWS, "request body")
		return
	}
	// Take the global connection slot before the handshake completes, so a
	// client whose handshake completed holds it (reserveConn). The handler
	// owns it until the connection is admitted and releaseConn is set to
	// give it back; every other exit, a panic included, releases it here.
	reserved := s.reserveConn()
	slotHeld := reserved
	defer func() {
		if slotHeld {
			s.totalConns.Add(-1)
		}
	}()

	// Keep the hijacked transport, so every close the server starts can be
	// bounded (see defaultCloseHandshakeLimit).
	aw, rec := recordHijack(w)
	wsConn, err := s.acceptBounded(w, aw, r, transportWS, &websocket.AcceptOptions{
		OriginPatterns: s.opts.OriginPatterns,
	})
	if err != nil {
		// websocket.Accept already wrote a response.
		return
	}
	var raw net.Conn
	if rec != nil {
		raw = rec.conn
	}
	// Shutdown closes what it finds registered; one that began meanwhile
	// is refused here.
	tr := &transport{ws: wsConn, raw: raw}
	if !s.registerTransport(tr) {
		closeWithin(wsConn, raw, s.closeLimit, websocket.StatusGoingAway, shuttingDownReason)
		return
	}
	defer s.unregisterTransport(tr)
	if s.afterAccept != nil {
		s.afterAccept()
	}
	readLimit := s.opts.ReadLimit
	if readLimit == 0 {
		readLimit = defaultReadLimit
	}
	wsConn.SetReadLimit(readLimit)

	if !reserved {
		// Server is at its global connection cap. Transient capacity, same
		// close code as the document cap; the reason distinguishes.
		s.logRefused(evRefusedServerConns, transportWS, docName)
		closeWithin(wsConn, raw, s.closeLimit, websocket.StatusTryAgainLater, "server connection limit reached")
		return
	}
	// A panic before admission (an adopter's OnLoadDocument, say) leaves the
	// hijacked socket to no one: net/http recovers the handler but does not
	// close a hijacked connection, so the client would wait on it. Close it
	// and let the panic go on to net/http's log.
	admitting := true
	defer func() {
		if admitting {
			if p := recover(); p != nil {
				_ = wsConn.CloseNow()
				panic(p)
			}
		}
	}()
	c, state, ok, err := s.admitDocument(r.Context(), docName, wsConn, raw, nil, "", true)
	admitting = false
	if err != nil || !ok {
		// Refused: give the slot back before the close, which can take
		// up to closeLimit.
		s.totalConns.Add(-1)
		slotHeld = false
	}
	if err != nil {
		if errors.Is(err, errShuttingDown) {
			// A document loaded for this connection is let go as after a
			// last release.
			if state != nil {
				s.settle(context.Background(), state)
			}
			closeWithin(wsConn, raw, s.closeLimit, websocket.StatusGoingAway, shuttingDownReason)
			return
		}
		if errors.Is(err, errServerDocsFull) {
			// Server is at its document cap. Signal transient capacity so
			// a client can back off and retry, distinct from the per-doc
			// connection cap's policy-violation close.
			s.logRefused(evRefusedServerDocs, transportWS, docName)
			closeWithin(wsConn, raw, s.closeLimit, websocket.StatusTryAgainLater, "server document limit reached")
			return
		}
		s.logLoadFailed(r.Context(), transportWS, docName, err)
		closeWithin(wsConn, raw, s.closeLimit, websocket.StatusInternalError,
			closeReason(fmt.Sprintf("load doc: %v", err)))
		return
	}
	if !ok {
		// Room is at its connection cap. Refuse the newest socket and
		// leave the established ones untouched. The resolved cap is
		// always >= 1 (or negative = unlimited), so a rejection means
		// the room already holds a live connection and its docState is
		// never orphaned on this path.
		s.logRefused(evRefusedDocConns, transportWS, docName)
		closeWithin(wsConn, raw, s.closeLimit, websocket.StatusPolicyViolation, "document connection limit reached")
		return
	}
	// The connection is in its room from here on, so broadcasts may already
	// queue to it; its writer drains them. releaseConn stops and joins it.
	c.startWriter()
	if !tr.attach(c) {
		// Shutdown is closing the socket: it ends the read loop below.
		c.closeFromServer(websocket.StatusGoingAway, shuttingDownReason)
	}
	// Tear down on exit no matter what, including a panic inside the
	// adopter's OnConnect: register the cleanup defer BEFORE calling
	// OnConnect so releaseConn always runs and the room slot can never
	// leak. OnDisconnect fires only for a connection OnConnect accepted
	// (or any admitted connection when OnConnect is nil), after the
	// connection's writer has exited and its socket is closed.
	accepted := s.opts.OnConnect == nil && s.opts.OnConnectContext == nil
	c.request = r
	defer func() {
		pre := c.queue.terminalCause() // before the release sets its own
		// Counted before the connection leaves conns, so CloseDocument,
		// which waits for conns to empty, sees it and waits for its hooks.
		state.leaving.Add(1)
		defer state.leaving.Done()
		s.leaving.add()
		defer s.leaving.done()
		s.releaseConn(r.Context(), state, c) // joins the writer
		if accepted {
			c.logClosed(c.endCause(pre))
		}
		if accepted {
			s.disconnected(c, docName, c.idForLog, r)
		}
	}()
	// releaseConn gives the slot back from here on.
	slotHeld = false

	if s.opts.OnConnectContext != nil {
		// OnConnect returning the connection's context, with its contract.
		v, err := s.opts.OnConnectContext(ConnectInfo{ConnID: c.idForLog, SocketID: c.idForLog, DocName: docName, Request: r})
		if err != nil {
			s.logUnauthorized(transportWS, docName, slog.String("conn", c.idForLog))
			c.closeFromServer(websocket.StatusPolicyViolation, "connection rejected")
			return
		}
		c.appCtx.set(v)
		accepted = true
	} else if s.opts.OnConnect != nil {
		// Request-aware gate, before syncing starts. A rejection (or a
		// panic) tears the connection back down via the defer above
		// without firing OnDisconnect.
		if err := s.opts.OnConnect(c.idForLog, docName, r); err != nil {
			s.logUnauthorized(transportWS, docName, slog.String("conn", c.idForLog))
			c.closeFromServer(websocket.StatusPolicyViolation, "connection rejected")
			return
		}
		accepted = true
	}
	c.logOpened()
	s.startSeed(c.state, r, c.appCtx.get())

	// Resolve read-only status before the read loop starts, so the
	// handler (read on its own goroutine) sees a settled flag.
	if s.opts.ReadOnly != nil {
		c.handler.ReadOnly = s.opts.ReadOnly(docName, r)
	}

	if err := c.handler.SendInitialSync(); err != nil {
		return
	}

	c.readLoop(r.Context())
}

// docState carries the Doc + Awareness + connection set for one
// docName. Created lazily by getOrCreateDocLocked; freed by releaseConn
// when the last connection departs, or - when DocIdleTimeout parks it
// instead - by the idle sweep, the MaxIdleDocs bound, or Close.
type docState struct {
	name      string
	doc       *doc.Doc
	awareness *awareness.Awareness

	// backplaneUnsub stops this document's backplane subscription; nil when
	// no Backplane is configured. Set under docsMu when the document
	// becomes resident, called once when it is evicted (stopBackplane).
	backplaneUnsub func()
	// bpStopped is set when the server lets this copy go: under docsMu as
	// it leaves the registry (retireLocked), and before the unsubscribe
	// (stopBackplane; CloseDocument unsubscribes while the copy is still
	// registered as closing). A Backplane delivery to a stopped copy is
	// dropped (deliverBackplane): the backplane may still call a handler
	// it admitted before the unsubscribe.
	bpStopped atomic.Bool

	// idleSince is the instant the last connection departed while
	// DocIdleTimeout keeps the document resident; the zero value means the
	// document has connections (or idle keep-warm is off). Guarded by docsMu:
	// set in releaseConn's park path, cleared in admitConn on a successful
	// admission, read by the idle sweep — all under the registry lock.
	idleSince time.Time

	// persistsSinceFlush counts successfully stored updates, backing
	// Options.FlushEvery. Atomic: read goroutines of concurrent connections
	// increment it without shared locking.
	persistsSinceFlush atomic.Int64

	// flushFailStreak counts consecutive automatic-flush failures, backing
	// the FlushEvery backoff: after k failures the next attempt waits
	// every<<min(k,5) stored updates, so a persistently failing store is
	// retried (and logged) geometrically less often instead of re-merging
	// the whole log every N updates. Reset to zero on success.
	flushFailStreak atomic.Int64
	// storeFails counts the StoreUpdate calls of this copy that failed and
	// storeWhole is its value when the whole document was last stored
	// (storeWholeState). While they differ the Store is behind: it lacks
	// something the document holds, which the same update sent again does
	// not bring (it changes nothing here), and which no one sends again
	// when the server derived it (released content, a format cleanup).
	// The next write then stores the whole document too (forwardApplied).
	storeFails, storeWhole atomic.Uint64
	// lastWhole is when a connection's update last tried that (monoNow),
	// so an outage costs one whole-document encoding a second.
	lastWhole atomic.Int64

	// leaving counts the connections of this copy between their removal
	// from conns and the end of their disconnect hooks: CloseDocument
	// waits for them, so the hooks of the connections it closed have run
	// when it returns.
	leaving sync.WaitGroup

	// outQueue holds the changes this copy made while applying Backplane
	// messages (follow-ups' updates) until its outbox goroutine has
	// stored, published and reported them (queueOwnChange); outRunning
	// says that goroutine is alive, outDropped counts the changes a full
	// queue refused since its last line. Guarded by outMu.
	outMu      sync.Mutex
	outQueue   [][]byte
	outRunning bool
	outDropped int

	connsMu sync.RWMutex
	conns   map[*conn]struct{}

	// pins counts open server Documents (OpenDocument) and server writes
	// in flight; a pinned document is not settled (parked or evicted) when
	// its last connection leaves. Guarded by docsMu.
	pins int
	// retain keeps a document resident after its last connection and pin
	// are gone: set when a server write changed it on a server without a
	// Store, where evicting would lose the write. Guarded by docsMu.
	retain bool
	// closing is non-nil while CloseDocument closes this document: new
	// connections and pins for its name wait for it to be closed, then
	// load afresh. closeWake is signalled when a connection or pin leaves
	// while it closes. Guarded by docsMu.
	closing   chan struct{}
	closeWake chan struct{}

	// instance is random per loaded copy and revision counts the updates
	// sent on for it after they were applied (a connection's, the server's
	// own, the Backplane's; see forwardApplied), counting those that change
	// only the pending buffer and not those that changed nothing: together
	// they are HTTPSyncHandler's ETag, which a reload or another instance
	// never repeats. Bumped after the apply, a revision read before a
	// snapshot is never newer than the snapshot.
	instance uint64
	revision atomic.Uint64
	// readOnlyLoad is set when an HTTP read loaded the document and cleared
	// when a connection or a write pin takes it: such a document that holds
	// nothing is dropped when the last read lets it go (unpinRead). Guarded
	// by docsMu.
	readOnlyLoad bool

	// seedStarted is set when OnSeed is started for this residency.
	seedStarted atomic.Bool
}

// errDocClosing is returned by getOrCreateDocLocked when CloseDocument
// started closing the document between a caller's waitNotClosing and its
// lookup; the caller waits again.
var errDocClosing = errors.New("server: document is closing")

// waitNotClosing waits until no CloseDocument is closing docName. For a
// server operation (op) it returns ErrServerClosed once Close has begun,
// waiting or not; a connection waits the close out.
func (s *Server) waitNotClosing(ctx context.Context, docName string, op bool, abort <-chan struct{}) error {
	for {
		s.docsMu.Lock()
		if op && s.closed {
			s.docsMu.Unlock()
			return ErrServerClosed
		}
		st := s.docs[docName]
		var ch chan struct{}
		if st != nil {
			ch = st.closing
		}
		s.docsMu.Unlock()
		if ch == nil {
			return nil
		}
		var closed, refusing <-chan struct{}
		if op {
			closed = s.closedCh
		} else {
			refusing = s.refusingCh
		}
		select {
		case <-ch:
		case <-closed:
		case <-refusing:
			return errShuttingDown
		case <-abort:
			return errDocClosing
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// errServerDocsFull is returned by getOrCreateDocLocked when admitting a
// new document would exceed Options.MaxDocs. serveWS maps it to a
// StatusTryAgainLater close so a client learns the rejection is
// transient server capacity, not a per-document policy limit.
var errServerDocsFull = errors.New("server: document limit reached")

// errServerConnsFull is returned by admitConn when admitting another
// connection would exceed Options.MaxConns, the global connection cap.
// serveWS maps it, like errServerDocsFull, to a StatusTryAgainLater close
// so a client learns the rejection is transient server capacity.
var errServerConnsFull = errors.New("server: connection limit reached")

// getOrCreateDocLocked returns the docState for docName, creating it
// (and loading from Store, if configured) on first request. The caller
// MUST hold s.docsMu. Holding docsMu across both this lookup/create and
// the connection insert (see admitConn) is what makes admission atomic
// with eviction: it is the mechanism that closes the split-room window.
func (s *Server) getOrCreateDocLocked(ctx context.Context, docName string) (*docState, error) {
	if state, ok := s.docs[docName]; ok {
		if state.closing != nil {
			return nil, errDocClosing
		}
		return state, nil
	}

	// Creating a new room: enforce the global document cap before any
	// (potentially expensive) Store load, so a peer at the cap cannot
	// force loads it will not be allowed to keep. Existing rooms (the
	// cache hit above) are never rejected.
	if s.opts.MaxDocs > 0 && len(s.docs) >= s.opts.MaxDocs {
		return nil, errServerDocsFull
	}

	// Subscribe to foreign updates BEFORE loading the document. Loading first
	// and subscribing after would leave a window in which an update another
	// instance publishes during our load reaches neither the not-yet-live
	// subscription nor the already-read copy, permanently diverging this
	// instance (a missing causal dependency parks every later edit from that
	// client). Subscribing first buffers any such update; it is drained into
	// the doc once loaded. Until the docState is registered, any early return
	// must release the subscription so it does not leak.
	var buf *bufferedApply
	var backplaneUnsub func()
	if s.opts.Backplane != nil {
		buf = &bufferedApply{}
		unsub, err := s.opts.Backplane.Subscribe(docName, buf.onUpdate)
		if err != nil {
			return nil, fmt.Errorf("backplane subscribe for %q: %w", docName, err)
		}
		backplaneUnsub = unsub
	}
	registered := false
	defer func() {
		if !registered && backplaneUnsub != nil {
			backplaneUnsub()
		}
	}()

	// The load's context ends with the caller's, or when Shutdown begins
	// (cause errShuttingDown): a load cut short by it is a refusal, not a
	// load failure.
	loadCtx, cancelLoad := context.WithCancelCause(ctx)
	defer cancelLoad(nil)
	if s.loadCtx != nil {
		stop := context.AfterFunc(s.loadCtx, func() { cancelLoad(errShuttingDown) })
		defer stop()
	}
	failed := func(err error) error {
		if errors.Is(context.Cause(loadCtx), errShuttingDown) {
			return errShuttingDown
		}
		return err
	}

	docOpts := doc.Options{ClientIDBits: s.opts.ClientIDBits}
	var d *doc.Doc
	if s.opts.Store != nil {
		loaded, err := persist.LoadDoc(loadCtx, s.opts.Store, docName, docOpts)
		if err != nil {
			return nil, failed(err)
		}
		d = loaded
	} else {
		d = doc.NewDocWithOptions(docOpts)
	}

	// OnLoadDocument seeds/loads initial content on first load, applied
	// on top of any Store history. An error aborts before registration
	// (no half-doc); a returned update is applied as V1 content.
	if s.opts.OnLoadDocumentContext != nil || s.opts.OnLoadDocument != nil {
		var seed []byte
		var err error
		if s.opts.OnLoadDocumentContext != nil {
			seed, err = s.opts.OnLoadDocumentContext(loadCtx, docName)
		} else {
			seed, err = s.opts.OnLoadDocument(docName)
		}
		if err != nil {
			return nil, failed(fmt.Errorf("OnLoadDocument(%q): %w", docName, err))
		}
		if len(seed) > 0 {
			if err := encoding.ApplyStoredUpdate(d, seed); err != nil {
				return nil, failed(fmt.Errorf("apply OnLoadDocument seed for %q: %w", docName, err))
			}
		}
	}

	aw := awareness.New(d.ClientID())
	aw.SetMaxClients(s.opts.MaxAwarenessClients)
	aw.SetMaxForeignClients(s.opts.MaxForeignAwarenessClients)
	state := &docState{
		name:      docName,
		doc:       d,
		awareness: aw,
		conns:     map[*conn]struct{}{},
		instance:  rand.Uint64(),
	}
	state.backplaneUnsub = backplaneUnsub

	// Activate the buffered subscription onto the live doc: drain any foreign
	// updates that arrived during the load, then apply directly thereafter.
	if buf != nil {
		// The drain runs under docsMu: its lines are written after it.
		// Both paths are counted (bpCallbacks), so Close can stop and
		// join deliveries before it waits for the outboxes.
		buf.activate(
			func(update []byte) { s.deliverBackplane(state, update, s.logLimited) },
			func(update []byte) { s.deliverBackplane(state, update, s.logLater) })
	}

	s.docs[docName] = state
	registered = true
	return state, nil
}

// bufferedApply bridges a backplane subscription that is created before its
// docState's doc exists (subscribe-before-load): foreign updates arriving
// during the load are buffered, then activate replays them into the live
// apply function and switches to applying directly. It closes the
// load-before-subscribe gap where an update published while this instance
// was still loading would reach neither the not-yet-live subscription nor
// the already-read doc, permanently diverging the instance.
type bufferedApply struct {
	mu       sync.Mutex
	buffered [][]byte
	live     func([]byte)
}

// onUpdate is the subscription handler: buffer until activated, then apply
// live. The switch is atomic under mu, so every update is either buffered
// (drained later) or applied live, never both and never dropped.
func (b *bufferedApply) onUpdate(update []byte) {
	b.mu.Lock()
	if b.live == nil {
		b.buffered = append(b.buffered, append([]byte(nil), update...))
		b.mu.Unlock()
		return
	}
	live := b.live
	b.mu.Unlock()
	live(update)
}

// activate installs the live apply function and drains whatever buffered
// during the load. An update racing activate is either already buffered
// (drained here) or sees live set (applied directly); order between the two
// does not matter because Yjs integration re-drains its own pending queue,
// so at-least-once delivery is all convergence needs.
// drain applies the buffered updates (the caller holds docsMu).
func (b *bufferedApply) activate(live, drain func([]byte)) {
	b.mu.Lock()
	pending := b.buffered
	b.buffered = nil
	b.live = live
	b.mu.Unlock()
	for _, u := range pending {
		drain(u)
	}
}

// admitConn finds or creates the docState for docName and registers a
// new connection in it, enforcing the per-document cap — all under a
// single s.docsMu hold. Holding docsMu across the find/create AND the
// insert closes the split-room TOCTOU: releaseConn evicts a docState
// only under docsMu, so a connection can never be admitted onto a state
// that is being (or has just been) removed from the registry. Doing the
// lookup (acquireDoc) and the insert (addConn) as two separate critical
// sections left exactly that window open — between the lookup returning
// and addConn running, the last existing connection could evict the
// state, orphaning the new connection onto a doc no longer in s.docs and
// splitting the room onto divergent Docs that never converge.
//
// Returns the admitted conn with its docState. When the room is at its
// cap it returns ok=false (the caller closes the socket); the resolved
// cap is always >= 1 or negative (unlimited), so a fresh zero-conn
// docState is never rejected on its first connection, and the reject
// path therefore never orphans a state. Lock order docsMu -> connsMu
// (addConn takes connsMu) matches releaseConn's eviction and is not
// inverted anywhere.
func (s *Server) admitConn(ctx context.Context, docName string, ws *websocket.Conn) (c *conn, state *docState, ok bool, err error) {
	return s.admitDocument(ctx, docName, ws, nil, nil, "", false)
}

// acceptBounded is websocket.Accept with WriteTimeout on the writes it makes
// before the connection is handed over: the 101 (net/http writes it as the
// connection is hijacked, which then clears the deadline) or the error
// response a refused handshake gets, which can be large (it can quote the
// request's headers). Unbounded, a client that reads nothing would hold the
// handler there, and with it a connection slot, for as long as it liked. On a
// refusal the deadline is cleared again so a kept-alive connection is not cut
// later. A ResponseWriter that cannot set deadlines (a middleware's wrapper
// without Unwrap) leaves the writes unbounded, as before.
func (s *Server) acceptBounded(w, aw http.ResponseWriter, r *http.Request, transport string, opts *websocket.AcceptOptions) (*websocket.Conn, error) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(s.writeTimeout()))
	ws, err := websocket.Accept(aw, r, opts)
	if err != nil {
		_ = rc.SetWriteDeadline(time.Time{})
		// The error quotes the Origin header: only its kind is logged.
		s.logHandshake(transport, s.handshakeCause(r))
	}
	return ws, err
}

// refuseUpgradeWithBody answers an upgrade request that carries a body with
// 400 and reports true. A WebSocket handshake has none, and completing one
// would make net/http read the body first (it drains an unread body when the
// response goes out), which a client can stall indefinitely while the
// handler holds a connection slot. The response closes the connection, so
// net/http does not read the body after it either.
func refuseUpgradeWithBody(w http.ResponseWriter, r *http.Request) bool {
	if r.ContentLength == 0 && len(r.TransferEncoding) == 0 {
		return false
	}
	w.Header().Set("Connection", "close")
	http.Error(w, "websocket upgrade with a request body", http.StatusBadRequest)
	return true
}

// reserveConn takes a global connection slot (Options.MaxConns), or reports
// false when the server is at its cap. The serving paths take it before the
// WebSocket handshake completes, so a connection whose handshake completed
// holds its slot: taken after, a connection dialed later could take the last
// slot first and the earlier one was refused. A compare-and-swap keeps the
// count at or under the cap without a lock, so a reservation never waits on
// a document load holding docsMu.
func (s *Server) reserveConn() bool {
	lim := int64(s.maxConns())
	for {
		n := s.totalConns.Load()
		if lim > 0 && n >= lim {
			return false
		}
		if s.totalConns.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

func (s *Server) admitDocument(ctx context.Context, docName string, ws *websocket.Conn, raw net.Conn, session *hocuspocusSession, key string, reserved bool) (c *conn, state *docState, ok bool, err error) {
	// A document CloseDocument is closing is waited for, then loaded afresh.
	// A Hocuspocus session stops waiting when its socket closes: it holds
	// keys of its own, maybe on that very document, which only its read loop
	// releases, after the wait.
	var abort <-chan struct{}
	if session != nil {
		abort = session.transport.queue.done
	}
	for {
		if err := s.waitNotClosing(ctx, docName, false, abort); err != nil {
			return nil, nil, false, err
		}
		c, state, ok, err = s.admitDocumentOnce(ctx, docName, ws, raw, session, key, reserved)
		if !errors.Is(err, errDocClosing) {
			return c, state, ok, err
		}
	}
}

func (s *Server) admitDocumentOnce(ctx context.Context, docName string, ws *websocket.Conn, raw net.Conn, session *hocuspocusSession, key string, reserved bool) (c *conn, state *docState, ok bool, err error) {
	defer s.flushDeferredLogs() // after the unlock
	s.docsMu.Lock()
	defer s.docsMu.Unlock()
	// Global connection cap: refuse before creating or loading a room so a
	// rejected connection neither orphans a fresh docState nor forces a
	// Store load. serveWS reserved its slot before the handshake
	// (reserved); a caller that did not reserves it here and gives it back
	// unless the connection is admitted. A Hocuspocus key takes no slot:
	// its socket holds one.
	if session == nil && !reserved {
		if !s.reserveConn() {
			return nil, nil, false, errServerConnsFull
		}
		defer func() {
			if !ok {
				s.totalConns.Add(-1)
			}
		}()
	}
	// Shutdown refuses: before a load, so nothing is loaded for a refused
	// connection, and again after it, right before the insert.
	if s.refusing.Load() {
		return nil, nil, false, errShuttingDown
	}
	state, err = s.getOrCreateDocLocked(ctx, docName)
	if err != nil {
		return nil, nil, false, err
	}
	if s.refusing.Load() {
		// The caller lets state go (settle) outside docsMu.
		return nil, state, false, errShuttingDown
	}
	c = s.newConn(state, ws)
	// The transport is set before the connection is published (addConn): a
	// CloseDocument may close it from another goroutine at once.
	c.raw = raw
	if session != nil {
		c.session = session
		c.key = key
		c.route = syncpkg.EncodeRoute(key)
		c.queue = session.transport.queue
		c.handler.Hocuspocus = true
	}
	if !state.addConn(c, s.maxConnsPerDoc()) {
		return nil, state, false, nil
	}
	// A successful admission un-idles the document. Under docsMu (we hold it
	// across the whole admission), so the idle sweep can never observe a
	// stale idleSince alongside a live connection.
	state.idleSince = time.Time{}
	state.readOnlyLoad = false
	return c, state, true, nil
}

// releaseConn removes a connection from the docState's set, calls
// the sync handler's Disconnect (which tombstones controlled
// awareness clients), and — when the connection set hits zero —
// evicts the docState from the registry, optionally flushing to
// Store. Last, outside every lock, it waits for the connection's writer
// and closes its socket, so every released connection ends with its
// transport closed.
func (s *Server) releaseConn(ctx context.Context, state *docState, c *conn) {
	state.connsMu.Lock()
	delete(state.conns, c)
	remaining := len(state.conns)
	state.connsMu.Unlock()

	// Stop the queue now: its backlog is dropped and a waiting reply fails.
	// A cause chosen earlier (an overflow the writer is about to close with
	// 1013, say) is kept; its owner still closes.
	if c.session == nil {
		if c.queue != nil {
			c.queue.terminate(causeReleased)
		}
		defer c.finishTransport()
	}

	// Drop the global connection count. releaseConn runs exactly once per
	// admitted connection (serveWS defers it only past a successful
	// admission, and the white-box callers release only admitConn results
	// with ok==true), so this pairs one-to-one with the slot reserveConn
	// took for it and the count never drifts.
	if c.session == nil {
		s.totalConns.Add(-1)
	}

	tombstoned := c.handler.Disconnect()
	if len(tombstoned) > 0 {
		// Encode the tombstone once, then both fan it to remaining local
		// peers and (with a Backplane) propagate it to other instances, so a
		// clean disconnect removes the cursor promptly cluster-wide instead
		// of waiting up to AwarenessTimeout for each peer instance's sweep.
		//
		// Best-effort: presence ownership is per-connection with no refcount,
		// so a same-clientID reconnect that races this teardown can briefly
		// tombstone a still-live cursor cluster-wide; it re-converges within a
		// heartbeat. The bounded context keeps a wedged peer from stalling
		// this teardown (and OnDisconnect) over a best-effort tombstone.
		wire := state.awareness.Encode(tombstoned)
		state.broadcastAwarenessWire(wire)
		if s.opts.Backplane != nil {
			pctx, cancel := context.WithTimeout(context.Background(), backplanePresenceTimeout)
			c.publishBackplane(pctx, backplaneKindAwareness, wire)
			cancel()
		}
	}

	if remaining > 0 {
		return
	}
	s.settle(ctx, state)
}

// settle parks or evicts a document that has no connection left, as its
// last disconnect does: releaseConn calls it, and so does the close of the
// last server Document on it. A document still pinned, retained (server
// writes without a Store) or being closed by CloseDocument stays; a closing
// one wakes its closer instead.
func (s *Server) settle(ctx context.Context, state *docState) {
	// Evict atomically: under docsMu, confirm the registry still maps this
	// exact docState (identity, not just name) and it still has no
	// connections (rechecked under connsMu). In the window since we read
	// remaining==0, a concurrent admitConn (which holds docsMu across its
	// own insert) could have admitted a new connection onto this state —
	// deleting then would orphan a live document and split its clients
	// onto divergent Docs that never converge. The connsMu recheck is what
	// observes that insert and skips the delete. Lock order is always
	// docsMu -> connsMu (here, in admitConn, Stats and sweepIdle); never
	// take docsMu while holding connsMu.
	evicted := false
	parked := false
	var lruVictim *docState
	s.docsMu.Lock()
	if cur, ok := s.docs[state.name]; ok && cur == state {
		state.connsMu.Lock()
		switch {
		case len(state.conns) > 0 || state.pins > 0:
		case state.closing != nil:
			select {
			case state.closeWake <- struct{}{}:
			default:
			}
		case state.retain && s.opts.Store == nil && !s.closed:
		default:
			if s.opts.DocIdleTimeout > 0 && !s.closed {
				// Park instead of evicting: the document stays resident (and,
				// with a Backplane, keeps applying foreign updates) so a quick
				// reconnect reuses it. The idle sweep or the MaxIdleDocs bound
				// below performs the eventual eviction. Only the FIRST releaser
				// to observe the empty room stamps idleSince: a releaser delayed
				// across an admit/release cycle would otherwise restamp a
				// fresher park, extending the idle window and corrupting LRU
				// order (and re-running the park flush and LRU bound for a park
				// that already happened).
				if state.idleSince.IsZero() {
					state.idleSince = time.Now()
					parked = true
				}
			} else {
				s.retireLocked(state)
				evicted = true
			}
		}
		state.connsMu.Unlock()
	}
	if parked && s.opts.MaxIdleDocs > 0 {
		lruVictim = s.evictOldestIdleLocked(s.opts.MaxIdleDocs)
	}
	s.docsMu.Unlock()

	if parked {
		if s.opts.Store != nil {
			// Durability on going idle matches eviction: the log is compacted
			// now, so a crash while parked loses nothing, and the eventual
			// eviction has nothing left to write.
			if err := s.flushDoc(ctx, state.name); err != nil {
				s.logFlushFailed(state.name, "idle", err)
			}
		}
	}
	if lruVictim != nil {
		s.finishEviction(ctx, lruVictim)
	}

	if evicted {
		// Backplane unsubscribe + final flush, off docsMu (see finishEviction).
		// Only the evicting releaser gets here, so a re-acquired live doc is
		// never flushed out from under its connections.
		s.finishEviction(ctx, state)
	}
}

// addConn registers a connection in the docState's set, enforcing the
// per-document cap atomically under connsMu. It returns false without
// adding when the room is already at limit; a negative limit means
// unlimited. The connection's broadcast callback fan-outs to this set.
func (s *docState) addConn(c *conn, limit int) bool {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	if limit >= 0 && len(s.conns) >= limit {
		return false
	}
	s.conns[c] = struct{}{}
	return true
}

// snapshotConns returns a slice copy of current connections, safe
// for iteration after the lock releases.
func (s *docState) snapshotConns() []*conn {
	s.connsMu.RLock()
	defer s.connsMu.RUnlock()
	out := make([]*conn, 0, len(s.conns))
	for c := range s.conns {
		out = append(out, c)
	}
	return out
}

// conn is the per-WebSocket connection wrapper that owns the
// sync.Conn state machine and the connection's send queue, which its
// writer goroutine drains (see sendQueue).
type conn struct {
	server   *Server
	state    *docState
	ws       *websocket.Conn
	raw      net.Conn // the hijacked transport under ws; nil when unknown
	handler  *syncpkg.Conn
	queue    *sendQueue
	idForLog string

	// A Hocuspocus document shares its session's transport and queue.
	// route and session are immutable before this conn enters its room.
	session  *hocuspocusSession
	key      string // the Hocuspocus document key
	route    []byte
	sendMu   sync.Mutex
	ready    bool // gates broadcasts before admission and after per-key CLOSE
	accepted bool // OnConnect accepted; only the session read loop uses this

	// request is the connection's upgrade request (Change.Request), set
	// before the connection's hooks run; appCtx is what the application
	// attached to it (Change.Context).
	request *http.Request
	appCtx  attachedContext

	// opened is when OnConnect accepted the connection (logOpened); readErr
	// is the read that ended a y-websocket connection. Both are used only by
	// the goroutine that serves the connection.
	opened  time.Time
	readErr error
	// writeErr is the write that failed, set by the writer before it exits;
	// read only after releaseConn has joined it.
	writeErr error
}

var connIDCounter atomic.Uint64

// newConn builds a conn wired to the server and docState. The
// handler's Send and Broadcast callbacks reference back into the
// conn so the WS transport stays encapsulated.
func (s *Server) newConn(state *docState, ws *websocket.Conn) *conn {
	id := fmt.Sprintf("ws-%d", connIDCounter.Add(1))
	c := &conn{
		server:   s,
		state:    state,
		ws:       ws,
		queue:    newSendQueue(s.maxSendQueue(), s.maxSendQueueBytes(), s.writeTimeout()),
		idForLog: id,
	}
	h := syncpkg.New(state.doc, state.awareness, id)
	h.Send = c.reply
	h.Broadcast = c.broadcast
	h.OnApplied = c.applied
	h.DocName = state.name
	h.OnAuthenticate = s.opts.OnAuthenticate
	h.OnStateless = s.opts.OnStateless
	h.StatelessBroadcast = func(envelope []byte) { state.broadcastStateless(envelope) }
	h.OnDiscard = func(err error) {
		s.logAt(slog.LevelDebug, "update not applied", append(c.connAttrs(), errAttr(err))...)
	}
	c.handler = h
	return c
}

// reply is the sync handler's Send: it queues an envelope from the
// connection's own goroutine (the initial sync, and the replies HandleFrame
// makes) and returns once the writer has written it, or with the error that
// stopped the connection. The read loop therefore reads no further frame
// until its reply is out, as when it wrote the reply itself, and a client
// that floods requests without reading stalls only its own read loop.
func (c *conn) reply(envelope []byte) error {
	if c.queue.done == nil {
		return errConnClosing // no writer (a connection built in a white-box test)
	}
	result, err := c.queue.pushReply(c.routed(envelope))
	if err != nil {
		return err
	}
	return <-result
}

// enqueue queues fan-out to this connection and returns at once. When the
// connection has fallen behind its bound, the append stops its queue
// instead and the writer closes it with 1013; the overflow is counted once.
func (c *conn) enqueue(envelope []byte) {
	if c.session != nil {
		c.sendMu.Lock()
		defer c.sendMu.Unlock()
		if !c.ready {
			return
		}
	}
	if c.queue.pushFanout(c.routed(envelope)) && c.server != nil {
		c.server.slowClientsClosed.Add(1)
	}
}

// startWriter starts the goroutine that drains the connection's queue. Call
// it once, from the connection's serve goroutine, which later joins it in
// releaseConn.
func (c *conn) startWriter() {
	c.queue.done = make(chan struct{})
	go c.writeLoop()
}

// writeLoop writes the queued envelopes in order, each under WriteTimeout,
// until the queue stops. It then closes the socket when the terminal cause
// is its own to close (see closeCause); other causes are closed by whoever
// set them, or by releaseConn.
func (c *conn) writeLoop() {
	defer close(c.queue.done)
	timeout := c.writeTimeout()
	for {
		it, cause := c.queue.take()
		if cause != causeNone {
			c.closeForCause(cause, nil)
			return
		}
		err := writeMessage(c.ws, it.env, timeout)
		if it.result != nil {
			c.queue.replied()
		}
		if err != nil {
			c.writeErr = err // read after the writer is joined
			// The cause goes in before the reply's caller learns of the
			// error, so the read loop it wakes cannot choose its own close.
			c.queue.terminate(causeWriteFailed) // kept if another cause came first
		}
		if it.result != nil {
			it.result <- err // one slot, never full
		}
		if err != nil {
			c.closeForCause(c.queue.terminalCause(), err)
			return
		}
	}
}

// writeChunk is the largest frame writeMessage writes. The read loop
// answers a ping with a pong that needs the connection's frame lock, and
// coder/websocket gives up on the lock after 5 seconds and ends the read;
// a message written as one frame holds the lock for the whole message, so
// a large one to a slow client cut that client off whenever it pinged.
const writeChunk = 32 << 10

// writeMessage writes one binary message, a large one as a fragmented
// message of writeChunk frames, between which a pong can go out (RFC 6455
// allows control frames between fragments; every client reassembles
// them). It fails once a frame has made no progress for timeout: a client
// that takes a large message slowly but steadily is not cut, however long
// the whole message takes.
func writeMessage(ws *websocket.Conn, msg []byte, timeout time.Duration) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stall := time.AfterFunc(timeout, cancel)
	defer stall.Stop()
	if len(msg) <= writeChunk {
		return ws.Write(ctx, websocket.MessageBinary, msg)
	}
	w, err := ws.Writer(ctx, websocket.MessageBinary)
	if err != nil {
		return err
	}
	for len(msg) > 0 {
		n := min(len(msg), writeChunk)
		if _, err := w.Write(msg[:n]); err != nil {
			_ = w.Close()
			return err
		}
		stall.Reset(timeout)
		msg = msg[n:]
	}
	return w.Close()
}

// closeForCause sends the close the writer owns for cause. A write deadline
// has usually closed the transport already, so a client that does not read
// sees an abnormal close rather than the code. Every one of these causes is
// a client that fell behind or a write to it that failed, and the close
// frame is one more write to that client, so WriteTimeout bounds it too: a
// write deadline on the transport, which ends the close at once when the
// frame cannot go out. coder/websocket gives a close frame five seconds of
// its own, and a queue that filled or stalled before any write blocked (the
// writer had not yet taken its first envelope) left a client that reads
// nothing connected for those five seconds whatever WriteTimeout said. A
// client that takes the frame keeps the usual time to reply, and the whole
// close the server's limit.
// writeErr is the write error when the writer chose causeWriteFailed.
func (c *conn) closeForCause(cause closeCause, writeErr error) {
	if c.raw != nil {
		_ = c.raw.SetWriteDeadline(time.Now().Add(c.writeTimeout()))
	}
	c.logSlowClose(cause, writeErr)
	switch cause {
	case causeQueueFull:
		c.closeWS(websocket.StatusTryAgainLater, "send queue full")
	case causeQueueStalled:
		if c.server != nil {
			c.server.slowClientsClosed.Add(1) // only the writer sets this cause, and it exits after
		}
		c.closeWS(websocket.StatusTryAgainLater, "send queue stalled")
	case causeWriteFailed:
		c.closeWS(websocket.StatusPolicyViolation, "write timeout")
	}
}

// closeLimit is how long a close the server starts may take before the
// transport is cut under it.
func (c *conn) closeLimit() time.Duration {
	if c.server != nil {
		return c.server.closeLimit
	}
	return defaultCloseHandshakeLimit
}

// closeWS closes the socket with code and reason, cutting the transport if
// the close handshake takes longer than the server's limit.
func (c *conn) closeWS(code websocket.StatusCode, reason string) {
	closeWithin(c.ws, c.raw, c.closeLimit(), code, reason)
}

// closeFromServer closes the connection with code and reason, unless its
// queue has already chosen a terminal cause: then that cause's owner closes
// and this call only stops. It drops what is still queued; every reply the
// caller sent has been written already, because replies wait.
func (c *conn) closeFromServer(code websocket.StatusCode, reason string) {
	c.closeFromServerLogged(code, reason, nil)
}

// closeFromServerLogged is closeFromServer that first runs logf when this
// call closes: before the close handshake, which can take closeLimit.
func (c *conn) closeFromServerLogged(code websocket.StatusCode, reason string, logf func()) {
	if c.queue.terminate(causeServerClose) {
		// finishTransport waits for this close, even one a panicking logf
		// never reaches.
		defer close(c.queue.serverClose())
		if logf != nil {
			logf()
		}
		c.closeWS(code, reason)
	}
}

// finishTransport waits for the writer to exit and for a close the server
// started (closeFromServer, bounded by closeLimit), then closes the socket
// without a handshake when no one has closed it yet (an OnConnect panic, or
// a read error coder/websocket does not close on). Called by releaseConn,
// outside every lock.
//
// The wait for the server's close matters when another goroutine owns it
// (Shutdown, CloseDocument) and this one finished first, as a Hocuspocus
// session does when its key's load ends with the shutdown: a CloseNow
// before that goroutine's Close would take the socket from it, and the
// client would see the connection drop with no close code.
func (c *conn) finishTransport() {
	if c.queue != nil {
		if c.queue.done != nil {
			<-c.queue.done
		}
		if ch := c.queue.serverClose(); ch != nil {
			<-ch
		}
	}
	if c.ws != nil {
		_ = c.ws.CloseNow()
	}
}

// writeTimeout resolves the per-write deadline from the server options,
// falling back to defaultWriteTimeout.
func (c *conn) writeTimeout() time.Duration {
	if c.server != nil {
		return c.server.writeTimeout()
	}
	return defaultWriteTimeout
}

// writeTimeout resolves Options.WriteTimeout, falling back to
// defaultWriteTimeout.
func (s *Server) writeTimeout() time.Duration {
	if s.opts.WriteTimeout > 0 {
		return s.opts.WriteTimeout
	}
	return defaultWriteTimeout
}

// broadcast fans an envelope that is not a document update (awareness) to
// every connection on the same doc, the originator included. It only
// queues: no peer's socket is waited for, and a peer that has fallen
// behind is closed by its own writer. A document update goes through
// applied.
func (c *conn) broadcast(envelope []byte) {
	for _, peer := range c.state.snapshotConns() {
		peer.enqueue(envelope)
	}
	if c.server == nil {
		return
	}
	c.onBroadcast(envelope)
}

// applied is the sync handler's OnApplied: it sends on what an update
// this connection sent changed in the document (forwardApplied).
func (c *conn) applied(update []byte, a encoding.Applied) {
	if c.server == nil {
		// A connection built in a white-box test: fan-out only.
		for _, u := range a.Forward(update) {
			c.state.revision.Add(1)
			envelope := syncpkg.EncodeSyncUpdate(u)
			for _, peer := range c.state.snapshotConns() {
				peer.enqueue(envelope)
			}
		}
		return
	}
	// A Store error is logged where it happens; a connection has no one
	// to return it to.
	_ = c.server.forwardApplied(c.state, update, a, c.sender(), false, false)
}

// followUpSender is the sender of a follow-up's update (the format
// cleanup after an applied update): a change the server's own document
// made, whoever sent the update before it.
var followUpSender = changeSender{source: SourceServer}

// forwardApplied sends on what one applied update changed (a, from
// encoding.ApplyUpdateReporting or a server transaction): each update of
// it, in order, is queued to every connection of the document (the
// sender's included: V1 updates are idempotent) and then stored,
// published and reported (afterUpdate). Nothing is sent for an update
// the document already held: no queue, no publish, no hook, and the
// revision stays. raw is the update as received, nil for a transaction
// the server made itself.
//
// foreign is a Backplane message: what it changed goes to this
// instance's connections only (its origin stored, published and reported
// it). The follow-ups its commit ran here are this instance's own
// changes and go the whole way, as every follow-up does, reported with
// followUpSender; but not from here, the Backplane's delivery goroutine,
// which may hold the registry lock (a load draining its buffer) and must
// not publish into a queue another instance waits to drain: the
// document's outbox takes them (queueOwnChange).
//
// serverWrite is a write made on the server's side (Document, HTTP
// sync), whose caller is told whether it was stored. A server without a
// Store keeps the document resident once such a write changed it. With a
// Store, the Store is given the received bytes as given whenever they do
// not go on as given: the document held them or part of them, but the
// store of the write that brought them may still be running, or have
// failed.
//
// While the Store is behind (docState.storeFails), the whole document is
// stored besides the updates: by every server write, which returns the
// errors of all its stores, so a write repeated after ErrNotStored
// returns nil only when the Store holds all the document does; and by a
// connection's update at most once a second. Besides and not instead:
// the whole document does not bring a replay of the log a cut a known
// block made (the replay holds the item under the same IDs, uncut), only
// that block's own bytes do.
//
// A panic of one update's forwarding (a hook, the Store, the Backplane)
// does not keep the later ones back: they go out while it unwinds, and
// it goes on after the last. The Store's errors are returned joined,
// each already logged.
func (s *Server) forwardApplied(st *docState, raw []byte, a encoding.Applied, from changeSender, foreign, serverWrite bool) error {
	own := a.Own(raw)
	n := len(own) + len(a.FollowUps)
	ownTo, followTo := sendAll, sendAll
	// whole and asReceived are stores this apply needs besides its
	// updates' (extra): they run once the first of those is queued to
	// the connections.
	whole, asReceived := false, false
	switch {
	case foreign:
		ownTo, followTo = sendLocal, sendLater
	case s.opts.Store != nil:
		whole = st.behind() && (serverWrite || st.wholeDue(s))
		if serverWrite && raw != nil && !a.AsGiven {
			asReceived = true
			if !a.Released {
				// What changed is in the bytes; released content is not.
				ownTo = sendUnstored
			}
		}
	}
	var extra func() error
	if whole || asReceived {
		extra = func() error {
			var errs []error
			if asReceived {
				errs = append(errs, s.storeUpdate(st, append([]byte(nil), raw...)))
			}
			if whole {
				errs = append(errs, s.storeWholeState(st))
			}
			return errors.Join(errs...)
		}
	}
	if n == 0 {
		if extra != nil {
			return extra()
		}
		return nil
	}
	if serverWrite && s.opts.Store == nil {
		s.docsMu.Lock()
		st.retain = true
		s.docsMu.Unlock()
	}
	var errs []error
	drain(n, func(i int) {
		update, sender, to := []byte(nil), from, ownTo
		if i < len(own) {
			update = own[i]
		} else {
			update, sender, to = a.FollowUps[i-len(own)], followUpSender, followTo
		}
		var before func() error
		if i == 0 {
			before = extra
		}
		if err := s.sendOne(st, update, sender, to, before); err != nil {
			errs = append(errs, err)
		}
	})
	return errors.Join(errs...)
}

// behind reports whether the Store lacks something this copy holds: a
// StoreUpdate failed and the whole document was not stored since.
func (st *docState) behind() bool { return st.storeFails.Load() != st.storeWhole.Load() }

// storeWholeEvery is how often the updates of a document's connections
// try to store the whole document while its Store is behind.
const storeWholeEvery = time.Second

// wholeDue reports, to one caller per storeWholeEvery, that it is time to
// try storing the whole document again.
func (st *docState) wholeDue(s *Server) bool {
	now, last := s.monoNow(), st.lastWhole.Load()
	return (last == 0 || now-last >= int64(storeWholeEvery)) && st.lastWhole.CompareAndSwap(last, now)
}

// storeWholeState gives the Store the whole document as one update, the
// pending buffer included, and on success marks the copy no longer behind
// unless a store failed meanwhile. The count is read before the state:
// every update whose store had failed by then was applied before its
// store was tried, so the state holds it.
func (s *Server) storeWholeState(st *docState) error {
	fails := st.storeFails.Load()
	if err := s.storeRow(st, encoding.EncodeStateAsUpdateWithPending(st.doc)); err != nil {
		// A line of its own: the update that set it off logs its own.
		s.logLimited(evWholeNotStored, slog.LevelError, "document not stored whole", docAttr(st.name), errAttrDoc(st.name, err))
		return err
	}
	for {
		whole := st.storeWhole.Load()
		if whole >= fails || st.storeWhole.CompareAndSwap(whole, fails) {
			return nil
		}
	}
}

// maxOwnChanges bounds a document's outbox. A change refused by a full
// one is not stored, published or reported, as no follow-up was before
// 1.62.0; the outbox logs how many.
const maxOwnChanges = 1024

// queueOwnChange hands a change this copy made while applying a Backplane
// message to the document's outbox, whose goroutine stores, publishes and
// reports it (afterUpdate) in the order queued. It only appends: the
// caller may hold the registry lock.
func (s *Server) queueOwnChange(st *docState, update []byte) {
	st.outMu.Lock()
	defer st.outMu.Unlock()
	if len(st.outQueue) >= maxOwnChanges {
		st.outDropped++
		return
	}
	st.outQueue = append(st.outQueue, update)
	if !st.outRunning {
		st.outRunning = true
		s.outboxMu.Lock()
		s.outboxes++
		s.outboxMu.Unlock()
		go s.runOutbox(st)
	}
}

// outboxExited counts an outbox goroutine out and wakes a Close that
// waits for the last.
func (s *Server) outboxExited() {
	s.outboxMu.Lock()
	s.outboxes--
	if s.outboxes == 0 && s.outboxIdle != nil {
		close(s.outboxIdle)
		s.outboxIdle = nil
	}
	s.outboxMu.Unlock()
}

// waitOutboxes waits until no outbox goroutine runs, or ctx ends.
func (s *Server) waitOutboxes(ctx context.Context) error {
	for {
		s.outboxMu.Lock()
		if s.outboxes == 0 {
			s.outboxMu.Unlock()
			return nil
		}
		if s.outboxIdle == nil {
			s.outboxIdle = make(chan struct{})
		}
		idle := s.outboxIdle
		s.outboxMu.Unlock()
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// runOutbox empties the document's outbox and exits.
func (s *Server) runOutbox(st *docState) {
	defer s.outboxExited()
	for {
		st.outMu.Lock()
		if len(st.outQueue) == 0 {
			st.outRunning = false
			st.outMu.Unlock()
			return
		}
		update := st.outQueue[0]
		st.outQueue[0] = nil
		st.outQueue = st.outQueue[1:]
		dropped := st.outDropped
		st.outDropped = 0
		st.outMu.Unlock()
		if dropped > 0 {
			s.logLimited(evOwnChangeDropped, slog.LevelWarn, "own changes dropped", docAttr(st.name), slog.Int("dropped", dropped))
		}
		s.sendOwnChange(st, update)
	}
}

// sendOwnChange is afterUpdate for one change of the outbox. A panic of
// the Store, the Backplane or a hook has no connection to end and no
// caller to reach here, and would end the process: it is logged, and the
// outbox goes on.
//
// The copy that made the change may have been let go meanwhile, and
// another loaded in its place from a Store that did not hold the change
// yet. No instance's publish comes back to itself, so that copy would
// never get it: it is applied to it here, as a Backplane message is.
func (s *Server) sendOwnChange(st *docState, update []byte) {
	stored := false
	func() {
		done := false
		defer func() {
			if !done {
				s.logLimited(evOwnChangePanic, slog.LevelError, "panic sending on an own change", docAttr(st.name),
					slog.String("panic", cutText(fmt.Sprint(recover()), maxLoggedErr)))
			}
		}()
		stored = s.afterUpdate(st, update, followUpSender, true) == nil
		done = true
	}()
	// Looked up after the store: a copy registered by now read the Store
	// before or after the row landed, and applying it again changes
	// nothing; one that loads later reads it there.
	s.docsMu.Lock()
	cur := s.docs[st.name]
	s.docsMu.Unlock()
	if cur == nil || cur == st {
		return
	}
	if !stored && s.opts.Store != nil {
		// The Store refused it: the copy that now holds it is behind.
		cur.storeFails.Add(1)
	}
	s.applyBackplaneDoc(cur, update, s.logLimited)
}

// sendTo says how far sendOne takes an update.
type sendTo int

const (
	// sendAll: the connections, the Store, the Backplane, the hooks.
	sendAll sendTo = iota
	// sendUnstored: all but the Store, which was given the update's
	// content another way.
	sendUnstored
	// sendLocal: the connections only (a Backplane message).
	sendLocal
	// sendLater: the connections now, the rest from the document's
	// outbox (a follow-up of a Backplane message).
	sendLater
)

// drain calls fn(0) to fn(n-1) in order. A call that panics does not
// keep the later ones from running: each next one runs in a deferred
// call, so the panic keeps its stack and goes on after the last (the
// later of two, as Go lets a deferred call's panic replace the one that
// was unwinding).
func drain(n int, fn func(i int)) { drainFrom(0, n, fn) }

func drainFrom(i, n int, fn func(i int)) {
	if i >= n {
		return
	}
	defer drainFrom(i+1, n, fn)
	fn(i)
}

// sendOne sends one update the document took: it counts in the revision,
// is queued to the document's connections, and goes on to afterUpdate as
// far as to says, after before when there is one. It returns the Store's
// errors.
func (s *Server) sendOne(st *docState, update []byte, from changeSender, to sendTo, before func() error) error {
	// It may have changed only the pending buffer, which no commit reports.
	st.revision.Add(1)
	envelope := syncpkg.EncodeSyncUpdate(update)
	for _, peer := range st.snapshotConns() {
		peer.enqueue(envelope)
	}
	if to == sendLocal {
		return nil
	}
	// The envelope ends with the update: the Store, the Backplane and the
	// hooks are given that copy, which nothing reuses, not the caller's
	// buffer (a connection's frame).
	payload := envelope[len(envelope)-len(update):]
	if to == sendLater {
		s.queueOwnChange(st, payload)
		return nil
	}
	var err error
	if before != nil {
		// Should it panic, the update is with the connections and the
		// later ones still go out (drain); the rest of this one's way is
		// lost with it, as when the Store panics in afterUpdate.
		err = before()
	}
	return errors.Join(err, s.afterUpdate(st, payload, from, to != sendUnstored))
}

// broadcastAwarenessRemovals fans out tombstone envelopes for the
// given clientIDs to every connection on the document. Called both
// after Disconnect when a conn departs and from the periodic sweep
// (which has no originating conn); peers learn the clients are gone
// via a normal awareness frame carrying "null" state.
func (s *docState) broadcastAwarenessRemovals(ids []uint64) {
	if len(ids) == 0 {
		return
	}
	// Encode the now-removed entries (the underlying ClientState
	// retained the clock after RemoveState / SweepOutdated, so Encode
	// emits a proper "null" sentinel for each).
	s.broadcastAwarenessWire(s.awareness.Encode(ids))
}

// broadcastAwarenessWire fans a pre-encoded awareness wire update to every
// local connection. Split out so a caller that also publishes the same wire
// to the Backplane (see releaseConn) encodes it once.
func (s *docState) broadcastAwarenessWire(wire []byte) {
	envelope := syncpkg.EncodeAwareness(wire)
	for _, peer := range s.snapshotConns() {
		peer.enqueue(envelope)
	}
}

// Backplane payloads carry a one-byte kind prefix so document updates and
// presence updates share the per-document channel. All instances in a
// cluster must run a matching ygo version (already implied by the shared
// Store), so this framing need not be version-negotiated.
const (
	backplaneKindDoc       byte = 0 // a V1 document update
	backplaneKindAwareness byte = 1 // an awareness (presence) wire update
)

// backplanePresenceTimeout bounds a presence publish over the Backplane.
// Presence is best-effort and lossy (a dropped update self-heals on the next
// heartbeat), so unlike a document update it must NOT block the read loop or
// connection teardown on a wedged peer: it fails fast after this deadline.
const backplanePresenceTimeout = 5 * time.Second

// backplaneOrigin tags awareness applied from the backplane, distinguishing
// it from a local connection's origin in Awareness callbacks.
type backplaneOriginT struct{}

var backplaneOrigin = backplaneOriginT{}

// applyBackplaneMessage dispatches a payload received from another instance
// over the Backplane by its kind prefix. It runs on a backplane-owned
// goroutine.
func (s *Server) applyBackplaneMessage(state *docState, msg []byte, logf logFunc) {
	if len(msg) == 0 {
		return
	}
	kind, payload := msg[0], msg[1:]
	switch kind {
	case backplaneKindDoc:
		s.applyBackplaneDoc(state, payload, logf)
	case backplaneKindAwareness:
		s.applyBackplaneAwareness(state, payload, logf)
	default:
		logf(evBackplaneKind, slog.LevelWarn, "backplane message of unknown kind", docAttr(state.name), slog.Int("kind", int(kind)))
	}
}

// applyBackplaneDoc applies a foreign document update to this server's
// in-memory copy and sends what it changed here on to the document's local
// connections: nothing when this copy already held it (a message delivered
// twice). It deliberately does NOT persist (the originating instance already
// did, to the shared Store), does NOT fire OnChange (that fires once, on the
// instance whose client made the edit), and does NOT re-publish (which would
// echo back into the cluster). A follow-up its commit ran here (the format
// cleanup, which a copy runs only for the texts it knows as texts, so the
// origin may not have made it) is this instance's own change: stored,
// published and reported like any (forwardApplied). state.doc's own locking
// makes the apply safe against concurrent client edits, and the fan-out
// reuses the ordinary per-conn write path.
func (s *Server) applyBackplaneDoc(state *docState, update []byte, logf logFunc) {
	applied, rethrow, err := encoding.ApplyUpdateReporting(state.doc, update, nil)
	if err != nil {
		logf(evBackplaneApply, slog.LevelWarn, "backplane update not applied", docAttr(state.name), errAttrDoc(state.name, err))
		rethrow()
		return
	}
	// A panicking callback of the commit goes on after the local
	// connections have the update.
	defer rethrow()
	_ = s.forwardApplied(state, update, applied, changeSender{}, true, false)
}

// applyBackplaneAwareness applies a foreign presence update to this
// document's Awareness and re-broadcasts the accepted entries to local
// connections, so a client sees the cursors of peers on other instances.
// It re-encodes the accepted set (like the local handler) rather than
// relaying the raw payload. It does NOT re-publish (no echo). A foreign entry
// stays alive on this instance as long as the owning client's heartbeats
// keep propagating; if they stop, this instance's own sweep evicts it, and a
// clean disconnect propagates an explicit tombstone (see releaseConn).
//
// Relayed presence is admitted via ApplyForeign, so the per-room presence cap
// is partitioned by origin (MaxForeignAwarenessClients): foreign presence may
// occupy at most that many slots, and the remainder of MaxAwarenessClients is
// reserved for local clients. As long as that reservation is non-zero (the
// default), a sustained presence flood arriving over the Backplane therefore
// cannot deny a new local client its presence slot.
func (s *Server) applyBackplaneAwareness(state *docState, awUpdate []byte, logf logFunc) {
	summary, err := state.awareness.ApplyForeign(awUpdate, backplaneOrigin)
	if err != nil {
		logf(evBackplanePresence, slog.LevelWarn, "backplane presence not applied", docAttr(state.name), errAttrDoc(state.name, err))
		return
	}
	accepted := make([]uint64, 0, len(summary.Added)+len(summary.Updated)+len(summary.Removed))
	accepted = append(accepted, summary.Added...)
	accepted = append(accepted, summary.Updated...)
	accepted = append(accepted, summary.Removed...)
	if len(accepted) == 0 {
		return
	}
	envelope := syncpkg.EncodeAwareness(state.awareness.Encode(accepted))
	for _, peer := range state.snapshotConns() {
		peer.enqueue(envelope)
	}
}

// onBroadcast handles a broadcast envelope after it has been fanned to
// local connections: a presence update is published to the Backplane (if
// configured) so other instances converge. A document update does not come
// this way (applied); a read-only connection's never leaves the handler.
func (c *conn) onBroadcast(envelope []byte) {
	if c.server.opts.Backplane == nil {
		return
	}
	frame, _, err := syncpkg.DecodeEnvelope(envelope)
	if err != nil {
		return
	}
	if frame.Type == syncpkg.MessageAwareness && len(frame.Payload) > 0 {
		// A presence update. Relayed to other instances but never persisted
		// or surfaced via OnChange (presence is ephemeral, not document state).
		// A bounded deadline keeps a wedged peer from stalling this client's
		// read loop over best-effort presence; a dropped update self-heals on
		// the next heartbeat.
		ctx, cancel := context.WithTimeout(context.Background(), backplanePresenceTimeout)
		c.publishBackplane(ctx, backplaneKindAwareness, frame.Payload)
		cancel()
	}
}

// afterUpdate does what follows an update the document took once it is
// queued to the document's connections (sendOne): it stores the update
// (storeUpdate), publishes it on the Backplane so other instances
// converge, then calls OnChange, after the publish so a panicking OnChange
// cannot stop it, and OnChangeFrom with the update's sender. It returns
// the Store's error, which is also logged. Without store the Store is
// left out (sendUnstored).
func (s *Server) afterUpdate(st *docState, payload []byte, from changeSender, store bool) error {
	var storeErr error
	if store && s.opts.Store != nil {
		// Still notify OnChange below when it fails — the document did
		// change in memory and on peers.
		storeErr = s.storeUpdate(st, payload)
	}
	if s.opts.Backplane != nil {
		// Fan this locally-applied update out to the other instances. A
		// failure is logged, not fatal to THIS instance: the update is
		// already applied, broadcast to local clients, and (if configured)
		// persisted. But a dropped publish is a dropped causal dependency
		// on a peer, not a single lost delta: a peer that misses it
		// silently parks every later edit from that client until the
		// document reloads from the shared Store (which only happens on
		// eviction), so a backplane with at-most-once delivery trades this
		// away by design.
		s.publishBackplane(context.Background(), st, backplaneKindDoc, payload)
	}
	if s.opts.OnChange != nil {
		s.opts.OnChange(st.name, payload)
	}
	if s.opts.OnChangeFrom != nil {
		s.opts.OnChangeFrom(from.change(st, payload))
	}
	return storeErr
}

// storeUpdate gives the Store one update of the document (storeRow) and
// logs a failure.
func (s *Server) storeUpdate(st *docState, payload []byte) error {
	err := s.storeRow(st, payload)
	if err != nil {
		// A failed persist must not be invisible.
		s.logLimited(evNotStored, slog.LevelError, "update not stored", docAttr(st.name), errAttrDoc(st.name, err))
	}
	return err
}

// storeRow gives the Store one row of the document. Only a successful
// store marks the version dirty and counts towards FlushEvery; a failed
// one is returned, for the caller to log, and leaves the copy behind
// (docState.storeFails).
func (s *Server) storeRow(st *docState, payload []byte) error {
	if err := s.opts.Store.StoreUpdate(context.Background(), st.name, payload); err != nil {
		// It must not mark the document dirty: auto-versioning would
		// then capture in-memory state that was never durably stored.
		st.storeFails.Add(1)
		return err
	}
	s.markVersionDirty(st.name)
	if every := s.opts.FlushEvery; every > 0 {
		interval := int64(every)
		if k := st.flushFailStreak.Load(); k > 0 {
			if k > 5 {
				k = 5
			}
			interval <<= k
		}
		if n := st.persistsSinceFlush.Add(1); n%interval == 0 {
			// Amortized compaction: one synchronous Flush per interval,
			// on the goroutine that crossed the threshold. A failure is
			// logged, not fatal - the incremental log is intact - and
			// backs the interval off geometrically (see flushFailStreak)
			// so a persistently failing store is not re-merged and
			// re-logged every N updates forever.
			switch err := s.opts.Store.Flush(context.Background(), st.name); {
			case err == nil:
				st.flushFailStreak.Store(0)
			case errors.Is(err, persist.ErrIncompleteLog):
				// Not a store failure: a concurrently-arriving update's
				// dependency has not been stored yet (applied-then-
				// persisted ordering makes this window normal). The gap
				// heals within moments; retry at the next threshold
				// without logging or backing off.
			default:
				st.flushFailStreak.Add(1)
				s.logLimited(evAutoFlush, slog.LevelError, "auto-flush failed", docAttr(st.name), errAttrDoc(st.name, err))
			}
		}
	}
	return nil
}

// publishBackplane publishes a kind-tagged payload to the Backplane, logging
// (not failing) on error. The caller has already applied and broadcast the
// change locally. ctx bounds the publish: document updates pass a background
// context (a dropped delta would diverge a peer, so the no-drop backpressure
// is intentional), while presence updates pass a deadline-bounded context so
// a wedged peer cannot stall the read loop or teardown over best-effort data.
func (s *Server) publishBackplane(ctx context.Context, st *docState, kind byte, payload []byte) {
	msg := make([]byte, 0, len(payload)+1)
	msg = append(msg, kind)
	msg = append(msg, payload...)
	if err := s.opts.Backplane.Publish(ctx, st.name, msg); err != nil {
		s.logLimited(evPublish, slog.LevelWarn, "backplane publish failed", docAttr(st.name), slog.Int("kind", int(kind)), errAttrDoc(st.name, err))
	}
}

func (c *conn) publishBackplane(ctx context.Context, kind byte, payload []byte) {
	c.server.publishBackplane(ctx, c.state, kind, payload)
}

// closeReason fits s into a WebSocket close frame, whose reason may be at
// most 123 bytes (RFC 6455 5.5: a control frame carries 125, two of them the
// code). A longer reason makes Close fail, and the connection then drops
// without a close frame, so the peer sees EOF instead of the code. The cut
// falls on a character boundary.
func closeReason(s string) string {
	const maxReason = 123
	s = utf16.ValidString(s) // a close reason is UTF-8 text (RFC 6455 7.4)
	if len(s) <= maxReason {
		return s
	}
	cut := maxReason
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// readLoop runs the per-connection message-receive loop until the
// underlying WS closes or a fatal protocol error surfaces. The
// caller (serveWS) is responsible for cleanup via the deferred
// releaseConn.
func (c *conn) readLoop(ctx context.Context) {
	first := true
	for {
		_, raw, err := c.ws.Read(ctx)
		if err != nil {
			c.readErr = err
			return
		}
		frame, tail, err := syncpkg.DecodeEnvelope(raw)
		if first && (err != nil || (frame.Type != syncpkg.MessageSync && frame.Type != syncpkg.MessageAwareness)) && looksLikeHocuspocus(raw) {
			c.closeHocuspocusClient()
			return
		}
		wasFirst := first
		first = false
		if err != nil {
			// Malformed frame — close with a protocol-error reason.
			c.closeFromServerLogged(websocket.StatusProtocolError,
				closeReason(fmt.Sprintf("decode envelope: %v", err)), func() { c.logFrameClose(err) })
			return
		}
		if err := c.handler.HandleFrame(frame); err != nil {
			// A provider with a one-byte document name starts its Auth
			// with 0x01, which can decode as an awareness frame that then
			// fails to apply, with bytes left after it. A y-websocket
			// message is one envelope and leaves none.
			if wasFirst && len(tail) > 0 && looksLikeHocuspocus(raw) {
				c.closeHocuspocusClient()
				return
			}
			// Application-layer errors (apply failure, encode
			// failure) close the connection — the doc state is
			// preserved for the next reconnect. A reply that failed
			// because the queue stopped leaves the close to the
			// queue's cause (closeFromServer does not override it).
			c.closeFromServerLogged(websocket.StatusInternalError,
				closeReason(fmt.Sprintf("handle frame: %v", err)), func() { c.logFrameClose(err) })
			return
		}
		// Hocuspocus auth: the handler sets AuthFailed when it has
		// sent AuthPermissionDenied + Close envelopes (written by now:
		// replies wait); the transport tears down with the reserved
		// 4401 code so Hocuspocus clients see "unauthorized" rather
		// than a generic disconnect.
		if c.handler.AuthFailed {
			c.server.logUnauthorized(transportWS, c.state.name, slog.String("conn", c.idForLog))
			c.closeFromServer(syncpkg.CloseStatusUnauthorized, "unauthorized")
			return
		}
	}
}

// ErrServerClosed is returned by the server's document API (OpenDocument,
// Apply, ApplyUpdate, CloseDocument) after Close.
var ErrServerClosed = errors.New("server: closed")
