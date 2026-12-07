package sync

import (
	"errors"
	"fmt"
	"sync"

	"github.com/Deln0r/ygo/internal/awareness"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
)

// Sender writes one outer-envelope frame back to a single
// connection. The transport layer implements this — the WebSocket
// server queues it for the connection's writer and returns once it is
// written; for in-memory tests it appends to a slice.
type Sender func(envelope []byte) error

// Broadcaster fans one outer-envelope frame to every connection on
// the same doc, including the originator. Per port-note gotcha 6,
// V1 updates are idempotent so skip-self is unnecessary at the
// network layer. The transport layer implements this against a
// per-doc connection set. Applied document updates go through
// Conn.OnApplied when it is set.
type Broadcaster func(envelope []byte)

// AuthHandler is the optional server-side callback invoked when a
// Conn receives a MessageAuth token from the client. Returns nil
// to accept (server replies with EncodeAuthAuthenticated; sync
// proceeds normally), or an error to deny (server replies with
// EncodeAuthPermissionDenied(error.Error()), then EncodeClose,
// and the transport tears down the connection with WS close code
// 4401). The DocName is the docName the WS was bound to at
// upgrade time; AuthHandler may use it for per-document
// authorization.
type AuthHandler func(docName, token string) error

// StatelessHandler is the optional callback invoked when a Conn
// receives a MessageStateless or MessageBroadcastStateless
// envelope. The broadcast variant additionally triggers a
// broadcast of the same envelope to other conns on the doc.
//
// The handler runs synchronously on the read loop's goroutine —
// long-running work should be dispatched elsewhere.
type StatelessHandler func(docName, payload string)

// Conn is the per-connection sync state machine. It owns no
// transport — Send and Broadcast are caller-supplied. The package
// tests exercise it with in-memory channels; the server/ package
// wires it to coder/websocket.
//
// Conn is safe for sequential use from a single read goroutine.
// HandleFrame must not be called concurrently with itself on the
// same Conn; the transport's read loop serializes naturally.
// Send and Broadcast may be called from other goroutines (e.g. an
// awareness OnChange callback running on a different conn's read
// goroutine).
type Conn struct {
	// Doc is the document this connection edits. All Sync messages
	// route here. Multiple Conns sharing the same Doc form one
	// collaborative session.
	Doc *doc.Doc

	// Awareness is the presence layer multiplexed on the same WS.
	// Multiple Conns share one *Awareness per doc.
	Awareness *awareness.Awareness

	// ID identifies this connection in diagnostics and as the
	// origin tag passed to awareness.Apply. The transport layer
	// generates this (typically a random string or remote addr).
	ID string

	// DocName is the docName this connection was bound to at
	// upgrade time. Forwarded to AuthHandler / StatelessHandler.
	DocName string

	// Send writes one envelope to this connection only.
	Send Sender

	// Broadcast writes one envelope to every connection on this
	// doc, including self.
	Broadcast Broadcaster

	// OnAuthenticate, OnStateless are optional Hocuspocus-extension
	// hooks. nil = the corresponding message types are silently
	// dropped (matches the bare y-websocket subset).
	OnAuthenticate AuthHandler
	OnStateless    StatelessHandler

	// OnDiscard, when set, learns of an update a Hocuspocus connection
	// acknowledges without applying it (it failed to apply), for a log.
	OnDiscard func(err error)

	// OnApplied, when set, is given each document update this connection
	// applied, as received, with what the apply reported, in place of
	// Broadcast: the transport sends on what the update changed
	// (encoding.Applied), which is nothing for an update the document
	// already held. nil broadcasts Applied.Forward as SyncUpdates.
	OnApplied func(update []byte, applied encoding.Applied)

	// ReadOnly, when true, makes this connection reject inbound
	// document mutations (SyncStep2 / SyncUpdate): they are neither
	// applied to the Doc nor broadcast to peers. The connection still
	// receives updates and may still publish awareness (presence), so a
	// viewer sees edits and shows a cursor but cannot write to the
	// shared document. The transport sets this before the read loop
	// starts; it is read only on the connection's own read goroutine.
	ReadOnly bool

	// Hocuspocus makes the connection answer as a Hocuspocus server:
	// a client SyncStep1 gets SyncStep1 then SyncStep2, every client
	// SyncStep2 and Update gets a SyncStatus, QueryAwareness and Ping
	// get no reply, and Auth and CLOSE are left to the session that
	// owns the socket (server.go). Frames reach the handler with their
	// routing key already removed, and the transport adds it back.
	Hocuspocus bool

	// StatelessBroadcast sends a Stateless envelope to every Hocuspocus
	// connection of the document. A client BroadcastStateless is relayed
	// through it as Stateless, as Hocuspocus servers 2 and 3 do; nil
	// relays nothing. y-websocket clients have no stateless messages.
	StatelessBroadcast Broadcaster

	// AuthFailed reports whether this conn was rejected by the
	// AuthHandler. The transport layer should check after each
	// HandleFrame call and tear down the WS with code 4401 when
	// true. The conn does not close itself — that's the transport's
	// job (the WS-close call needs access to the websocket.Conn).
	AuthFailed bool

	// controlledClients tracks the awareness clientIDs this
	// connection has authoritatively introduced. On disconnect
	// the transport iterates these and calls Awareness.RemoveState
	// so other peers learn the presence is gone.
	muClients         sync.Mutex
	controlledClients map[uint64]struct{}
}

