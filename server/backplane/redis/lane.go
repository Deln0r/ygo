package redis

import (
	"log/slog"
	"sync"

	ygo "github.com/Deln0r/ygo"
)

// lane delivers one subscription's updates: a goroutine calls the handler
// one update at a time, in the order they came per kind, and push never
// waits for it. Past cap queued document updates are merged into one; a
// payload that is not a V1 update is dropped then; if the valid ones still
// do not merge, merging stops until the lane drains, and past four times
// cap the oldest is dropped. Queued presence updates are merged per client,
// the latest state of each kept.
type lane struct {
	handler func([]byte)
	cap     int
	stats   *counters
	logger  *slog.Logger

	mu      sync.Mutex
	docs    [][]byte
	aware   []byte
	noMerge bool // the queued updates did not merge; wait for the lane to drain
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
		if l.aware == nil {
			l.aware = payload
		} else if merged, ok := mergeAwareness(l.aware[1:], payload[1:]); ok {
			l.stats.merged.Add(1)
			l.aware = append([]byte{kindAwareness}, merged...)
		} else {
			// Not a well-formed presence update: the newer one wins.
			l.stats.merged.Add(1)
			l.aware = payload
		}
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
	if !l.noMerge {
		updates := make([][]byte, 0, len(l.docs))
		for _, d := range l.docs {
			updates = append(updates, d[min(1, len(d)):])
		}
		if merged, err := ygo.MergeUpdates(updates); err == nil {
			l.stats.coalesced.Add(uint64(len(l.docs) - 1))
			l.docs = [][]byte{append([]byte{kindDocument}, merged...)}
			return
		}
		// Find what is not an update at all and drop it, then try once more.
		kept := l.docs[:0]
		updates = updates[:0]
		for _, d := range l.docs {
			if len(d) < 2 || d[0] != kindDocument || ygo.ValidateUpdate(d[1:]) != nil {
				l.stats.hardDrops.Add(1)
				l.logger.Error("redis backplane: dropped a payload that is not a V1 document update")
				continue
			}
			kept = append(kept, d)
			updates = append(updates, d[1:])
		}
		l.docs = kept
		if len(updates) > 0 {
			if merged, err := ygo.MergeUpdates(updates); err == nil {
				l.stats.coalesced.Add(uint64(len(l.docs) - 1))
				l.docs = [][]byte{append([]byte{kindDocument}, merged...)}
				return
			}
		}
		l.noMerge = true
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
			l.docs, l.aware, l.noMerge = nil, nil, false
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
