package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	syncpkg "github.com/Deln0r/ygo/internal/sync"
)

const (
	hocuspocusTimeout  = 60 * time.Second
	maxPendingKeys     = 100
	maxPendingMessages = 1000
	maxPendingBytes    = 5 << 20
)

// HocuspocusHandler serves document-prefixed frames at any URL path. Mount
// it on the exact endpoint providers use (e.g. "/collab"): providers strip
// trailing slashes. Handler also serves these sessions at an empty doc name.
func (s *Server) HocuspocusHandler() http.Handler {
	return s.countedWS(s.serveHocuspocus)
}

// SendStateless broadcasts a message to the document's Hocuspocus keys.
// It queues without waiting for clients; it does not load an absent room.
func (s *Server) SendStateless(docName, payload string) {
	s.docsMu.Lock()
	state := s.docs[docName]
	s.docsMu.Unlock()
	if state != nil {
		state.broadcastStateless(syncpkg.EncodeStateless(payload))
	}
}

func (s *docState) broadcastStateless(envelope []byte) {
	for _, peer := range s.snapshotConns() {
		if peer.session != nil {
			peer.enqueue(envelope)
		}
	}
}

func (c *conn) routed(envelope []byte) []byte {
	if len(c.route) == 0 {
		return envelope
	}
	out := make([]byte, 0, len(c.route)+len(envelope))
	out = append(out, c.route...)
	return append(out, envelope...)
}

// hocuspocusSession owns one socket, writer and send queue. Its read loop
// alone owns keys and pending; document broadcasts only use conn.enqueue.
// The transport is a conn without a document, reusing the bounded writer
// and close path used by y-websocket.
type hocuspocusSession struct {
	server                        *Server
	transport                     *conn
	request                       *http.Request
	keys                          map[string]*conn
	pending                       map[string][][]byte
	pendingBytes, pendingMessages int
	// revoked holds a fingerprint of each key whose renewed token was
	// refused: its frames are dropped, not queued, until the key is
	// admitted again (a token accepted and the connection hooks passed) or
	// the client closes it, so a frame the refused sender had in flight is
	// never applied under the next token. A fingerprint, not the key: a key
	// can be as long as ReadLimit, and up to maxPendingKeys are kept.
	revoked     map[[sha256.Size]byte]struct{}
	onAdmission func()
}

