package server

import (
	"net/http"
	"sync/atomic"
)

// ChangeSource says where a change the server applied came from.
type ChangeSource int

const (
	// SourceConnection is a client's update over a WebSocket, y-websocket
	// or Hocuspocus.
	SourceConnection ChangeSource = iota + 1
	// SourceHTTP is an HTTP sync POST (HTTPSyncHandler).
	SourceHTTP
	// SourceServer is a server-side write: Document.Apply,
	// Document.ApplyUpdate and the Server shorthands for them. It is also
	// a change the server's own document made after an update, whoever
	// sent that update: the format cleanup that follows it (Origin nil).
	SourceServer
)

// Change is a change an update made to a document on the server, with what
// is known of whoever sent the update, for Options.OnChangeFrom.
//
// It names the sender of the bytes, not the author of the items in them: a
// client that reconnects sends, in its SyncStep2, items other users made
// while it was away, and those the server lacked are its change. Content
// that waited in the pending buffer is part of the change of the update
// that released it. Write "sent by" in an audit log, not "authored by".
// An update that changed nothing is not a change: it is not reported.
type Change struct {
	DocName string
	// Update is a V1 update of what changed (see Options.OnChange): the
	// bytes as received when the document had none of them or part of
	// them waits for content it lacks, else the part it did not have.
	// Read-only, and valid only during the call: copy it to keep it.
	Update []byte
	Source ChangeSource
	// ConnID is the connection that sent the update, as OnConnect and
	// OnDisconnect name it (on Hocuspocus, the document key's connection).
	// Empty for HTTP and server writes.
	ConnID string
	// SocketID is the WebSocket the update came over: ConnID on y-websocket,
	// shared by the keys of one Hocuspocus socket. Empty for HTTP and server
	// writes.
	SocketID string
	// Request is the connection's upgrade request, or the HTTP sync request;
	// nil for server writes. Read its headers and context values (what an
	// authentication middleware in front of Handler put there); never its
	// body. Its context ends with the request, so it is not a lifetime for
	// work detached from the call.
	Request *http.Request
	// Context is what OnConnectContext or OnAuthenticateContext attached to
	// the connection, as it was when the update arrived; nil for HTTP and
	// server writes. The server does not copy it: keep it immutable, or
	// synchronize it, since callbacks of different connections overlap.
	Context any
	// Origin is the transaction origin: *ServerOrigin for a server write,
	// *HTTPOrigin for HTTP sync, nil for a connection.
	Origin any
}

// ConnectInfo is what Options.OnConnectContext is given about a connection
// admitted to its document.
type ConnectInfo struct {
	// ConnID is the connection's ID, as OnDisconnect and Change name it.
	ConnID string
	// SocketID is the WebSocket's ID: ConnID on y-websocket, shared by the
	// keys of one Hocuspocus socket.
	SocketID string
	DocName  string
	// Request is the upgrade request (see Change.Request).
	Request *http.Request
}

// AuthenticateInfo is what Options.OnAuthenticateContext is given about a
// Hocuspocus document key's token. The key's connection, and its ConnID,
// exist only once the key is admitted, after the token is accepted: the
// socket and the routing key identify it here.
type AuthenticateInfo struct {
	SocketID string
	// Key is the routing key: the document name, or the name, a NUL and the
	// provider's session ID.
	Key     string
	DocName string
	Token   string
	// Request is the socket's upgrade request (see Change.Request).
	Request *http.Request
	// Refresh is set for a token sent on a key already admitted: the
	// provider renewed it. Accepted, its result replaces the key's context
	// and permission; refused, the key is closed.
	Refresh bool
}

// AuthResult is what Options.OnAuthenticateContext decides for a token.
type AuthResult struct {
	// Context is attached to the key's connection and passed with its
	// changes (Change.Context).
	Context any
	// ReadOnly makes the key read-only. Options.ReadOnly can still make a
	// key read-only that this leaves writable, never the other way.
	ReadOnly bool
}

// changeSender is the sender of one change, passed down with it to
// afterUpdate: never kept on the document, so concurrent writes each carry
// their own.
type changeSender struct {
	source           ChangeSource
	connID, socketID string
	request          *http.Request
	context          any
	origin           any
}

// connContext holds the value an application attached to a connection.
type connContext struct{ v any }

// attachedContext is the connection's attached value: written by its read
// goroutine (admission, token refresh), read when its updates are reported.
type attachedContext struct{ p atomic.Pointer[connContext] }

func (a *attachedContext) set(v any) { a.p.Store(&connContext{v: v}) }

func (a *attachedContext) get() any {
	if c := a.p.Load(); c != nil {
		return c.v
	}
	return nil
}

// sender is the sender of an update this connection sent.
func (c *conn) sender() changeSender {
	s := changeSender{
		source:   SourceConnection,
		connID:   c.idForLog,
		socketID: c.idForLog,
		request:  c.request,
		context:  c.appCtx.get(),
	}
	if c.session != nil {
		s.socketID = c.session.transport.idForLog
	}
	return s
}

// serverSender is the sender of a server-side write or an HTTP sync POST,
// told apart by its origin.
func serverSender(origin any) changeSender {
	if h, ok := origin.(*HTTPOrigin); ok {
		return changeSender{source: SourceHTTP, request: h.Request, origin: origin}
	}
	return changeSender{source: SourceServer, origin: origin}
}

func (s changeSender) change(docName string, update []byte) Change {
	return Change{
		DocName:  docName,
		Update:   update,
		Source:   s.source,
		ConnID:   s.connID,
		SocketID: s.socketID,
		Request:  s.request,
		Context:  s.context,
		Origin:   s.origin,
	}
}
