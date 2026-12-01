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
// without loss) and merges its queued presence updates per client, keeping
// each client's latest state.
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
	"encoding/binary"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// ErrClosed is returned by a Backplane after Close.
var ErrClosed = errors.New("redis backplane: closed")

// ErrQueueFull is returned by Publish when its queue is full: Redis has been
// unreachable or slow for that many updates.
var ErrQueueFull = errors.New("redis backplane: publish queue full")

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
	// Pub/Sub health: an idle connection is pinged every healthEvery and
	// rebuilt when nothing came on it for deadAfter (tests shorten them).
	healthEvery time.Duration
	deadAfter   time.Duration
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
		publishQueue:     8192,
		drainTimeout:     time.Second,
		subscribeTimeout: 5 * time.Second,
		healthEvery:      10 * time.Second,
		deadAfter:        35 * time.Second,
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
// 8,192; they go in batches of up to 256 a round trip). Past it Publish
// returns ErrQueueFull at once (counted in PublishDrops): the server
// publishes from its write path, which must not wait on Redis.
func WithPublishQueue(n int) Option { return func(o *options) { o.publishQueue = n } }

// WithSubscribeTimeout bounds how long Subscribe waits for Redis (default 5
// s). The server subscribes while it holds its document registry, so a slow
// Redis delays opening other documents for up to this long.
func WithSubscribeTimeout(d time.Duration) Option { return func(o *options) { o.subscribeTimeout = d } }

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
	Published uint64 // updates sent to Redis
	// PublishErrors counts failed sends: refused by Redis (dropped), or
	// failed on the network (Pub/Sub drops them; Streams retries until the
	// send succeeds or the backplane closes).
	PublishErrors uint64
	// PublishDrops counts updates Publish refused because its queue was full.
	PublishDrops uint64
	Delivered    uint64 // updates handed to a subscription's handler
	OwnSkipped   uint64 // this instance's own updates read back and skipped
	// Coalesced counts queued document updates merged into others because a
	// lane fell behind; AwarenessMerged, queued presence updates merged into
	// a newer one (per client, the latest state kept). Both are routine on a
	// busy document.
	Coalesced       uint64
	AwarenessMerged uint64
	// HardDrops counts document updates dropped: payloads that are not V1
	// updates, or valid ones past four times the cap of a lane that could
	// not merge them. Alert on any.
	HardDrops uint64
	// Reconnects counts Pub/Sub outages (what was published during one is
	// lost); ReadErrors, failed stream reads (retried from the same
	// position).
	Reconnects uint64
	ReadErrors uint64
	// Gaps counts missing document updates a Streams subscription found:
	// numbers of an instance it never got (dropped on a full queue, trimmed
	// or expired before it read them), counted when a later entry of that
	// instance arrives. StaleAwareness counts presence entries skipped as
	// older than 30 s by Redis's clock.
	Gaps           uint64
	StaleAwareness uint64
}

type counters struct {
	published, publishErrors, publishDrops, delivered, ownSkipped, coalesced, merged,
	hardDrops, reconnects, readErrors, gaps, staleAwareness atomic.Uint64
}

func (c *counters) snapshot() Stats {
	return Stats{
		Published: c.published.Load(), PublishErrors: c.publishErrors.Load(),
		PublishDrops: c.publishDrops.Load(),
		Delivered:    c.delivered.Load(), OwnSkipped: c.ownSkipped.Load(),
		Coalesced: c.coalesced.Load(), AwarenessMerged: c.merged.Load(),
		HardDrops: c.hardDrops.Load(), Reconnects: c.reconnects.Load(),
		ReadErrors: c.readErrors.Load(), Gaps: c.gaps.Load(),
		StaleAwareness: c.staleAwareness.Load(),
	}
}

