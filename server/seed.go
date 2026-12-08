package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
)

// SeedInfo is what OnSeed gets: the document, the admitted connection that
// started the seed (its upgrade request and the context OnConnectContext
// or authentication gave it), and a read-only view of the document.
type SeedInfo struct {
	DocName string
	Request *http.Request
	Context any
	Doc     *DocRef
}

// Seed is one root OnSeed fills: a V1 update holding it, applied only if
// the root is still empty when it is applied.
type Seed struct {
	Root   string
	Update []byte
}

// startSeed starts OnSeed for st's residency the first time a connection
// is admitted to it. The call runs on its own goroutine, counted in
// s.seeding (added under docsMu while the server is open, so Close's wait
// sees it).
func (s *Server) startSeed(st *docState, r *http.Request, appCtx any) {
	hook := s.opts.OnSeed
	if hook == nil || !st.seedStarted.CompareAndSwap(false, true) {
		return
	}
	s.docsMu.Lock()
	if s.closed {
		s.docsMu.Unlock()
		return
	}
	s.seeding.add()
	s.docsMu.Unlock()
	go func() {
		defer s.seeding.done()
		seeds, err := s.callSeed(hook, SeedInfo{DocName: st.name, Request: r, Context: appCtx, Doc: &DocRef{st: st}})
		if err != nil {
			s.logLimited(evSeedFailed, slog.LevelWarn, "seed failed", docAttr(st.name), errAttrDoc(st.name, err))
			return
		}
		if len(seeds) > 0 {
			s.applySeeds(st, seeds)
		}
	}()
}

// callSeed runs the hook, a panic returned as an error.
func (s *Server) callSeed(hook func(context.Context, SeedInfo) ([]Seed, error), info SeedInfo) (seeds []Seed, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("OnSeed panicked: %v", p)
		}
	}()
	return hook(s.seedCtx, info)
}

// applySeeds applies each seed to st if st is still the resident copy and
// the server open, each in its own server write, only into an empty root.
func (s *Server) applySeeds(st *docState, seeds []Seed) {
	if !s.pinResident(st) {
		return
	}
	d := &Document{s: s, st: st}
	defer d.Close()
	for _, seed := range seeds {
		_, err := d.apply(s.seedCtx, "seed", func(txn *doc.TransactionMut) error {
			if !rootEmpty(txn, seed.Root) {
				return nil
			}
			u, _, err := encoding.DecodeUpdate(seed.Update)
			if err != nil {
				return fmt.Errorf("seed of root %q: %w", seed.Root, err)
			}
			return u.Apply(txn)
		})
		if err != nil {
			s.logLimited(evSeedFailed, slog.LevelWarn, "seed failed", docAttr(st.name), errAttrDoc(st.name, err))
		}
	}
}

// pinResident pins st for a server write if it is still the registered
// copy of its document, not closing, and the server open: a seed never
// lands on a copy that was let go, nor reopens the document by name.
func (s *Server) pinResident(st *docState) bool {
	s.docsMu.Lock()
	defer s.docsMu.Unlock()
	if s.closed || s.docs[st.name] != st || st.closing != nil {
		return false
	}
	st.pins++
	st.idleSince = time.Time{}
	st.readOnlyLoad = false
	s.ops.Add(1)
	return true
}

// rootEmpty reports whether no item ever reached the root (yjs:
// Document.isEmpty, !type._start && !type._map.size): a root that is
// absent, or that holds no item, deleted ones included.
func rootEmpty(txn *doc.TransactionMut, name string) bool {
	br := txn.RootBranches()[name]
	return br == nil || (br.Start == nil && len(br.Map) == 0)
}
