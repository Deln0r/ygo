package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo/persist"
)

// Logging. Every line goes to Options.Logger, or to slog.Default() read at
// the call, so a slog.SetDefault after New applies. Lines a client can cause
// are Debug, or pass a limiter (logLimited). Tokens, headers, query strings,
// update and presence bytes, Origin values and the error text of
// authentication and OnConnect refusals are never logged. See
// docs/logging.md for the full list.

// log returns the logger for this server. It works on a zero Server.
func (s *Server) log() *slog.Logger {
	if s != nil && s.opts.Logger != nil {
		return s.opts.Logger
	}
	return slog.Default()
}

// maxLoggedName is how much of a document name a line carries: a name is
// chosen by the client, and a Hocuspocus one is bounded only by ReadLimit.
const maxLoggedName = 256

// docAttr is the doc attribute: the name, or its first maxLoggedName bytes
// (cut on a character boundary) and its length.
func docAttr(name string) slog.Attr {
	return slog.String("doc", logName(name))
}

func logName(name string) string { return cutText(name, maxLoggedName) }

// logAt writes one line at level when the logger takes that level.
func (s *Server) logAt(level slog.Level, msg string, attrs ...slog.Attr) {
	l := s.log()
	ctx := context.Background()
	if !l.Enabled(ctx, level) {
		return
	}
	l.LogAttrs(ctx, level, msg, attrs...)
}

// logEvent names a limited line. Each has its own slot.
type logEvent int

const (
	evBackplaneKind logEvent = iota
	evBackplaneApply
	evBackplanePresence
	evNotStored
	evAutoFlush
	evFlush
	evPublish
	evLoadFailed
	evQueueFull
	evQueueStalled
	evRefusedServerConns
	evRefusedServerDocs
	evRefusedDocConns
	evOwnChangePanic
	evOwnChangeDropped
	evWholeNotStored
	evSeedFailed
	evSeedPanic
	numLogEvents
)

// logSlot limits one event to a line a second. last is the monotonic time
// of the last line plus one (zero: never); suppressed counts the lines
// skipped since, reported on the next line. Under concurrency only their
// sum is exact; lines skipped after the last failure are not reported.
type logSlot struct {
	last       atomic.Int64
	suppressed atomic.Uint64
}

// logEvery is the most often a limited event is written.
const logEvery = time.Second

// monoStart anchors the monotonic clock of the limiter.
var monoStart = time.Now()

func (s *Server) monoNow() int64 {
	if s.testNow != nil {
		return s.testNow()
	}
	return int64(time.Since(monoStart)) + 1
}

// logLimited writes one line for ev at most once per logEvery, with the
// number of lines skipped since the previous one.
func (s *Server) logLimited(ev logEvent, level slog.Level, msg string, attrs ...slog.Attr) {
	l := s.log()
	ctx := context.Background()
	if !l.Enabled(ctx, level) {
		return
	}
	slot := &s.logSlots[ev]
	last := slot.last.Load()
	now := s.monoNow()
	if last != 0 && now-last < int64(logEvery) {
		slot.suppressed.Add(1)
		return
	}
	if !slot.last.CompareAndSwap(last, now) {
		slot.suppressed.Add(1)
		return
	}
	if n := slot.suppressed.Swap(0); n > 0 {
		attrs = append(attrs, slog.Uint64("suppressed", n))
	}
	l.LogAttrs(ctx, level, msg, attrs...)
}

// logFunc writes or queues a limited line: logLimited, or logLater under
// docsMu.
type logFunc func(ev logEvent, level slog.Level, msg string, attrs ...slog.Attr)

// maxLoggedErr bounds the err attribute.
const maxLoggedErr = 1024

// errAttr is the err attribute, cut to maxLoggedErr bytes.
func errAttr(err error) slog.Attr { return slog.String("err", cutText(err.Error(), maxLoggedErr)) }

// errAttrDoc is errAttr for an error about document name: the name in it,
// as is or quoted, is cut as the doc attribute is, so no attribute carries
// more of a name the client chose.
func errAttrDoc(name string, err error) slog.Attr {
	text := err.Error()
	if len(name) > maxLoggedName {
		cut := logName(name)
		text = strings.ReplaceAll(text, strconv.Quote(name), strconv.Quote(cut))
		text = strings.ReplaceAll(text, name, cut)
	}
	return slog.String("err", cutText(text, maxLoggedErr))
}

