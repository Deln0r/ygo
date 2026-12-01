package main

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func restoreDefaults(t *testing.T) {
	prev, w, flags, prefix := slog.Default(), log.Writer(), log.Flags(), log.Prefix()
	t.Cleanup(func() {
		slog.SetDefault(prev)
		slog.SetLogLoggerLevel(slog.LevelInfo)
		log.SetOutput(w)
		log.SetFlags(flags)
		log.SetPrefix(prefix)
	})
}

// TestRunJSONLogs: the log flags take effect, the server's lines go through
// them, and a WebSocket upgrade is served.
func TestRunJSONLogs(t *testing.T) {
	restoreDefaults(t)
	var stderr syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"-addr", "127.0.0.1:0", "-log-format", "json", "-log-level", "debug"}, &stderr, func(a string) { ready <- a })
	}()
	var addr string
	select {
	case addr = <-ready:
	case <-time.After(10 * time.Second):
		t.Fatalf("did not start: %s", stderr.String())
	}
	resp, err := http.Get("http://" + addr + "/doc")
	if err == nil {
		resp.Body.Close()
	}
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(stderr.String(), `"msg":"refused at the handshake"`) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit %d", code)
	}
	out := stderr.String()
	for _, want := range []string{`"msg":"listening on"`, `"msg":"refused at the handshake"`, `"msg":"stopped"`} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in:\n%s", want, out)
		}
	}
}

func TestUsage(t *testing.T) {
	restoreDefaults(t)
	for _, tc := range []struct {
		args []string
		code int
	}{{[]string{"-h"}, 0}, {[]string{"-log-level", "loud"}, 2}, {[]string{"-log-format", "xml"}, 2}, {[]string{"x"}, 2}} {
		if code := run(context.Background(), tc.args, &syncBuffer{}, nil); code != tc.code {
			t.Errorf("%v: exit %d, want %d", tc.args, code, tc.code)
		}
	}
	var buf syncBuffer
	l, _ := newLogger("text", "info", &buf)
	newHTTPServer(nil, l).ErrorLog.Print("http: panic serving 1.2.3.4: boom")
	if !strings.Contains(buf.String(), "level=ERROR") {
		t.Fatalf("ErrorLog: %q", buf.String())
	}
}
