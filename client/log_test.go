package client_test

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo/client"
	"github.com/Deln0r/ygo/internal/memstore"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
)

type logLine struct {
	level slog.Level
	msg   string
	err   string
}

type logCapture struct {
	mu    sync.Mutex
	lines []logLine
}

func (h *logCapture) Enabled(context.Context, slog.Level) bool { return true }
func (h *logCapture) Handle(_ context.Context, r slog.Record) error {
	l := logLine{level: r.Level, msg: r.Message}
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "err" {
			l.err = a.Value.String()
		}
		return true
	})
	h.mu.Lock()
	h.lines = append(h.lines, l)
	h.mu.Unlock()
	return nil
}
func (h *logCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *logCapture) WithGroup(string) slog.Handler      { return h }

func (h *logCapture) all() []logLine {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]logLine(nil), h.lines...)
}

// wait returns the first line whose err contains part.
func (h *logCapture) wait(t *testing.T, part string) logLine {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, l := range h.all() {
			if strings.Contains(l.err, part) {
				return l
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no line with %q: %v", part, h.all())
	return logLine{}
}

// noOnError routes the client's errors to h.
func noOnError(h *logCapture) func(*client.Options) {
	return func(o *client.Options) {
		o.OnError = nil
		o.Logger = slog.New(h)
	}
}

// TestLog_DialErrorsAtDebugWithoutSecrets: without OnError a failed dial is
// a Debug line, and the URL in it carries no credentials or query.
func TestLog_DialErrorsAtDebugWithoutSecrets(t *testing.T) {
	h := &logCapture{}
	c, err := client.New(client.Options{
		URL: "ws://user:pw@127.0.0.1:1/collab?token=SECRET-4711", DocName: "doc", Logger: slog.New(h),
		MinBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	l := h.wait(t, "client: dial")
	if l.level != slog.LevelDebug || l.msg != "client error" {
		t.Fatalf("%+v", l)
	}
	for _, s := range []string{"pw", "SECRET", "user:"} {
		if strings.Contains(l.err, s) {
			t.Fatalf("%q in %q", s, l.err)
		}
	}
	if !strings.Contains(l.err, "client: dial ws://127.0.0.1:1/collab?(query removed): ") {
		t.Fatalf("err %q", l.err)
	}
}

// TestLog_OnErrorTakesPrecedence: with OnError set nothing is logged.
func TestLog_OnErrorTakesPrecedence(t *testing.T) {
	h := &logCapture{}
	var got atomic.Int32
	c, err := client.New(client.Options{
		URL: "ws://127.0.0.1:1", DocName: "doc", Logger: slog.New(h),
		OnError:    func(error) { got.Add(1) },
		MinBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "OnError", func() bool { return got.Load() > 0 })
	_ = c.Close()
	if lines := h.all(); len(lines) != 0 {
		t.Fatalf("logged with OnError set: %v", lines)
	}
}

// TestLog_RefusedUpdateAndTokenRefresh: a refused update and a failed token
// refresh are Warn lines.
func TestLog_RefusedUpdateAndTokenRefresh(t *testing.T) {
	h := &logCapture{}
	f := newFakeHocus(t)
	c, _ := hocusClient(t, f, func(o *client.Options) {
		noOnError(h)(o)
		o.Token = "ro"
	}, nil)
	waitFor(t, "read-only scope", func() bool { return c.Scope() == "readonly" })
	m := mapOf(c)
	txn := c.Doc().WriteTxn()
	m.Set(txn, "x", "1")
	txn.Commit()
	if l := h.wait(t, client.ErrUpdateRefused.Error()); l.level != slog.LevelWarn {
		t.Fatalf("%+v", l)
	}

	// The server asks for the token again; the function fails the second
	// time.
	h2 := &logCapture{}
	f2 := newFakeHocus(t)
	var once atomic.Bool
	f2.afterSync = func(conn *websocket.Conn) {
		if once.CompareAndSwap(false, true) {
			f2.send(context.Background(), conn, "doc", syncpkg.EncodeAuthToken(""))
		}
	}
	var calls atomic.Int32
	hocusClient(t, f2, func(o *client.Options) {
		noOnError(h2)(o)
		o.TokenFunc = func(context.Context) (string, error) {
			if calls.Add(1) > 1 {
				return "", errors.New("token service down")
			}
			return "t", nil
		}
	}, nil)
	if l := h2.wait(t, "token service down"); l.level != slog.LevelWarn {
		t.Fatalf("%+v", l)
	}
}

// failingLocal is a local store whose reads or writes fail.
type failingLocal struct {
	*memstore.Store
	failGet, failStore bool
}

func (s *failingLocal) GetUpdates(ctx context.Context, name string) ([][]byte, error) {
	if s.failGet {
		return nil, errors.New("local read broken")
	}
	return s.Store.GetUpdates(ctx, name)
}

func (s *failingLocal) StoreUpdate(ctx context.Context, name string, u []byte) error {
	if s.failStore {
		return errors.New("local disk full")
	}
	return s.Store.StoreUpdate(ctx, name, u)
}

// TestLog_LocalPersistence: local store failures are Warn lines.
func TestLog_LocalPersistence(t *testing.T) {
	for _, tc := range []struct {
		store *failingLocal
		want  string
	}{
		{&failingLocal{Store: memstore.New(), failGet: true}, "local read broken"},
		{&failingLocal{Store: memstore.New(), failStore: true}, "local disk full"},
	} {
		h := &logCapture{}
		f := newFakeHocus(t)
		c, _ := hocusClient(t, f, func(o *client.Options) {
			noOnError(h)(o)
			o.LocalStore = tc.store
		}, nil)
		m := mapOf(c)
		txn := c.Doc().WriteTxn()
		m.Set(txn, "x", "1")
		txn.Commit()
		if l := h.wait(t, tc.want); l.level != slog.LevelWarn {
			t.Fatalf("%+v", l)
		}
	}
}

// TestLog_NilLoggerUsesTheDefault: without OnError or Logger the lines go
// to slog.Default(), read at each line.
func TestLog_NilLoggerUsesTheDefault(t *testing.T) {
	h := &logCapture{}
	prev, w, flags, prefix := slog.Default(), log.Writer(), log.Flags(), log.Prefix()
	slog.SetDefault(slog.New(h))
	defer func() {
		slog.SetDefault(prev)
		log.SetOutput(w)
		log.SetFlags(flags)
		log.SetPrefix(prefix)
	}()
	f := newFakeHocus(t)
	c, _ := hocusClient(t, f, func(o *client.Options) {
		o.OnError = nil
		o.Token = "ro"
	}, nil)
	waitFor(t, "read-only scope", func() bool { return c.Scope() == "readonly" })
	m := mapOf(c)
	txn := c.Doc().WriteTxn()
	m.Set(txn, "x", "1")
	txn.Commit()
	h.wait(t, client.ErrUpdateRefused.Error())
}

// TestLog_BadSyncFrameAtDebug: a sync frame from the server that does not
// apply is a Debug line.
func TestLog_BadSyncFrameAtDebug(t *testing.T) {
	h := &logCapture{}
	f := newFakeHocus(t)
	var once atomic.Bool
	f.afterSync = func(conn *websocket.Conn) {
		if once.CompareAndSwap(false, true) {
			f.send(context.Background(), conn, "doc", syncpkg.EncodeSyncUpdate([]byte{255}))
		}
	}
	hocusClient(t, f, noOnError(h), nil)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, l := range h.all() {
			if l.level == slog.LevelDebug && l.msg == "client error" && l.err != "" {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no Debug line: %v", h.all())
}