// cutText cuts s to max bytes on a character boundary, adding its length.
func cutText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "... (" + strconv.Itoa(len(s)) + " bytes)"
}

// deferredLog is a line raised while docsMu is held, written after it is
// released: a Handler may be slow, or call back into the Server.
type deferredLog struct {
	ev    logEvent
	level slog.Level
	msg   string
	attrs []slog.Attr
}

// logLater queues a limited line. The caller holds docsMu.
func (s *Server) logLater(ev logEvent, level slog.Level, msg string, attrs ...slog.Attr) {
	s.deferredLogs = append(s.deferredLogs, deferredLog{ev, level, msg, attrs})
	s.deferredCount.Add(1)
}

// flushDeferredLogs writes the lines queued under docsMu. The caller does
// not hold it. With nothing queued it takes no lock.
func (s *Server) flushDeferredLogs() {
	if s.deferredCount.Load() == 0 {
		return
	}
	s.docsMu.Lock()
	s.deferredCount.Store(0)
	lines := s.deferredLogs
	s.deferredLogs = nil
	s.docsMu.Unlock()
	for _, d := range lines {
		s.logLimited(d.ev, d.level, d.msg, d.attrs...)
	}
}

// Values of the transport attribute.
const (
	transportWS         = "ws"
	transportHocuspocus = "hocuspocus"
	transportHTTP       = "http"
)

func transportAttr(t string) slog.Attr { return slog.String("transport", t) }

// logLoadFailed logs a document that failed to load. A refusal (a limit, a
// document or server closing) and a request that ended (ctx) are not
// failures; a timeout inside the Store or a hook during a live request is.
func (s *Server) logLoadFailed(ctx context.Context, transport, name string, err error) {
	switch {
	case err == nil, ctx.Err() != nil,
		errors.Is(err, errServerDocsFull), errors.Is(err, errServerConnsFull),
		errors.Is(err, errDocClosing), errors.Is(err, ErrServerClosed):
		return
	}
	s.logLimited(evLoadFailed, slog.LevelError, "document load failed", docAttr(name), transportAttr(transport), errAttrDoc(name, err))
}

// logFlushFailed logs a flush that failed when a document went idle, was
// unloaded or the server closed. An incomplete log (an update waiting for
// its dependency) is not a failure: the log is intact and compacts later.
func (s *Server) logFlushFailed(name, when string, err error) {
	if errors.Is(err, persist.ErrIncompleteLog) {
		return
	}
	s.logLimited(evFlush, slog.LevelWarn, "flush failed", docAttr(name), slog.String("when", when), errAttrDoc(name, err))
}

// logRefused logs a connection or request refused at a limit: ev is one of
// evRefusedServerConns, evRefusedServerDocs, evRefusedDocConns. name may be
// empty (not known yet).
func (s *Server) logRefused(ev logEvent, transport, name string) {
	cause := "server-conns"
	switch ev {
	case evRefusedServerDocs:
		cause = "server-docs"
	case evRefusedDocConns:
		cause = "doc-conns"
	}
	attrs := []slog.Attr{transportAttr(transport), slog.String("cause", cause)}
	if name != "" {
		attrs = append(attrs, docAttr(name))
	}
	s.logLimited(ev, slog.LevelWarn, "refused at a limit", attrs...)
}

// logUnauthorized logs a refused authentication or OnConnect, without the
// refusal's text (it may echo a token). ids name the connection or socket.
func (s *Server) logUnauthorized(transport, name string, ids ...slog.Attr) {
	attrs := append([]slog.Attr{docAttr(name), transportAttr(transport)}, ids...)
	s.logAt(slog.LevelDebug, "refused: not authorized", attrs...)
}

// connAttrs are the attributes naming a connection: its document when it
// has one (a Hocuspocus socket has none) and its id.
func (c *conn) connAttrs() []slog.Attr {
	attrs := make([]slog.Attr, 0, 4)
	if c.state != nil {
		attrs = append(attrs, docAttr(c.state.name))
	}
	if c.idForLog != "" {
		attrs = append(attrs, slog.String("conn", c.idForLog))
	}
	if c.session != nil {
		attrs = append(attrs, slog.String("socket", c.session.transport.idForLog))
	}
	t := transportWS
	if c.session != nil || c.state == nil {
		t = transportHocuspocus
	}
	return append(attrs, transportAttr(t))
}

// logHandshake logs a request refused before it became a connection. cause
// is a kind, never the client's header values.
func (s *Server) logHandshake(transport, cause string) {
	s.logHandshakeLine(transport, cause)
}

