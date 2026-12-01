package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deln0r/ygo/internal/memstore"
)

type recordsHandler struct {
	mu   sync.Mutex
	msgs []string
}

func (h *recordsHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordsHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool {
		b.WriteString(" " + a.Key + "=" + a.Value.String())
		return true
	})
	h.mu.Lock()
	h.msgs = append(h.msgs, b.String())
	h.mu.Unlock()
	return nil
}
func (h *recordsHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordsHandler) WithGroup(string) slog.Handler      { return h }

// TestLog_ZeroServer: a zero Server logs through slog.Default and limits
// its lines; a conn without a server does not log.
func TestLog_ZeroServer(t *testing.T) {
	h := &recordsHandler{}
	prev, w, flags, prefix := slog.Default(), log.Writer(), log.Flags(), log.Prefix()
	slog.SetDefault(slog.New(h))
	defer func() {
		slog.SetDefault(prev)
		log.SetOutput(w)
		log.SetFlags(flags)
		log.SetPrefix(prefix)
	}()
	var s Server
	s.logLimited(evPublish, slog.LevelWarn, "one")
	s.logLimited(evPublish, slog.LevelWarn, "two")
	if len(h.msgs) != 1 || h.msgs[0] != "one" {
		t.Fatalf("%q", h.msgs)
	}
	(&conn{queue: newSendQueue(1, 1, time.Second)}).logSlowClose(causeQueueFull, nil)
}

// TestLog_SlowClosesLimited: too-slow closes are limited per cause.
func TestLog_SlowClosesLimited(t *testing.T) {
	h := &recordsHandler{}
	s := &Server{opts: Options{Logger: slog.New(h)}, testNow: func() int64 { return 1 }}
	c := &conn{server: s, idForLog: "ws-1", queue: newSendQueue(1, 1, time.Second)}
	for i := 0; i < 3; i++ {
		c.logSlowClose(causeQueueFull, nil)
		c.logSlowClose(causeQueueStalled, nil)
	}
	if len(h.msgs) != 2 {
		t.Fatalf("%q", h.msgs)
	}
}

// TestLog_ErrBounded: a document name in an error is cut as doc is, and
// the error is bounded.
func TestLog_ErrBounded(t *testing.T) {
	name := strings.Repeat("n", 5000)
	got := errAttrDoc(name, fmt.Errorf("load %q: %w; again %s", name, errors.New("boom"), name)).Value.String()
	if strings.Contains(got, strings.Repeat("n", 300)) || len(got) > maxLoggedErr+40 {
		t.Fatalf("%d bytes: %.200q", len(got), got)
	}
	if !strings.Contains(got, "boom") {
		t.Fatalf("%q", got)
	}
	if got := errAttr(errors.New(strings.Repeat("e", 5000))).Value.String(); len(got) > maxLoggedErr+40 {
		t.Fatalf("%d bytes", len(got))
	}
	if got := errAttrDoc("doc", errors.New(strings.Repeat("e", 5000))).Value.String(); len(got) > maxLoggedErr+40 {
		t.Fatalf("errAttrDoc: %d bytes", len(got))
	}
}

// TestLog_OneVersionLinePerSweep: three documents failing in one sweep give
// one line.
func TestLog_OneVersionLinePerSweep(t *testing.T) {
	h := &recordsHandler{}
	s := &Server{opts: Options{Logger: slog.New(h), VersionInterval: time.Hour}}
	for _, name := range []string{"a", "b", "c"} {
		s.markVersionDirty(name)
	}
	// Nothing is stored: every save fails (persist.ErrUnknownDocument).
	s.sweepVersions(context.Background(), memstore.New())
	if len(h.msgs) != 1 || !strings.Contains(h.msgs[0], "failed=3") {
		t.Fatalf("%q", h.msgs)
	}
}

// TestLog_SocketWithoutDocument: the Hocuspocus socket's writer closes it
// without a document: the line names the socket, not a document.
func TestLog_SocketWithoutDocument(t *testing.T) {
	h := &recordsHandler{}
	s := &Server{opts: Options{Logger: slog.New(h)}}
	c := &conn{server: s, idForLog: "hp-7", queue: newSendQueue(1, 1, time.Second)}
	c.logSlowClose(causeQueueStalled, nil)
	if len(h.msgs) != 1 || h.msgs[0] != "connection closed: too slow conn=hp-7 transport=hocuspocus cause=send queue stalled" {
		t.Fatalf("%q", h.msgs)
	}
}