func (s *Server) serveHocuspocus(w http.ResponseWriter, r *http.Request) {
	if refuseUpgradeWithBody(w, r) {
		s.logHandshake(transportHocuspocus, "request body")
		return
	}
	// Reserve a socket slot before the handshake completes, so a client
	// whose handshake completed holds it (reserveConn), and before
	// accepting any keys, including for sockets which never authenticate.
	// Key admission does not consume another slot. Released when the
	// handler returns, whatever the path.
	reserved := s.reserveConn()
	if reserved {
		defer s.totalConns.Add(-1)
	}
	aw, rec := recordHijack(w)
	ws, err := s.acceptBounded(w, aw, r, transportHocuspocus, &websocket.AcceptOptions{OriginPatterns: s.opts.OriginPatterns})
	if err != nil {
		return
	}
	var raw net.Conn
	if rec != nil {
		raw = rec.conn
	}
	// Shutdown closes what it finds registered; one that began meanwhile
	// is refused here.
	tr := &transport{ws: ws, raw: raw}
	if !s.registerTransport(tr) {
		closeWithin(ws, raw, s.closeLimit, websocket.StatusGoingAway, shuttingDownReason)
		return
	}
	defer s.unregisterTransport(tr)
	if s.afterAccept != nil {
		s.afterAccept()
	}
	t := &conn{server: s, ws: ws, queue: newSendQueue(s.maxSendQueue(), s.maxSendQueueBytes(), s.writeTimeout()),
		idForLog: fmt.Sprintf("hp-%d", connIDCounter.Add(1))}
	t.raw = raw
	limit := s.opts.ReadLimit
	if limit == 0 {
		limit = defaultReadLimit
	}
	ws.SetReadLimit(limit)

	if !reserved {
		s.logRefused(evRefusedServerConns, transportHocuspocus, "")
		t.closeWS(websocket.StatusTryAgainLater, "server connection limit reached")
		return
	}
	t.startWriter()
	defer func() {
		t.queue.terminate(causeReleased)
		t.finishTransport()
	}()
	if !tr.attach(t) {
		// Shutdown is closing the socket: the read loop ends at once.
		t.closeFromServer(websocket.StatusGoingAway, shuttingDownReason)
	}
	session := &hocuspocusSession{
		server: s, transport: t, request: r,
		keys: make(map[string]*conn), pending: make(map[string][][]byte),
		revoked: make(map[[sha256.Size]byte]struct{}),
	}
	defer session.releaseAll()

	idle := s.opts.IdleTimeout
	if idle <= 0 {
		idle = hocuspocusTimeout
	}
	auth := s.opts.AuthTimeout
	if auth <= 0 {
		auth = hocuspocusTimeout
	}
	// Timer callbacks never touch the key maps. Stop and join them before
	// releasing the socket, including a callback already inside Close.
	var timers sync.WaitGroup
	startTimer := func(d time.Duration, reason string) *time.Timer {
		timers.Add(1)
		return time.AfterFunc(d, func() {
			defer timers.Done()
			session.closeSocket(4408, reason)
		})
	}
	idleTimer := startTimer(idle, "connection timeout")
	authTimer := startTimer(auth, "authentication timeout")
	session.onAdmission = func() {
		if authTimer != nil {
			if authTimer.Stop() {
				timers.Done()
			}
			authTimer = nil
		}
	}
	// Resetting an AfterFunc whose callback has begun could run it twice.
	// Use Stop before Reset, and end the read loop when Stop loses the race.
	defer func() {
		if idleTimer.Stop() {
			timers.Done()
		}
		session.onAdmission()
		timers.Wait()
	}()
	for {
		kind, raw, err := ws.Read(r.Context())
		if err != nil {
			return
		}
		if !idleTimer.Stop() {
			return
		}
		idleTimer.Reset(idle)
		if kind != websocket.MessageBinary {
			session.closeSocket(4401, "expected a binary Hocuspocus frame")
			return
		}
		if !session.handle(raw) {
			return
		}
	}
}

func (s *hocuspocusSession) reply(key string, envelope []byte) error {
	return s.transport.reply(append(syncpkg.EncodeRoute(key), envelope...))
}

func revokedID(key string) [sha256.Size]byte { return sha256.Sum256([]byte(key)) }

func (s *hocuspocusSession) isRevoked(key string) bool {
	if len(s.revoked) == 0 {
		return false
	}
	_, ok := s.revoked[revokedID(key)]
	return ok
}

func (s *hocuspocusSession) unrevoke(key string) {
	if len(s.revoked) > 0 {
		delete(s.revoked, revokedID(key))
	}
}

func (s *hocuspocusSession) dropPending(key string) [][]byte {
	frames := s.pending[key]
	delete(s.pending, key)
	for _, raw := range frames {
		s.pendingBytes -= len(raw)
		s.pendingMessages--
	}
	return frames
}

