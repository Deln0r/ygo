package server

import (
	"context"
	"fmt"
	"time"
)

// startIdleSweep launches the ticker goroutine that evicts documents parked
// by Options.DocIdleTimeout once they have been idle past the timeout. It is
// a no-op when idle keep-warm is off (the zero default), so servers that
// never park pay nothing.
func (s *Server) startIdleSweep() {
	if s.opts.DocIdleTimeout <= 0 {
		return
	}
	interval := s.opts.DocIdleTimeout / 4
	if interval < time.Second {
		interval = time.Second
	}
	s.idleStop = make(chan struct{})
	s.idleDone = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	s.idleCancel = cancel
	go func() {
		defer close(s.idleDone)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.idleStop:
				return
			case <-ticker.C:
				s.sweepIdle(ctx)
			}
		}
	}()
}

// signalIdleSweep tells the eviction loop to stop, once, and cancels the
// context of a sweep in flight: an eviction blocked in Store.Flush aborts
// instead of holding Close behind a wedged store. Safe to call when the
// sweep never started, and from several Close calls at once.
func (s *Server) signalIdleSweep() {
	if s.idleStop == nil {
		return
	}
	s.idleOnce.Do(func() {
		close(s.idleStop)
		s.idleCancel()
	})
}

// waitIdleSweep waits for the eviction loop to end, within ctx.
func (s *Server) waitIdleSweep(ctx context.Context) error {
	return waitLoop(ctx, s.idleDone, "the idle sweep")
}

// waitLoop waits for a background loop's done channel (nil: the loop never
// started), within ctx.
func waitLoop(ctx context.Context, done <-chan struct{}, name string) error {
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("server: %s still running: %w", name, ctx.Err())
	}
}

// sweepIdle evicts every document parked longer than DocIdleTimeout. The
// registry mutation happens under docsMu with a connsMu recheck (mirroring
// releaseConn's eviction discipline: a concurrent admission clears idleSince
// under docsMu, so an expired-looking document that just gained a connection
// is skipped); the Store flush and backplane unsubscribe happen off-lock.
func (s *Server) sweepIdle(ctx context.Context) {
	cutoff := time.Now().Add(-s.opts.DocIdleTimeout)
	var expired []*docState
	s.docsMu.Lock()
	for name, st := range s.docs {
		if st.idleSince.IsZero() || st.idleSince.After(cutoff) || st.closing != nil || st.pins > 0 {
			continue
		}
		st.connsMu.Lock()
		if len(st.conns) == 0 {
			delete(s.docs, name)
			expired = append(expired, st)
		}
		st.connsMu.Unlock()
	}
	s.docsMu.Unlock()
	for _, st := range expired {
		s.finishEviction(ctx, st)
	}
}

// evictOldestIdleLocked enforces Options.MaxIdleDocs: when more than limit
// documents are parked, the least-recently-idle one is removed from the
// registry and returned for the caller to finish evicting off-lock. The
// caller MUST hold docsMu. Parking exceeds the bound by at most one document
// at a time, so evicting one restores the invariant.
func (s *Server) evictOldestIdleLocked(limit int) *docState {
	idle := 0
	var oldest *docState
	for _, st := range s.docs {
		if st.idleSince.IsZero() || st.closing != nil || st.pins > 0 {
			continue
		}
		idle++
		if oldest == nil || st.idleSince.Before(oldest.idleSince) {
			oldest = st
		}
	}
	if idle <= limit || oldest == nil {
		return nil
	}
	delete(s.docs, oldest.name)
	return oldest
}

// finishEviction performs the off-lock half of removing a document from the
// registry: stop its backplane subscription and write the final Store
// checkpoint. The registry delete must already have happened under docsMu.
// Flush is best-effort, exactly as in releaseConn's eviction: the update log
// is intact in the Store either way.
func (s *Server) finishEviction(ctx context.Context, st *docState) {
	if st.backplaneUnsub != nil {
		st.backplaneUnsub()
	}
	if s.opts.Store != nil {
		if err := s.flushDoc(ctx, st.name); err != nil {
			s.logFlushFailed(st.name, "unload", err)
		}
	}
}