// New returns a Conn ready to handle frames. The transport must set
// Send and Broadcast before any HandleFrame / SendInitialSync call;
// New does not check because the transport may wire those after
// fully constructing the Conn (typical pattern: build Conn, register
// in the broadcaster registry, then start the read loop).
func New(d *doc.Doc, aw *awareness.Awareness, id string) *Conn {
	return &Conn{
		Doc:               d,
		Awareness:         aw,
		ID:                id,
		controlledClients: map[uint64]struct{}{},
	}
}

// SendInitialSync emits the server-side opening of the sync
// handshake: a SyncStep1 carrying the current local state vector,
// followed by an Awareness frame carrying the current full
// awareness snapshot (the implicit response to a future
// QueryAwareness).
//
// Per port-note state machine §1.5, the server opens by sending
// SyncStep1 immediately on connect. Clients open with their own
// SyncStep1 in parallel; the two cross on the wire and both peers
// reply with SyncStep2.
//
// The awareness send is technically optional under the bare
// y-websocket protocol (clients learn about peers via the broadcast
// stream as they update). We send it eagerly so a fresh client
// gets a complete snapshot without waiting for the next change.
func (c *Conn) SendInitialSync() error {
	rtxn := c.Doc.ReadTxn()
	sv := encoding.EncodeStateVector(rtxn.Store().GetStateVector(), nil)
	rtxn.Close()
	if err := c.Send(EncodeSyncStep1(sv)); err != nil {
		return fmt.Errorf("send initial SyncStep1: %w", err)
	}
	// Every client with a state, in the order the states appeared, as a
	// y-protocols server sends its snapshot (ranging over the States map
	// changed the bytes from one connection to the next); nothing when
	// there is none. The first byte of an awareness update is its entry
	// count as a varuint, zero only when it has no entries.
	if snap := c.Awareness.EncodeLive(); len(snap) > 0 && snap[0] != 0 {
		if err := c.Send(EncodeAwareness(snap)); err != nil {
			return fmt.Errorf("send initial awareness snapshot: %w", err)
		}
	}
	return nil
}

// HandleFrame routes one decoded envelope through the state machine
// per docs/yrs-port-notes/protocol-sync.md. Returns an error only
// for genuine protocol violations (malformed payload bytes);
// unknown message types are silently ignored to preserve forward
// compatibility with Hocuspocus extensions.
func (c *Conn) HandleFrame(frame *Frame) error {
	switch frame.Type {
	case MessageSync, MessageSyncReply:
		return c.handleSync(frame)
	case MessageAwareness:
		return c.handleAwareness(frame)
	case MessageQueryAwareness:
		if c.Hocuspocus {
			// No Hocuspocus server answers it over a WebSocket.
			return nil
		}
		return c.handleQueryAwareness()
	case MessagePing:
		if c.Hocuspocus {
			// A Hocuspocus server never sends 0x0a.
			return nil
		}
		return c.Send(EncodePong())
	case MessagePong:
		// Server doesn't send pings yet; an inbound Pong is a no-op.
		return nil
	case MessageAuth:
		if c.Hocuspocus {
			// The session answered this key's Auth before the key was
			// established; a later one is ignored, as servers 2 and 3 do.
			return nil
		}
		return c.handleAuth(frame)
	case MessageStateless:
		if c.OnStateless != nil {
			c.OnStateless(c.DocName, string(frame.Payload))
		}
		return nil
	case MessageBroadcastStateless:
		// Relayed as Stateless to the document's Hocuspocus
		// connections, as Hocuspocus servers 2 and 3 do. No client
		// handles type 6, so it is never sent.
		if c.OnStateless != nil {
			c.OnStateless(c.DocName, string(frame.Payload))
		}
		if c.StatelessBroadcast != nil {
			c.StatelessBroadcast(EncodeStateless(string(frame.Payload)))
		}
		return nil
	case MessageClose:
		// Client-initiated close announcement. We don't act on
		// the reason here; the transport's read loop will see
		// the WS close shortly. Return nil — the message is
		// informational.
		return nil
	case MessageSyncStatus:
		// Informational ack — clients flip a "ready" UI flag on
		// receipt. Server-side we don't need to do anything.
		return nil
	default:
		// Unknown message type — silently drop for forward-
		// compatibility with future Hocuspocus extensions.
		return nil
	}
}

