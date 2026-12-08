package server_test

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Deln0r/ygo/internal/memstore"
	"github.com/Deln0r/ygo/server"
	"github.com/Deln0r/ygo/server/backplane"
)

// overlapBackplane flags two Close calls running at once: a Backplane may
// be closed more than once, not from two goroutines together.
type overlapBackplane struct {
	backplane.Backplane
	active, calls atomic.Int32
	overlapped    atomic.Bool
}

func (b *overlapBackplane) Close() error {
	b.calls.Add(1)
	if b.active.Add(1) > 1 {
		b.overlapped.Store(true)
	}
	time.Sleep(2 * time.Millisecond)
	b.active.Add(-1)
	return b.Backplane.Close()
}

// flushGateStore holds the first Flush of name once armed until released,
// and counts the flushes of every name.
type flushGateStore struct {
	*memstore.Store
	name    string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	armed   atomic.Bool
	mu      sync.Mutex
	flushes map[string]int
}

func (s *flushGateStore) Flush(ctx context.Context, docName string) error {
	s.mu.Lock()
	s.flushes[docName]++
	s.mu.Unlock()
	if docName == s.name && s.armed.Load() {
		s.once.Do(func() {
			close(s.entered)
			<-s.release
		})
	}
	return s.Store.Flush(ctx, docName)
}

func (s *flushGateStore) count(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flushes[name]
}

func newFlushGate(t *testing.T, name string) *flushGateStore {
	t.Helper()
	mem, err := memstore.Open(filepath.Join(t.TempDir(), "rooms.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mem.Close() })
	return &flushGateStore{Store: mem, name: name, entered: make(chan struct{}), release: make(chan struct{}), flushes: map[string]int{}}
}

// TestClose_Concurrent: Close calls that overlap, with every loop Close
// stops running (versioning, the awareness and idle sweeps) and a
// Backplane, all return without a panic (a stop channel closed twice) and
// close the Backplane one at a time, while a CloseDocument admitted before
// them is still flushing; that CloseDocument completes.
func TestClose_Concurrent(t *testing.T) {
	for round := 0; round < 20; round++ {
		store := newFlushGate(t, "doc")
		hub := backplane.NewMemory()
		bp := &overlapBackplane{Backplane: hub.Conn()}
		srv := server.New(server.Options{
			Store:            store,
			Backplane:        bp,
			VersionInterval:  time.Hour,
			AwarenessTimeout: time.Hour,
			DocIdleTimeout:   time.Hour,
		})
		d, err := srv.OpenDocument(context.Background(), "doc")
		if err != nil {
			t.Fatal(err)
		}
		d.Close() // parks it, with a flush of its own
		store.armed.Store(true)
		closed := make(chan error, 1)
		go func() { closed <- srv.CloseDocument(context.Background(), "doc", true) }()
		<-store.entered // CloseDocument is in its final flush
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = srv.Close(context.Background())
			}()
		}
		time.Sleep(time.Millisecond)
		close(store.release)
		wg.Wait()
		if err := <-closed; err != nil {
			t.Fatalf("CloseDocument admitted before Close: %v", err)
		}
		if bp.overlapped.Load() {
			t.Fatal("two Backplane Close calls ran at once")
		}
		if bp.calls.Load() == 0 {
			t.Fatal("the Backplane was not closed")
		}
		_ = hub.Close()
	}
}

// TestClose_SequentialFlushesAgain: Close is not run once and cached: a
// document still held by a live connection after a Close is flushed again
// by the next one.
func TestClose_SequentialFlushesAgain(t *testing.T) {
	store := newFlushGate(t, "")
	srv := server.New(server.Options{Store: store})
	hs := httptest.NewServer(srv.Handler())
	defer hs.Close()
	c := dialClient(t, "ws"+strings.TrimPrefix(hs.URL, "http"), "live", 1)
	defer c.close()
	pushItem(t, c, "items", "x")
	waitSeed(t, "the item to be resident", func() bool { return srv.Stats().Documents == 1 })
	if err := srv.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := store.count("live")
	if err := srv.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if first == 0 || store.count("live") <= first {
		t.Errorf("flushes of the live document: %d after the first Close, %d after the second", first, store.count("live"))
	}
}