func (s *hocuspocusSession) handle(raw []byte) bool {
	key, envelope, err := syncpkg.DecodeRoute(raw)
	if err != nil {
		s.closeSocket(4401, "invalid document routing key")
		return false
	}
	if syncpkg.RouteDocName(key) == "" {
		s.closeSocket(websocket.StatusPolicyViolation, "no document name in the URL")
		return false
	}
	frame, _, err := syncpkg.DecodeEnvelope(envelope)
	if err != nil {
		if errors.Is(err, syncpkg.ErrUnknownSyncSubType) && s.keys[key] != nil {
			s.releaseKey(key, "unknown sync message")
			return s.reply(key, syncpkg.EncodeClose("Reset Connection")) == nil
		}
		s.closeSocket(4401, "invalid Hocuspocus envelope")
		return false
	}
	if frame.Type == syncpkg.MessageClose {
		s.dropPending(key)
		s.unrevoke(key)
		if s.keys[key] != nil {
			s.releaseKey(key, "closed by the client")
			return s.reply(key, syncpkg.EncodeClose("provider_initiated")) == nil
		}
		return true
	}
	isToken := frame.Type == syncpkg.MessageAuth && frame.AuthSub == syncpkg.AuthToken
	if frame.Type == syncpkg.MessageAuth && !isToken {
		return true
	}
	c := s.keys[key]
	if c == nil && !isToken && s.isRevoked(key) {
		return true // dropped until the key is admitted again
	}
	if c == nil {
		opts := s.server.opts
		needsToken := opts.OnAuthenticateContext != nil || opts.OnAuthenticateRequest != nil || opts.OnAuthenticate != nil
		if needsToken && !isToken {
			if _, exists := s.pending[key]; !exists && len(s.pending) >= maxPendingKeys {
				s.closeSocket(4205, "too many pending documents")
				return false
			}
			if s.pendingMessages >= maxPendingMessages || len(raw) > maxPendingBytes-s.pendingBytes {
				s.closeSocket(4205, "unauthenticated message queue limit reached")
				return false
			}
			s.pending[key] = append(s.pending[key], raw)
			s.pendingMessages++
			s.pendingBytes += len(raw)
			return true
		}
		readOnly := false
		var authCtx any
		authCtxSet := false
		if isToken {
			switch {
			case opts.OnAuthenticateContext != nil:
				var res AuthResult
				res, err = opts.OnAuthenticateContext(AuthenticateInfo{
					SocketID: s.transport.idForLog, Key: key, DocName: syncpkg.RouteDocName(key),
					Token: string(frame.Payload), Request: s.request,
				})
				readOnly, authCtx, authCtxSet = res.ReadOnly, res.Context, true
			case opts.OnAuthenticateRequest != nil:
				readOnly, err = opts.OnAuthenticateRequest(s.request, syncpkg.RouteDocName(key), string(frame.Payload))
			case opts.OnAuthenticate != nil:
				err = opts.OnAuthenticate(syncpkg.RouteDocName(key), string(frame.Payload))
			}
			if err != nil {
				s.dropPending(key)
				s.server.logUnauthorized(transportHocuspocus, syncpkg.RouteDocName(key), slog.String("socket", s.transport.idForLog))
				reason := err.Error()
				if reason == "" {
					reason = "permission-denied"
				}
				return s.reply(key, syncpkg.EncodeAuthPermissionDenied(reason)) == nil
			}
		}
		if s.transport.queue.terminalCause() != causeNone {
			return false
		}
		var ok bool
		name := syncpkg.RouteDocName(key)
		var st *docState
		c, st, ok, err = s.server.admitDocument(s.request.Context(), name, s.transport.ws, nil, s, key, false)
		if errors.Is(err, errShuttingDown) {
			// A document loaded for this key is let go as after a last
			// release; Shutdown closes the socket.
			if st != nil {
				s.server.settle(context.Background(), st)
			}
			s.closeSocket(websocket.StatusGoingAway, shuttingDownReason)
			return false
		}
		if err != nil || !ok {
			switch {
			case errors.Is(err, errServerDocsFull):
				s.server.logRefused(evRefusedServerDocs, transportHocuspocus, name)
			case err == nil:
				s.server.logRefused(evRefusedDocConns, transportHocuspocus, name)
			default:
				s.server.logLoadFailed(s.request.Context(), transportHocuspocus, name, err)
			}
			s.closeSocket(websocket.StatusTryAgainLater, "document admission failed")
			return false
		}
		// Register before adopter hooks, so a panic still releases the room.
		s.keys[key] = c
		c.request = s.request
		c.accepted = opts.OnConnect == nil && opts.OnConnectContext == nil
		if opts.OnConnectContext != nil {
			v, err := opts.OnConnectContext(ConnectInfo{ConnID: c.idForLog, SocketID: s.transport.idForLog, DocName: c.state.name, Request: s.request})
			if err != nil {
				s.server.logUnauthorized(transportHocuspocus, c.state.name, slog.String("conn", c.idForLog), slog.String("socket", s.transport.idForLog))
				s.releaseKey(key, "")
				s.dropPending(key)
				return s.reply(key, syncpkg.EncodeAuthPermissionDenied(err.Error())) == nil
			}
			c.appCtx.set(v)
			c.accepted = true
		} else if opts.OnConnect != nil {
			if err := opts.OnConnect(c.idForLog, c.state.name, s.request); err != nil {
				s.server.logUnauthorized(transportHocuspocus, c.state.name, slog.String("conn", c.idForLog), slog.String("socket", s.transport.idForLog))
				s.releaseKey(key, "")
				s.dropPending(key)
				return s.reply(key, syncpkg.EncodeAuthPermissionDenied(err.Error())) == nil
			}
			c.accepted = true
		}
		// Admitted: a revoked key's frames are taken again only now, after
		// every gate passed, so none queued under a refused readmission.
		s.unrevoke(key)
		// The token's context, when one was given, is the key's: the more
		// specific identity.
		if authCtxSet {
			c.appCtx.set(authCtx)
		}
		c.logOpened()
		s.server.startSeed(c.state, s.request, c.appCtx.get())
		if opts.ReadOnly != nil && opts.ReadOnly(c.state.name, s.request) {
			readOnly = true
		}
		c.handler.ReadOnly = readOnly
		// Admission ends the absolute auth deadline now, before a slow
		// reply or draining queued messages. IdleTimeout still applies.
		s.onAdmission()
		if err := c.activateHocuspocus(isToken); err != nil {
			return false
		}
		if snap := c.state.awareness.EncodeLive(); len(snap) > 0 && snap[0] != 0 {
			if err := c.reply(syncpkg.EncodeAwareness(snap)); err != nil {
				return false
			}
		}
		queued := s.dropPending(key)
		for _, prior := range queued {
			_, body, _ := syncpkg.DecodeRoute(prior)
			f, _, _ := syncpkg.DecodeEnvelope(body) // validated when queued
			if !s.dispatch(key, c, f) {
				return false
			}
			if s.keys[key] == nil {
				return true
			}
		}
		if isToken {
			return true
		}
	} else if isToken {
		opts := s.server.opts
		if opts.OnAuthenticateContext == nil {
			// With the older hooks a renewed token is not checked: the
			// established key retains its scope. Each Token still gets the
			// response providers wait for.
			return s.replyAuth(key, c) == nil
		}
		res, err := opts.OnAuthenticateContext(AuthenticateInfo{
			SocketID: s.transport.idForLog, Key: key, DocName: c.state.name,
			Token: string(frame.Payload), Request: s.request, Refresh: true,
		})
		if err != nil {
			// A renewed token refused: this key goes, the socket's other
			// keys stay. Its frames are dropped from here until the key is
			// admitted again or the client closes it.
			if len(s.revoked) >= maxPendingKeys {
				s.closeSocket(4205, "too many revoked documents")
				return false
			}
			s.server.logUnauthorized(transportHocuspocus, c.state.name, slog.String("conn", c.idForLog), slog.String("socket", s.transport.idForLog))
			s.releaseKey(key, "token refused")
			s.revoked[revokedID(key)] = struct{}{}
			reason := err.Error()
			if reason == "" {
				reason = "permission-denied"
			}
			// PermissionDenied, then the document's CLOSE, as Hocuspocus
			// closes the connection when onTokenSync throws: the provider
			// then drops its synced state, others' awareness and the updates
			// it had batched. It keeps its document: once authenticated
			// again, its sync sends what the document holds.
			if err := s.reply(key, syncpkg.EncodeAuthPermissionDenied(reason)); err != nil {
				return false
			}
			return s.reply(key, syncpkg.EncodeClose("Unauthorized")) == nil
		}
		// Context and permission change together, under the ReadOnly
		// ceiling; this read goroutine is the only one using the handler.
		c.appCtx.set(res.Context)
		c.handler.ReadOnly = res.ReadOnly || (opts.ReadOnly != nil && opts.ReadOnly(c.state.name, s.request))
		return s.replyAuth(key, c) == nil
	}
	return s.dispatch(key, c, frame)
}