func TestLog_Name(t *testing.T) {
	if got := logName(strings.Repeat("a", 256)); got != strings.Repeat("a", 256) {
		t.Fatal(got)
	}
	got := logName(strings.Repeat("a", 255) + "é" + "b")
	if got != strings.Repeat("a", 255)+"... (258 bytes)" {
		t.Fatalf("%q", got)
	}
}

// TestLog_LimiterConcurrent: under concurrent failures one line goes out per
// second and every skipped line is counted on the next.
func TestLog_LimiterConcurrent(t *testing.T) {
	h := &recordsHandler{}
	s := &Server{opts: Options{Logger: slog.New(h)}}
	var mu sync.Mutex
	now := int64(1)
	s.testNow = func() int64 { mu.Lock(); defer mu.Unlock(); return now }
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 125; i++ {
				s.logLimited(evNotStored, slog.LevelError, "x")
			}
		}()
	}
	wg.Wait()
	mu.Lock()
	now += int64(time.Second)
	mu.Unlock()
	s.logLimited(evNotStored, slog.LevelError, "x")
	// Only the total over the lines is exact (a loser may count itself
	// before the winner reads the count).
	total := 0
	for _, m := range h.msgs {
		var k int
		if _, err := fmt.Sscanf(m, "x suppressed=%d", &k); err == nil {
			total += k
		}
	}
	if len(h.msgs) != 2 || total != 999 {
		t.Fatalf("%q", h.msgs)
	}
}

// TestLog_LimiterOneWinner: goroutines that all saw the slot free write one
// line between them; the next carries the others.
func TestLog_LimiterOneWinner(t *testing.T) {
	h := &recordsHandler{}
	s := &Server{opts: Options{Logger: slog.New(h)}}
	const n = 8
	var arrived sync.WaitGroup
	arrived.Add(n)
	release := make(chan struct{})
	s.testNow = func() int64 {
		arrived.Done()
		<-release
		return 1
	}
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.logLimited(evNotStored, slog.LevelError, "x")
		}()
	}
	arrived.Wait() // every goroutine has read the slot as free
	close(release)
	wg.Wait()
	if len(h.msgs) != 1 {
		t.Fatalf("%d lines, want 1: %q", len(h.msgs), h.msgs)
	}
	s.testNow = func() int64 { return 1 + int64(time.Second) }
	s.logLimited(evNotStored, slog.LevelError, "x")
	if len(h.msgs) != 2 {
		t.Fatalf("%q", h.msgs)
	}
	// A loser may count itself before the winner reads the count: only the
	// total over the lines is exact.
	total := 0
	for _, m := range h.msgs {
		var k int
		if _, err := fmt.Sscanf(m, "x suppressed=%d", &k); err == nil {
			total += k
		}
	}
	if total != n-1 {
		t.Fatalf("suppressed %d in total, want %d: %q", total, n-1, h.msgs)
	}
}

// TestLog_LoadFailedSkipsAnEndedRequest: a load that failed after its
// request ended is not logged, whatever the error.
func TestLog_LoadFailedSkipsAnEndedRequest(t *testing.T) {
	h := &recordsHandler{}
	s := &Server{opts: Options{Logger: slog.New(h)}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.logLoadFailed(ctx, transportWS, "doc", errors.New("driver: interrupted"))
	s.logLoadFailed(context.Background(), transportWS, "doc", errDocClosing)
	if len(h.msgs) != 0 {
		t.Fatalf("%q", h.msgs)
	}
	s.logLoadFailed(context.Background(), transportWS, "doc", errors.New("disk"))
	if len(h.msgs) != 1 {
		t.Fatalf("%q", h.msgs)
	}
}

// TestLog_EndCause: a failed write names the end whichever goroutine
// noticed first; a server close is not a release.
func TestLog_EndCause(t *testing.T) {
	c := &conn{queue: newSendQueue(1, 1, time.Second)}
	c.writeErr = errors.New("i/o timeout")
	if got := c.endCause(causeReleased); got != "write failed" {
		t.Fatalf("release first: %q", got)
	}
	if got := c.endCause(causeNone); got != "write failed" {
		t.Fatalf("no cause yet: %q", got)
	}
	c.writeErr = nil
	if got := c.endCause(causeServerClose); got != "closed by the server" {
		t.Fatalf("%q", got)
	}
	if got := c.endCause(causeQueueFull); got != "send queue full" {
		t.Fatalf("%q", got)
	}
}
