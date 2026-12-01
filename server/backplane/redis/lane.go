package redis

import (
	"log/slog"
	"sync"

	ygo "github.com/Deln0r/ygo"
)

// lane delivers one subscription's updates: a goroutine calls the handler
// one update at a time, in the order they came per kind, and push never
// waits for it. Past cap queued document updates are merged into one; past
// four times cap, if they cannot be merged (malformed), the oldest is
// dropped. A queued presence update is replaced by a newer one.
type lane struct {
	handler func([]byte)
	cap     int
	stats   *counters
	logger  *slog.Logger

	mu      sync.Mutex
	docs    [][]byte
	aware   []byte
	closed  bool
	signal  chan struct{}
	stopped chan struct{}
}

func newLane(handler func([]byte), o options, stats *counters) *lane {
	l := &lane{
		handler: handler,
		cap:     max(o.laneCap, 1),
		stats:   stats,
		logger:  o.logger,
		signal:  make(chan struct{}, 1),
		stopped: make(chan struct{}),
	}
	go l.run()
	return l
}

func (l *lane) push(payload []byte) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	if len(payload) > 0 && payload[0] == kindAwareness {
		if l.aware != nil {
			l.stats.superseded.Add(1)
		}
		l.aware = payload
	} else {
		l.docs = append(l.docs, payload)
		if len(l.docs) > l.cap {
			l.coalesceLocked()
		}
	}
	// Under the lock: close closes signal under it too.
	select {
	case l.signal <- struct{}{}:
	default:
	}
	l.mu.Unlock()
}

// coalesceLocked merges the queued document updates into one.
func (l *lane) coalesceLocked() {
	updates := make([][]byte, 0, len(l.docs))
	for _, d := range l.docs {
		if len(d) < 2 || d[0] != kindDocument {
			updates = nil
			break
		}
		updates = append(updates, d[1:])
	}
	if updates != nil {
		if merged, err := ygo.MergeUpdates(updates); err == nil {
			l.stats.coalesced.Add(uint64(len(l.docs) - 1))
			l.docs = [][]byte{append([]byte{kindDocument}, merged...)}
			return
		}
	}
	if len(l.docs) > 4*l.cap {
		l.stats.hardDrops.Add(1)
		l.logger.Error("redis backplane: dropped a document update a lagging subscription could not merge")
		l.docs = l.docs[1:]
	}
}

func (l *lane) run() {
	defer close(l.stopped)
	for range l.signal {
		for {
			l.mu.Lock()
			if l.closed {
				l.mu.Unlock()
				return
			}
			docs, aware := l.docs, l.aware
			l.docs, l.aware = nil, nil
			l.mu.Unlock()
			if len(docs) == 0 && aware == nil {
				break
			}
			for _, d := range docs {
				if l.isClosed() {
					return
				}
				l.handler(d)
				l.stats.delivered.Add(1)
			}
			if aware != nil && !l.isClosed() {
				l.handler(aware)
				l.stats.delivered.Add(1)
			}
		}
	}
}

func (l *lane) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// close stops the lane after the handler call in progress; queued updates
// are dropped. It does not wait for that call.
func (l *lane) close() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	l.docs, l.aware = nil, nil
	close(l.signal)
	l.mu.Unlock()
}
