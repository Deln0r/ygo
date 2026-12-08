package webhook

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// clock is the time the debounce and the retries go by; tests replace it.
type clock interface {
	now() time.Time
	afterFunc(d time.Duration, f func()) stopper
}

type stopper interface{ Stop() bool }

type realClock struct{}

func (realClock) now() time.Time { return time.Now() }

func (realClock) afterFunc(d time.Duration, f func()) stopper { return time.AfterFunc(d, f) }

// The lines the webhook writes, each limited to one a second, with the
// count of those skipped (as the server limits its own).
const (
	lineFailed = iota
	lineNotWritten
	lineContext
	lineRefused
	lineNotSeeded
	numLines
)

const logEvery = time.Second

type limiter struct {
	last       atomic.Int64 // unix nanoseconds of the last line, 0: none
	suppressed atomic.Int64
}

func (w *Webhook) logf(line int, level slog.Level, msg string, d *delivery, attrs ...slog.Attr) {
	l := &w.limiters[line]
	now := time.Now().UnixNano()
	if last := l.last.Load(); last != 0 && now-last < int64(logEvery) {
		l.suppressed.Add(1)
		return
	}
	l.last.Store(now)
	base := []slog.Attr{slog.String("event", string(d.event)), slog.String("doc", cut(d.doc, 256))}
	if n := l.suppressed.Swap(0); n > 0 {
		base = append(base, slog.Int64("suppressed", n))
	}
	w.log.LogAttrs(context.Background(), level, msg, append(base, attrs...)...)
}

// cut shortens a document name a client chose for a log line.
func cut(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && s[max]&0xC0 == 0x80 {
		max--
	}
	return s[:max] + "..."
}