func validateClient(rdb redis.UniversalClient, pubsub bool) error {
	if rdb == nil {
		return errors.New("redis backplane: nil client")
	}
	if _, ok := rdb.(*redis.Ring); ok && pubsub {
		// A Ring subscribes on one shard and publishes on the channel's.
		return errors.New("redis backplane: Pub/Sub does not work on a Ring client")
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

// publisher sends queued publishes on its own goroutine, in batches (one
// round trip each), so a Redis that does not answer never holds a caller
// and a burst does not wait one round trip per update. Each update's result
// is one of: sent; a permanent error (a Redis error reply such as
// WRONGTYPE: counted, logged, dropped, the rest goes on); a transient error
// (the network, LOADING, BUSY, READONLY during a failover...). With retry,
// the batch is sent again from its first transient failure on, in order
// (what got through before that point is not sent twice; what is sent twice
// after it, readers skip by number); without retry it is dropped.
type publisher struct {
	ch     chan *pubItem
	closed chan struct{}
	done   chan struct{}
	cancel context.CancelFunc
	drain  time.Duration
	stats  *counters
}

type pubItem struct {
	target  string
	payload []byte
	maxLen  int64  // Streams: the stream's entry bound
	epoch   uint64 // Streams: the numbering the entry belongs to
	seq     uint64 // Streams: the entry's number in it
}

// maxBatch bounds the updates sent in one round trip.
const maxBatch = 256

// sendBatch sends items and returns one error per item (nil when sent).
type sendBatch func(ctx context.Context, items []*pubItem) []error

func startPublisher(o options, stats *counters, retry bool, send sendBatch) *publisher {
	ctx, cancel := context.WithCancel(context.Background())
	p := &publisher{
		ch:     make(chan *pubItem, max(o.publishQueue, 1)),
		closed: make(chan struct{}),
		done:   make(chan struct{}),
		cancel: cancel,
		drain:  o.drainTimeout,
		stats:  stats,
	}
	deliver := func(batch []*pubItem) {
		backoff := 50 * time.Millisecond
		for len(batch) > 0 {
			errs := send(ctx, batch)
			retryFrom := -1
			for k, err := range errs {
				switch {
				case err == nil:
					stats.published.Add(1)
				case !transient(err):
					stats.publishErrors.Add(1)
					o.logger.Error("redis backplane: publish refused by Redis; the update is not sent", "target", batch[k].target, "err", err)
				default:
					stats.publishErrors.Add(1)
					if retryFrom < 0 {
						retryFrom = k
					}
				}
				if retryFrom >= 0 {
					break
				}
			}
			if retryFrom < 0 {
				return
			}
			if !retry || ctx.Err() != nil {
				o.logger.Warn("redis backplane: publish failed; the updates are not sent", "count", len(batch)-retryFrom, "err", errs[retryFrom])
				return
			}
			o.logger.Warn("redis backplane: publish failed; retrying", "count", len(batch)-retryFrom, "err", errs[retryFrom])
			batch = batch[retryFrom:]
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			}
			backoff = min(2*backoff, 2*time.Second)
		}
	}
	take := func(first *pubItem) []*pubItem {
		batch := []*pubItem{first}
		for len(batch) < maxBatch {
			select {
			case it := <-p.ch:
				batch = append(batch, it)
			default:
				return batch
			}
		}
		return batch
	}
	go func() {
		defer close(p.done)
		for {
			select {
			case it := <-p.ch:
				deliver(take(it))
			case <-ctx.Done():
				return
			case <-p.closed:
				// Send what is queued until it is empty or the drain window
				// ends (cancel stops the goroutine then).
				for {
					select {
					case it := <-p.ch:
						deliver(take(it))
						if ctx.Err() != nil {
							return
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

// transient reports whether a failed send may succeed when tried again: a
// network error, or a Redis error reply that says so.
func transient(err error) bool {
	if err == nil {
		return false
	}
	var rerr redis.Error
	if !errors.As(err, &rerr) {
		return true // the network, a timeout, a closed connection
	}
	for _, p := range []string{"LOADING", "BUSY", "TRYAGAIN", "CLUSTERDOWN", "MASTERDOWN", "READONLY", "OOM", "NOREPLICAS", "NOSCRIPT"} {
		if strings.HasPrefix(rerr.Error(), p) {
			return true
		}
	}
	return false
}

// publish queues it, refusing at once when the queue is full: the server
// publishes on its write path, which must not wait on Redis.
func (p *publisher) publish(ctx context.Context, it *pubItem) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-p.closed:
		return ErrClosed
	default:
	}
	select {
	case p.ch <- it:
		return nil
	default:
		p.stats.publishDrops.Add(1)
		return ErrQueueFull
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

// mergeAwareness merges two y-protocols awareness updates (varuint count,
// then per client: varuint clientID, varuint clock, varstring JSON state;
// lib0's varuint is unsigned LEB128), keeping per client the entry with the
// higher clock (b's at a tie), so no client's latest state is lost. ok is
// false for malformed input.
func mergeAwareness(a, b []byte) (out []byte, ok bool) {
	type entry struct {
		clock uint64
		state []byte
	}
	merged := map[uint64]entry{}
	var order []uint64
	uvarint := func(buf []byte) (uint64, []byte, bool) {
		v, k := binary.Uvarint(buf)
		if k <= 0 {
			return 0, nil, false
		}
		return v, buf[k:], true
	}
	read := func(buf []byte) bool {
		n, buf, ok := uvarint(buf)
		if !ok {
			return false
		}
		for i := uint64(0); i < n; i++ {
			var id, clock, size uint64
			if id, buf, ok = uvarint(buf); !ok {
				return false
			}
			if clock, buf, ok = uvarint(buf); !ok {
				return false
			}
			if size, buf, ok = uvarint(buf); !ok || size > uint64(len(buf)) {
				return false
			}
			state := buf[:size]
			buf = buf[size:]
			old, seen := merged[id]
			if !seen {
				order = append(order, id)
			}
			if !seen || clock >= old.clock {
				merged[id] = entry{clock, state}
			}
		}
		return len(buf) == 0
	}
	if !read(a) || !read(b) {
		return nil, false
	}
	out = binary.AppendUvarint(nil, uint64(len(order)))
	for _, id := range order {
		e := merged[id]
		out = binary.AppendUvarint(out, id)
		out = binary.AppendUvarint(out, e.clock)
		out = binary.AppendUvarint(out, uint64(len(e.state)))
		out = append(out, e.state...)
	}
	return out, true
}