// activateHocuspocus places the acknowledgement ahead of broadcasts while
// holding sendMu only for the queue append. A slow auth reply must not hold
// up the room, and a broadcast after the peer sees it must not be dropped.
func (c *conn) activateHocuspocus(auth bool) error {
	c.sendMu.Lock()
	if !auth {
		c.ready = true
		c.sendMu.Unlock()
		return nil
	}
	scope := syncpkg.ScopeReadWrite
	if c.handler.ReadOnly {
		scope = syncpkg.ScopeReadOnly
	}
	result, err := c.queue.pushReply(c.routed(syncpkg.EncodeAuthAuthenticated(scope)))
	c.ready = err == nil
	c.sendMu.Unlock()
	if err != nil {
		return err
	}
	return <-result
}

func (s *hocuspocusSession) replyAuth(key string, c *conn) error {
	scope := syncpkg.ScopeReadWrite
	if c.handler.ReadOnly {
		scope = syncpkg.ScopeReadOnly
	}
	return s.reply(key, syncpkg.EncodeAuthAuthenticated(scope))
}

func (s *hocuspocusSession) dispatch(key string, c *conn, f *syncpkg.Frame) bool {
	if err := c.handler.HandleFrame(f); err != nil {
		if s.transport.queue.terminalCause() != causeNone {
			return false
		}
		s.server.logAt(slog.LevelDebug, "document reset: frame not handled", append(c.connAttrs(), errAttr(err))...)
		s.releaseKey(key, "frame not handled")
		return s.reply(key, syncpkg.EncodeClose("Reset Connection")) == nil
	}
	return true
}

