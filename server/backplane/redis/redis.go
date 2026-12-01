// Package redis provides Redis-backed Backplanes for the ygo server, fanning
// document updates and presence between server instances that share a Redis
// deployment, so several servers behind a load balancer converge on the same
// document.
//
// Each satisfies github.com/Deln0r/ygo/server/backplane.Backplane: point every
// instance's server.Options.Backplane at one built from a shared Redis client.
// As with any backplane, a shared Store is still required: foreign updates are
// applied in memory only, not stored again.
//
// Three transports:
//
//   - New: Redis Pub/Sub. Cheap (PUBLISH writes nothing) and at-most-once:
//     what an instance misses while its connection is down, or while Redis
//     drops it as a slow subscriber, is gone. A missed document update parks
//     every later update from the same client on that instance until the
//     document is next loaded from the Store.
//   - NewStreams: one Redis stream per document for its updates and one for
//     its presence. At-least-once for what is still among a stream's last
//     entries (WithMaxLen): a reader that loses its connection resumes where
//     it was; a document's stream is read from its oldest retained entry
//     when the document is loaded, so a fresh copy also gets updates the
//     Store did not take.
//   - NewBoth: both, for moving a running deployment from one to the other
//     (every instance to Both, then every instance to the target). Instances
//     on Pub/Sub and on Streams do not see each other.
//
// Every subscription delivers through its own lane: a goroutine calls the
// handler one update at a time, so a slow document never holds another, and
// reading from Redis never waits for a handler. A lane that falls behind
// merges its queued document updates into one (updates are V1 and merge
// without loss) and keeps only the latest queued presence update.
//
// Payloads follow the ygo server's backplane framing: one kind byte (0 a
// document update, 1 a presence update) and the bytes. Streams keeps the two
// kinds in separate streams, so they are delivered in publish order per kind.
//
// This is a separate Go module so the ygo core stays dependency-free.
package redis

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// ErrClosed is returned by a Backplane after Close.
var ErrClosed = errors.New("redis backplane: closed")

// The ygo server's backplane framing: the first byte of a payload.
const (
	kindDocument  byte = 0
	kindAwareness byte = 1
)

const (
	// DefaultChannelPrefix prefixes Pub/Sub channels.
	DefaultChannelPrefix = "ygo:bp:"
	// DefaultStreamPrefix is the hash tag of stream keys ({ygo:bps}).
	DefaultStreamPrefix = "ygo:bps"

	originLen = 16
)

type options struct {
	prefix           string
	logger           *slog.Logger
	laneCap          int
	publishQueue     int
	drainTimeout     time.Duration
	subscribeTimeout time.Duration
	// Streams.
	maxLen          int64
	awarenessMaxLen int64
	keyTTL          time.Duration
	awarenessMaxAge time.Duration
	readers         int
	readBlock       time.Duration
}

func defaultOptions(prefix string) options {
	return options{
		prefix:           prefix,
		logger:           slog.Default(),
		laneCap:          256,
		publishQueue:     1024,
		drainTimeout:     time.Second,
		subscribeTimeout: 10 * time.Second,
		maxLen:           4096,
		awarenessMaxLen:  64,
		keyTTL:           10 * time.Minute,
		awarenessMaxAge:  30 * time.Second,
		readers:          4,
		readBlock:        250 * time.Millisecond,
	}
}

// Option configures a Backplane.
type Option func(*options)

// WithPrefix sets the Pub/Sub channel prefix (default DefaultChannelPrefix)
// or, for Streams, the hash tag of its keys (default DefaultStreamPrefix,
// without braces). Every instance sharing documents must use the same one;
// deployments sharing one Redis use different ones.
func WithPrefix(p string) Option { return func(o *options) { o.prefix = p } }

// WithLogger sets where failures are logged (default slog.Default()).
func WithLogger(l *slog.Logger) Option { return func(o *options) { o.logger = l } }

// WithLaneCap sets how many document updates a subscription may have queued
// before they are merged into one (default 256).
func WithLaneCap(n int) Option { return func(o *options) { o.laneCap = n } }

// WithPublishQueue sets how many publishes may wait to be sent (default
// 1,024); Publish waits for room past it.
func WithPublishQueue(n int) Option { return func(o *options) { o.publishQueue = n } }

// WithMaxLen sets how many entries a document's stream keeps (default 4,096,
// trimmed approximately): the window within which Streams delivers at least
// once.
func WithMaxLen(n int64) Option { return func(o *options) { o.maxLen = n } }

// WithAwarenessMaxLen sets how many entries a presence stream keeps (default
// 64).
func WithAwarenessMaxLen(n int64) Option { return func(o *options) { o.awarenessMaxLen = n } }

// WithKeyTTL sets how long a stream key lives after its last write (default
// 10 minutes): streams of documents no one writes go away.
func WithKeyTTL(d time.Duration) Option { return func(o *options) { o.keyTTL = d } }

// WithReaders sets how many goroutines read the streams of this instance's
// documents (default 4); each holds one connection while it reads.
func WithReaders(n int) Option { return func(o *options) { o.readers = n } }

// WithReadBlock sets how long a reader waits in one read when nothing comes
// (default and maximum 250 ms, minimum 1 ms). A waiting read cannot be
// interrupted, so it also bounds how long Close waits for the readers.
func WithReadBlock(d time.Duration) Option { return func(o *options) { o.readBlock = d } }

