package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"

	"github.com/coder/websocket"
)

// ErrFlushFailed is joined to Shutdown's error when a final flush of a
// document failed after Shutdown began (its line, "flush failed", says
// which document and why).
var ErrFlushFailed = errors.New("server: a final flush failed")

// errShuttingDown refuses a connection or key admitted after Shutdown
// began.
var errShuttingDown = errors.New("server: shutting down")

// shuttingDownReason is the close reason Shutdown gives.
const shuttingDownReason = "server shutting down"

// Shutdown stops the server for good, as Hocuspocus's Server.destroy does.
// It refuses new WebSocket and Hocuspocus connections, new Hocuspocus keys
// and HTTP sync requests (503), closes every open WebSocket connection with
// 1001 (going away), waits for their disconnect hooks and for the HTTP sync
// requests already running, and then does what Close does. It returns when
// all that is done, or when ctx ends: the rest goes on in the background,
// and a later Shutdown returns its result once it is done. A final flush
// that failed after Shutdown began is reported as ErrFlushFailed; an
// incomplete log (persist.ErrIncompleteLog: an update waits for one not
// stored yet) is not a failure, as the log holds every update.
//
// Even with a ctx that already ended, the server refuses from the moment
// Shutdown is called. What can keep the rest from finishing: a disconnect
// hook or an OnLoadDocument that never returns.
//
// A Backplane delivery Close drops (the server is going away) may be
// stored nowhere: its own instance publishes even when its Store failed,
// and an instance may run without a Store.
func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownOnce.Do(func() {
		// The baseline first: a failure from here on is Shutdown's to
		// report.
		base := s.flushFailures.Load()
		// Sealed before refusing is published: a handler is counted or
		// refused, never counted after the wait below saw zero.
		s.wsHandlers.seal()
		s.httpHandlers.seal()
		s.transportsMu.Lock()
		s.refusing.Store(true)
		if s.refusingCh != nil {
			close(s.refusingCh)
		}
		open := make([]*transport, 0, len(s.transports))
		for t := range s.transports {
			open = append(open, t)
		}
		s.transportsMu.Unlock()
		// Loads in progress end now (their connections are refused).
		if s.loadCancel != nil {
			s.loadCancel()
		}
		go s.runShutdown(base, open)
	})
	notFinished := func() error {
		return fmt.Errorf("server: shutdown not finished (%d WebSocket handlers, %d HTTP sync requests still running): %w",
			s.wsHandlers.count(), s.httpHandlers.count(), ctx.Err())
	}
	select {
	case <-s.shutdownDone:
		// The caller's ctx first: one that ended, before the call or while
		// it waited, gets its error even when the work is done.
		if ctx.Err() != nil {
			return notFinished()
		}
		return s.shutdownErr
	case <-ctx.Done():
		return notFinished()
	}
}

// runShutdown is the rest of Shutdown, on a goroutine of its own and with
// no caller's ctx: its waits are bounded where the server bounds them (the
// close limit for each close and for disconnect hooks still running), and
// otherwise wait for the work to end.
func (s *Server) runShutdown(base int64, open []*transport) {
	var errs []error
	defer func() {
		// A panic here has no caller to reach: it is the result.
		if p := recover(); p != nil {
			errs = append(errs, fmt.Errorf("server: Shutdown panicked: %v", p))
		}
		s.shutdownErr = errors.Join(errs...)
		close(s.shutdownDone)
	}()
	var closers sync.WaitGroup
	for _, t := range open {
		closers.Add(1)
		go func() {
			defer closers.Done()
			t.close(s)
		}()
	}
	closers.Wait()
	bg := context.Background()
	_ = s.wsHandlers.wait(bg)
	_ = s.httpHandlers.wait(bg)
	if err := s.Close(bg); err != nil {
		errs = append(errs, err)
	}
	// A Close that began before this one, still flushing, and the final
	// flushes still running (a connection's release, the idle sweep).
	_ = s.closeCalls.wait(bg)
	_ = s.flushing.wait(bg)
	if n := s.flushFailures.Load() - base; n > 0 {
		errs = append(errs, fmt.Errorf("%w (%d)", ErrFlushFailed, n))
	}
}

// transport is a WebSocket the server accepted, which Shutdown closes:
// a y-websocket connection (its conn once admitted), or a Hocuspocus
// socket (its transport conn, which carries every key).
type transport struct {
	ws  *websocket.Conn
	raw net.Conn

	mu      sync.Mutex
	closing bool
	c       *conn
}

// registerTransport adds t to the transports Shutdown closes, or reports
// false when Shutdown already began: the caller closes it then. Shutdown
// sets refusing under the same lock, so t is either in its snapshot or
// refused here.
func (s *Server) registerTransport(t *transport) bool {
	s.transportsMu.Lock()
	defer s.transportsMu.Unlock()
	if s.refusing.Load() {
		return false
	}
	if s.transports == nil {
		s.transports = map[*transport]struct{}{}
	}
	s.transports[t] = struct{}{}
	return true
}

func (s *Server) unregisterTransport(t *transport) {
	s.transportsMu.Lock()
	delete(s.transports, t)
	s.transportsMu.Unlock()
}

// attach hands t the connection it now carries, unless Shutdown is
// closing it: the caller then closes c itself.
func (t *transport) attach(c *conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closing {
		return false
	}
	t.c = c
	return true
}

// close closes t with 1001: through its connection when it has one (its
// writer is told first), else the socket itself. No lock is held across
// the close.
func (t *transport) close(s *Server) {
	t.mu.Lock()
	t.closing = true
	c := t.c
	t.mu.Unlock()
	if c != nil {
		c.closeFromServer(websocket.StatusGoingAway, shuttingDownReason)
		return
	}
	closeWithin(t.ws, t.raw, s.closeLimit, websocket.StatusGoingAway, shuttingDownReason)
}

// refuseShuttingDown answers a request that came after Shutdown began.
func refuseShuttingDown(w http.ResponseWriter) {
	w.Header().Set("Connection", "close")
	http.Error(w, shuttingDownReason, http.StatusServiceUnavailable)
}

// countedWS runs a WebSocket handler counted in wsHandlers, from before
// anything it calls (DocNameFn, the hooks) until it returns, or refuses
// the request once Shutdown began.
func (s *Server) countedWS(serve http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.wsHandlers.tryAdd() {
			refuseShuttingDown(w)
			return
		}
		defer s.wsHandlers.done()
		serve(w, r)
	}
}