// releaseKey releases a document of the session; cause says why, for the
// closed line of an accepted one.
func (s *hocuspocusSession) releaseKey(key, cause string) {
	c := s.keys[key]
	delete(s.keys, key)
	c.sendMu.Lock()
	c.ready = false
	c.sendMu.Unlock()
	// Counted before the key's connection leaves conns (see leaving).
	c.state.leaving.Add(1)
	defer c.state.leaving.Done()
	s.server.leaving.add()
	defer s.server.leaving.done()
	// Cleanup must still persist after the request or read context ends.
	s.server.releaseConn(context.Background(), c.state, c)
	if c.accepted {
		c.logClosed(cause)
	}
	if c.accepted {
		s.server.disconnected(c, c.state.name, s.transport.idForLog, s.request)
	}
}

func (s *hocuspocusSession) releaseAll() {
	// Defer each release so an adopter's panicking OnDisconnect cannot
	// strand the other keys. Socket cleanup is independently deferred.
	cause := "socket closed"
	if s.transport.queue.terminalCause() == causeServerClose {
		cause = "closed by the server"
	}
	for key := range s.keys {
		defer s.releaseKey(key, cause)
	}
}

// closeSocket closes the session's socket and logs it, when this call
// closed it.
func (s *hocuspocusSession) closeSocket(code websocket.StatusCode, reason string) {
	s.transport.closeFromServerLogged(code, reason, func() {
		s.server.logAt(slog.LevelDebug, "connection closed", append(s.transport.connAttrs(), slog.String("cause", reason))...)
	})
}

// closedByServerReason is the close reason CloseDocument gives.
const closedByServerReason = "document closed by the server"

// looksLikeHocuspocus recognizes a document-prefixed first frame on the
// y-websocket endpoint. Sync begins with zero, never a non-empty key.
func looksLikeHocuspocus(raw []byte) bool {
	key, body, err := syncpkg.DecodeRoute(raw)
	if err != nil || key == "" || len(body) == 0 {
		return false
	}
	f, _, err := syncpkg.DecodeEnvelope(body)
	return err == nil && (f.Type == syncpkg.MessageAuth || f.Type == syncpkg.MessageSync || f.Type == syncpkg.MessageAwareness)
}