// handshakeCause names why an upgrade r failed, from what the server
// checks rather than the error's text: a foreign Origin, or anything else.
func (s *Server) handshakeCause(r *http.Request) string {
	if !headerHasToken(r.Header, "Connection", "upgrade") || !headerHasToken(r.Header, "Upgrade", "websocket") {
		return "not a WebSocket handshake"
	}
	if checkOrigin(r, s.opts.OriginPatterns) != nil {
		return "origin"
	}
	return "handshake failed"
}

// headerHasToken reports whether a comma-separated header holds token,
// ignoring case.
func headerHasToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// warnBadOriginPatterns writes one line at New for each malformed
// OriginPatterns entry: it never matches, and coder/websocket logs it
// through the log package at every handshake.
func (s *Server) warnBadOriginPatterns() {
	for _, p := range s.opts.OriginPatterns {
		if _, err := path.Match(p, ""); err != nil {
			s.logAt(slog.LevelWarn, "OriginPatterns entry is malformed and never matches", slog.String("pattern", p), errAttr(err))
		}
	}
}

func (s *Server) logHandshakeLine(transport, cause string) {
	s.logAt(slog.LevelDebug, "refused at the handshake", transportAttr(transport), slog.String("cause", cause))
}

// logOpened logs a connection OnConnect accepted (or admitted, without
// OnConnect) and starts its clock.
func (c *conn) logOpened() {
	c.opened = time.Now()
	c.server.logAt(slog.LevelDebug, "connection opened", c.connAttrs()...)
}

// logClosed logs the end of a connection logOpened logged.
func (c *conn) logClosed(cause string) {
	attrs := append(c.connAttrs(), slog.String("cause", cause), slog.Duration("duration", time.Since(c.opened)))
	c.server.logAt(slog.LevelDebug, "connection closed", attrs...)
}

// endCause names how a y-websocket connection ended: pre is its queue's
// cause read before the release (which sets its own), and the writer has
// been joined. A failed write closes the transport, so the read loop may
// notice first; the write still names the end.
func (c *conn) endCause(pre closeCause) string {
	switch pre {
	case causeQueueFull:
		return "send queue full"
	case causeQueueStalled:
		return "send queue stalled"
	}
	if c.writeErr != nil || pre == causeWriteFailed {
		return "write failed"
	}
	if pre == causeServerClose {
		return "closed by the server"
	}
	if c.readErr != nil {
		if websocket.CloseStatus(c.readErr) != -1 {
			return "closed by the client"
		}
		return "read failed"
	}
	return "released"
}

// logFrameClose logs a connection closed for a frame it could not decode or
// handle.
func (c *conn) logFrameClose(err error) {
	attrs := append(c.connAttrs(), errAttr(err))
	c.server.logAt(slog.LevelDebug, "connection closed: frame not handled", attrs...)
}

// closeHocuspocusClient closes a y-websocket connection whose first frame is
// a Hocuspocus provider's.
func (c *conn) closeHocuspocusClient() {
	c.closeFromServerLogged(websocket.StatusProtocolError, "Hocuspocus client: connect to the Hocuspocus endpoint", func() {
		c.server.logAt(slog.LevelDebug, "connection closed: Hocuspocus client on the y-websocket endpoint", c.connAttrs()...)
	})
}

// logSlowClose logs the writer closing a connection: too slow (a limited
// Warn, the client stopped reading) or a failed write (Debug, which any
// abrupt disconnect causes).
func (c *conn) logSlowClose(cause closeCause, writeErr error) {
	s := c.server
	if s == nil {
		return
	}
	switch cause {
	case causeQueueFull:
		s.logLimited(evQueueFull, slog.LevelWarn, "connection closed: too slow", append(c.connAttrs(), slog.String("cause", "send queue full"))...)
	case causeQueueStalled:
		s.logLimited(evQueueStalled, slog.LevelWarn, "connection closed: too slow", append(c.connAttrs(), slog.String("cause", "send queue stalled"))...)
	case causeWriteFailed, causeReleased:
		// A failed write closes the transport, so the read loop may
		// release the connection before the writer sets its cause.
		if cause == causeReleased && writeErr == nil {
			return
		}
		attrs := c.connAttrs()
		if writeErr != nil {
			attrs = append(attrs, errAttr(writeErr))
		}
		s.logAt(slog.LevelDebug, "connection closed: write failed", attrs...)
	}
}