func (c *Conn) handleAuth(frame *Frame) error {
	// Only the AuthToken sub-type carries data we act on (it's the
	// client's "here is my credential" handshake). The other two
	// sub-types are server→client responses; a server receiving
	// them is unusual and we ignore.
	if frame.AuthSub != AuthToken {
		return nil
	}
	token := string(frame.Payload)
	if c.OnAuthenticate == nil {
		// No auth configured — accept silently. Sending
		// Authenticated lets Hocuspocus clients flip their
		// internal flag even when the server doesn't care.
		return c.Send(EncodeAuthAuthenticated(c.scope()))
	}
	if err := c.OnAuthenticate(c.DocName, token); err != nil {
		// Reject — send PermissionDenied + Close. Mark the conn
		// failed so the transport tears down the WS with code
		// 4401.
		_ = c.Send(EncodeAuthPermissionDenied(err.Error()))
		_ = c.Send(EncodeClose("permission denied: " + err.Error()))
		c.AuthFailed = true
		return nil
	}
	return c.Send(EncodeAuthAuthenticated(c.scope()))
}

// scope is the Authenticated scope Hocuspocus sends for this connection.
func (c *Conn) scope() string {
	if c.ReadOnly {
		return ScopeReadOnly
	}
	return ScopeReadWrite
}

func (c *Conn) handleSync(frame *Frame) error {
	switch frame.SyncSub {
	case SyncStep1:
		// Peer wants our diff against their state vector. Reply
		// with SyncStep2 carrying everything they're missing.
		remoteSV, _, err := encoding.DecodeStateVector(frame.Payload)
		if err != nil {
			return fmt.Errorf("decode SyncStep1 SV: %w", err)
		}
		rtxn := c.Doc.ReadTxn()
		// The pending buffer too, as y-protocols writeSyncStep2 sends
		// what encodeStateAsUpdate writes.
		diff := encoding.EncodeDiffWithPending(c.Doc, rtxn, remoteSV)
		sv := encoding.EncodeStateVector(rtxn.Store().GetStateVector(), nil)
		rtxn.Close()
		if c.Hocuspocus {
			// A Hocuspocus server never opens with SyncStep1: it sends
			// its own in reply, before the SyncStep2, and the client's
			// SyncStep2 reply to it is what clears the provider's first
			// unsynced change.
			if err := c.Send(EncodeSyncStep1(sv)); err != nil {
				return err
			}
		}
		return c.Send(EncodeSyncStep2(diff))

	case SyncStep2, SyncUpdate:
		if c.Hocuspocus {
			return c.handleHocuspocusContent(frame)
		}
		// Peer is delivering content. A read-only connection may not
		// mutate the shared document: drop the update entirely (no
		// apply, no broadcast) so it reaches neither the Doc nor peers.
		// The client still receives others' updates and its awareness
		// still flows; only its document writes are refused.
		if c.ReadOnly {
			return nil
		}
		// Apply (which queues missing deps in encoding.Pending) and
		// send on what it changed, as SyncUpdates to all peers including
		// self: nothing when the document already held the update (a
		// connecting client's SyncStep2 carries its whole delete set).
		// Self-echo is safe because V1 updates are idempotent — see
		// port-note gotcha 6.
		// A panicking callback of the commit goes on after the forward:
		// the update is applied, so peers and persistence get it.
		applied, rethrow, err := encoding.ApplyUpdateReporting(c.Doc, frame.Payload, nil)
		if err != nil {
			rethrow()
			return fmt.Errorf("apply Sync%s update: %w", subTypeName(frame.SyncSub), err)
		}
		defer rethrow()
		c.forward(frame.Payload, applied)
		return nil

	default:
		return fmt.Errorf("%w: %d", ErrUnknownSyncSubType, frame.SyncSub)
	}
}

// forward sends on what an applied update changed: through OnApplied, or
// as one SyncUpdate broadcast (whatever the inbound sub-type: receivers
// treat them alike) per update of Applied.Forward.
func (c *Conn) forward(update []byte, applied encoding.Applied) {
	if c.OnApplied != nil {
		c.OnApplied(update, applied)
		return
	}
	for _, u := range applied.Forward(update) {
		c.Broadcast(EncodeSyncUpdate(u))
	}
}

