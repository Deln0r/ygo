package server

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Deln0r/ygo/internal/memstore"
)

// waitingStore holds every StoreUpdate until release is closed.
type waitingStore struct {
	*memstore.Store
	release chan struct{}
}

func (w *waitingStore) StoreUpdate(ctx context.Context, name string, u []byte) error {
	<-w.release
	return w.Store.StoreUpdate(ctx, name, u)
}

// TestOutbox_Bounded: a document's outbox holds maxOwnChanges changes
// while its goroutine waits on the Store; those past it are dropped and
// counted in one line, and the rest are stored in order.
func TestOutbox_Bounded(t *testing.T) {
	h := &recordsHandler{}
	st := &waitingStore{Store: memstore.New(), release: make(chan struct{})}
	s := New(Options{Store: st, Logger: slog.New(h)})
	defer func() { _ = s.Close(context.Background()) }()
	d := &docState{name: "doc"}
	const extra = 9
	// The goroutine takes the first and waits; the queue then fills.
	s.queueOwnChange(d, []byte{0, 0})
	deadline := time.Now().Add(5 * time.Second)
	for {
		d.outMu.Lock()
		taken := len(d.outQueue) == 0
		d.outMu.Unlock()
		if taken {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the outbox goroutine did not start")
		}
		time.Sleep(time.Millisecond)
	}
	for i := 0; i < maxOwnChanges+extra; i++ {
		s.queueOwnChange(d, []byte{0, 0})
	}
	close(st.release)
	for {
		rows, _ := st.GetUpdates(context.Background(), "doc")
		d.outMu.Lock()
		idle := !d.outRunning
		d.outMu.Unlock()
		if len(rows) == maxOwnChanges+1 && idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d rows stored, outbox idle %v; want %d", len(rows), idle, maxOwnChanges+1)
		}
		time.Sleep(time.Millisecond)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var lines []string
	for _, m := range h.msgs {
		if strings.HasPrefix(m, "own changes dropped") {
			lines = append(lines, m)
		}
	}
	if len(lines) != 1 || lines[0] != "own changes dropped doc=doc dropped=9" {
		t.Fatalf("lines %q, want one counting the %d dropped", lines, extra)
	}
}