func newOrigin() []byte {
	b := make([]byte, originLen)
	_, _ = rand.Read(b)
	return b
}

// encodeName maps a document name to a token no other name maps to and that
// holds no character Redis or a key scheme treats specially.
func encodeName(doc string) string {
	if doc == "" {
		// Any non-empty name encodes to two characters or more.
		return "_"
	}
	return base64.RawURLEncoding.EncodeToString([]byte(doc))
}

// Stats counts what a Backplane did since it was built.
type Stats struct {
	Published     uint64 // updates sent to Redis
	PublishErrors uint64 // sends that failed (the update is not retried)
	Delivered     uint64 // updates handed to a subscription's handler
	OwnSkipped    uint64 // this instance's own updates read back and skipped
	// Coalesced counts queued document updates merged into others because a
	// lane fell behind; AwarenessSuperseded, queued presence updates replaced
	// by a newer one. Both are routine on a busy document.
	Coalesced           uint64
	AwarenessSuperseded uint64
	// HardDrops counts document updates dropped because a lane past four
	// times its cap could not merge them: data lost, alert on any.
	HardDrops uint64
	// Reconnects counts Pub/Sub connections lost and re-established (what
	// was published meanwhile is lost); ReadErrors, failed stream reads
	// (retried from the same position).
	Reconnects uint64
	ReadErrors uint64
	// Gaps counts document streams found trimmed past a reader's position
	// (updates lost to that subscription); StaleAwareness, presence entries
	// skipped as older than 30 s.
	Gaps           uint64
	StaleAwareness uint64
}

type counters struct {
	published, publishErrors, delivered, ownSkipped, coalesced, superseded,
	hardDrops, reconnects, readErrors, gaps, staleAwareness atomic.Uint64
}

func (c *counters) snapshot() Stats {
	return Stats{
		Published: c.published.Load(), PublishErrors: c.publishErrors.Load(),
		Delivered: c.delivered.Load(), OwnSkipped: c.ownSkipped.Load(),
		Coalesced: c.coalesced.Load(), AwarenessSuperseded: c.superseded.Load(),
		HardDrops: c.hardDrops.Load(), Reconnects: c.reconnects.Load(),
		ReadErrors: c.readErrors.Load(), Gaps: c.gaps.Load(),
		StaleAwareness: c.staleAwareness.Load(),
	}
}

func validateClient(rdb redis.UniversalClient) error {
	if rdb == nil {
		return errors.New("redis backplane: nil client")
	}
	if cc, ok := rdb.(*redis.ClusterClient); ok {
		o := cc.Options()
		if o.ReadOnly || o.RouteByLatency || o.RouteRandomly {
			// Reads from replicas see stale streams and presence tails.
			return errors.New("redis backplane: a cluster client must read from primaries (ReadOnly, RouteByLatency and RouteRandomly off)")
		}
	}
	return nil
}

func validatePrefix(p string) error {
	switch {
	case p == "":
		return errors.New("redis backplane: empty prefix")
	case strings.ContainsAny(p, "{}"):
		return errors.New("redis backplane: the prefix may not hold braces (it becomes the keys' hash tag)")
	}
	return nil
}

// publisher sends queued publishes on its own goroutine, so a Redis that
// does not answer never holds a caller past its context or Close.
type publisher struct {
	ch     chan pubItem
	closed chan struct{}
	done   chan struct{}
	cancel context.CancelFunc
	drain  time.Duration
}

type pubItem struct {
	target  string
	payload []byte
	maxLen  int64 // Streams: the stream's entry bound
}

func startPublisher(o options, stats *counters, send func(ctx context.Context, it pubItem) error) *publisher {
	ctx, cancel := context.WithCancel(context.Background())
	p := &publisher{
		ch:     make(chan pubItem, o.publishQueue),
		closed: make(chan struct{}),
		done:   make(chan struct{}),
		cancel: cancel,
		drain:  o.drainTimeout,
	}
	go func() {
		defer close(p.done)
		for {
			select {
			case it := <-p.ch:
				if err := send(ctx, it); err != nil {
					stats.publishErrors.Add(1)
					o.logger.Warn("redis backplane: publish failed", "target", it.target, "err", err)
				} else {
					stats.published.Add(1)
				}
			case <-ctx.Done():
				return
			case <-p.closed:
				// Send what is queued until it is empty or the drain window
				// ends (cancel stops the goroutine then).
				for {
					select {
					case it := <-p.ch:
						if err := send(ctx, it); err != nil {
							stats.publishErrors.Add(1)
						} else {
							stats.published.Add(1)
						}
					default:
						return
					}
				}
			}
		}
	}()
	return p
}

func (p *publisher) publish(ctx context.Context, it pubItem) error {
	select {
	case <-p.closed:
		return ErrClosed
	default:
	}
	select {
	case p.ch <- it:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-p.closed:
		return ErrClosed
	}
}

// close stops intake and waits for the queue to drain within the drain
// window; a send stuck on a silent network is left to the client's own
// timeouts.
func (p *publisher) close() {
	close(p.closed)
	select {
	case <-p.done:
	case <-time.After(p.drain):
	}
	p.cancel()
}