// handleHocuspocusContent is SyncStep2 and Update on a Hocuspocus
// connection: apply, reply SyncStatus 1, send on what it changed, as
// Hocuspocus server 4 orders them (it broadcasts the document's update
// event, which an update that changed nothing does not raise). A read-only connection gets SyncStatus 0, or 1 for a
// SyncStep2 that adds nothing. An update that fails to apply gets
// SyncStatus 1 and is not broadcast: y-protocols logs and carries on,
// and on a shared socket an error would cut every document.
func (c *Conn) handleHocuspocusContent(frame *Frame) error {
	if c.ReadOnly {
		ok := false
		if frame.SyncSub == SyncStep2 {
			ok, _ = encoding.UpdateAddsNothing(c.Doc, frame.Payload)
		}
		return c.Send(EncodeSyncStatus(ok))
	}
	applied, rethrow, err := encoding.ApplyUpdateReporting(c.Doc, frame.Payload, nil)
	if err != nil {
		rethrow()
		if c.OnDiscard != nil {
			c.OnDiscard(err)
		}
		return c.Send(EncodeSyncStatus(true))
	}
	defer rethrow()
	err = c.Send(EncodeSyncStatus(true))
	// The update is already applied. Even if its acknowledgement fails,
	// peers and persistence must receive it before this connection leaves.
	c.forward(frame.Payload, applied)
	return err
}

func (c *Conn) handleAwareness(frame *Frame) error {
	summary, err := c.Awareness.Apply(frame.Payload, c.ID)
	if err != nil {
		return fmt.Errorf("apply awareness: %w", err)
	}

	// Track ownership for cleanup on disconnect: every clientID
	// this connection has authoritatively introduced or updated is
	// recorded; on disconnect we tombstone them so peers learn the
	// presence is gone. Removed entries from the same connection
	// drop out of the controlled set immediately.
	c.muClients.Lock()
	for _, id := range summary.Added {
		c.controlledClients[id] = struct{}{}
	}
	for _, id := range summary.Updated {
		c.controlledClients[id] = struct{}{}
	}
	for _, id := range summary.Removed {
		delete(c.controlledClients, id)
	}
	c.muClients.Unlock()

	// Broadcast only the entries this server actually accepted, re-
	// encoded from current state — NOT the raw inbound payload. This
	// is what makes the per-room client cap effective: an entry the
	// cap dropped never enters our map, so Encode omits it and the
	// flood does not propagate to peers (which run cap-less vanilla
	// y-protocols). It also stops stale/duplicate entries the LWW
	// check rejected from being relayed. An empty summary (nothing
	// accepted) broadcasts nothing. Including self is harmless — the
	// receiver checks clock and drops stale/equal entries.
	accepted := make([]uint64, 0, len(summary.Added)+len(summary.Updated)+len(summary.Removed))
	accepted = append(accepted, summary.Added...)
	accepted = append(accepted, summary.Updated...)
	accepted = append(accepted, summary.Removed...)
	if len(accepted) > 0 {
		c.Broadcast(EncodeAwareness(c.Awareness.Encode(accepted)))
	}
	return nil
}

func (c *Conn) handleQueryAwareness() error {
	// Reply with the full current snapshot: every client with a state,
	// in the order the states appeared. With none, an update with no
	// entries (an empty ID list would make Encode send the tombstones).
	return c.Send(EncodeAwareness(c.Awareness.EncodeLive()))
}

// ControlledClients returns a snapshot of the awareness clientIDs
// this connection has authoritatively touched. The transport calls
// this on disconnect to tombstone them on behalf of departing
// clients.
//
// Returned slice is sorted ascending for deterministic disconnect
// behaviour in tests.
func (c *Conn) ControlledClients() []uint64 {
	c.muClients.Lock()
	defer c.muClients.Unlock()
	out := make([]uint64, 0, len(c.controlledClients))
	for id := range c.controlledClients {
		out = append(out, id)
	}
	// Inline insertion-sort — tiny, no closure-alloc.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// Disconnect tombstones every controlled awareness clientID. The
// transport calls this when the WS closes. After Disconnect the
// Conn's Send / Broadcast functions MUST NOT be called by the
// caller — the underlying WS is dead.
//
// Returns the IDs that were tombstoned, for diagnostic logging.
func (c *Conn) Disconnect() []uint64 {
	ids := c.ControlledClients()
	for _, id := range ids {
		c.Awareness.RemoveState(id)
	}
	return ids
}

func subTypeName(t SyncSubType) string {
	switch t {
	case SyncStep1:
		return "Step1"
	case SyncStep2:
		return "Step2"
	case SyncUpdate:
		return "Update"
	}
	return "Unknown"
}

// ErrSendFailed is returned by transport implementations of Sender
// when a write to the underlying socket fails. The handler does
// not wrap this; it propagates so the read loop can tear down the
// connection cleanly.
var ErrSendFailed = errors.New("sync: send failed")
