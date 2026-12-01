package redis

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Deln0r/ygo/server/backplane"
)

var _ backplane.Backplane = (*Streams)(nil)

const (
	maxReadBlock = 250 * time.Millisecond
	minReadBlock = time.Millisecond
	// subsPerRead bounds the subscriptions (two keys each) in one XREAD.
	subsPerRead = 256
	// readCount bounds the entries one XREAD returns per stream.
	readCount = 256
)

// Streams is the Redis Streams Backplane (at-least-once within each
// stream's retained entries). Construct with NewStreams.
type Streams struct {
	rdb       redis.UniversalClient
	o         options
	originStr string
	pub       *publisher
	stats     counters

	ctx     context.Context
	cancel  context.CancelFunc
	readers []*reader
	wg      sync.WaitGroup

	mu     sync.Mutex
	closed bool
}

const (
	docIdx   = 0
	awareIdx = 1
)

type stSub struct {
	lane *lane
	keys [2]string // document, presence

	mu          sync.Mutex
	cursors     [2]string
	gone        bool
	quarantined bool
	suspect     bool // its document stream may have been trimmed past it
}

type reader struct {
	mu   sync.Mutex
	subs map[*stSub]struct{}
	wake chan struct{}
}

// NewStreams returns a Streams Backplane over rdb. The caller owns rdb: Close
// does not close it. Keys are "{prefix}d:<doc>" (document updates) and
// "{prefix}a:<doc>" (presence), the document name base64url-encoded; the
// braces make the prefix every key's hash tag, so on a Redis Cluster all of
// them live on one shard and one XREAD can name many.
func NewStreams(rdb redis.UniversalClient, opts ...Option) (*Streams, error) {
	o := defaultOptions(DefaultStreamPrefix)
	for _, f := range opts {
		f(&o)
	}
	if err := validateClient(rdb); err != nil {
		return nil, err
	}
	if err := validatePrefix(o.prefix); err != nil {
		return nil, err
	}
	switch {
	case o.readBlock < minReadBlock || o.readBlock > maxReadBlock:
		return nil, fmt.Errorf("redis backplane: the read block must be within [%v, %v]", minReadBlock, maxReadBlock)
	case o.readers < 1:
		return nil, errors.New("redis backplane: at least one reader")
	case o.maxLen < 1 || o.awarenessMaxLen < 1:
		return nil, errors.New("redis backplane: stream lengths must be positive")
	case o.keyTTL <= 0:
		return nil, errors.New("redis backplane: the key TTL must be positive")
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Streams{rdb: rdb, o: o, originStr: string(newOrigin()), ctx: ctx, cancel: cancel}
	s.pub = startPublisher(o, &s.stats, s.send)
	for i := 0; i < o.readers; i++ {
		r := &reader{subs: map[*stSub]struct{}{}, wake: make(chan struct{}, 1)}
		s.readers = append(s.readers, r)
		s.wg.Add(1)
		go s.read(r)
	}
	return s, nil
}

func (s *Streams) keys(doc string) [2]string {
	tag := "{" + s.o.prefix + "}"
	name := encodeName(doc)
	return [2]string{tag + "d:" + name, tag + "a:" + name}
}

// Stats returns what the Backplane did so far.
func (s *Streams) Stats() Stats { return s.stats.snapshot() }

// send appends one entry and renews the key's expiry in one MULTI/EXEC, so
// both happen or neither. A reply lost and retried may append a duplicate,
// which is harmless (updates are idempotent).
func (s *Streams) send(ctx context.Context, it pubItem) error {
	pipe := s.rdb.TxPipeline()
	pipe.XAdd(ctx, &redis.XAddArgs{
		Stream: it.target,
		MaxLen: it.maxLen,
		Approx: true,
		Values: []any{"o", s.originStr, "d", it.payload},
	})
	pipe.PExpire(ctx, it.target, s.o.keyTTL)
	_, err := pipe.Exec(ctx)
	return err
}

// Publish queues update for doc's document or presence stream, by its kind
// byte. It returns once queued, on a cancelled ctx, or after Close.
func (s *Streams) Publish(ctx context.Context, doc string, update []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	keys := s.keys(doc)
	it := pubItem{target: keys[docIdx], payload: update, maxLen: s.o.maxLen}
	if len(update) > 0 && update[0] == kindAwareness {
		it.target, it.maxLen = keys[awareIdx], s.o.awarenessMaxLen
	}
	return s.pub.publish(ctx, it)
}

// Subscribe delivers other instances' updates for doc to onUpdate: every
// retained document update (from the oldest), and presence published from
// now on. It returns once the subscription is registered, so an update
// published after it returns is delivered.
func (s *Streams) Subscribe(doc string, onUpdate func(update []byte)) (func(), error) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil, ErrClosed
	}
	keys := s.keys(doc)
	ctx, cancel := context.WithTimeout(s.ctx, s.o.subscribeTimeout)
	defer cancel()
	tail := "0-0"
	last, err := s.rdb.XRevRangeN(ctx, keys[awareIdx], "+", "-", 1).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, fmt.Errorf("redis backplane: read the presence tail of %q: %w", doc, err)
	}
	if len(last) > 0 {
		tail = last[0].ID
	}
	sub := &stSub{lane: newLane(onUpdate, s.o, &s.stats), keys: keys, cursors: [2]string{"0-0", tail}}
	h := fnv.New32a()
	_, _ = h.Write([]byte(doc))
	r := s.readers[int(h.Sum32()%uint32(len(s.readers)))]
	r.mu.Lock()
	r.subs[sub] = struct{}{}
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
	var once sync.Once
	unsub := func() {
		once.Do(func() {
			sub.mu.Lock()
			sub.gone = true
			sub.mu.Unlock()
			r.mu.Lock()
			delete(r.subs, sub)
			r.mu.Unlock()
			sub.lane.close()
		})
	}
	s.mu.Lock()
	closed = s.closed
	s.mu.Unlock()
	if closed {
		unsub()
		return nil, ErrClosed
	}
	return unsub, nil
}

func (r *reader) snapshot() []*stSub {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*stSub, 0, len(r.subs))
	for sub := range r.subs {
		sub.mu.Lock()
		skip := sub.gone || sub.quarantined
		sub.mu.Unlock()
		if !skip {
			out = append(out, sub)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].keys[docIdx] < out[j].keys[docIdx] })
	return out
}

// read is one reader's loop over its subscriptions' streams. All batches
// are read without blocking; only when all came back empty does the last
// one block, for at most ReadBlock (a blocked read cannot be interrupted).
// A failed read is retried from the same positions.
func (s *Streams) read(r *reader) {
	defer s.wg.Done()
	backoff := 50 * time.Millisecond
	for s.ctx.Err() == nil {
		subs := r.snapshot()
		if len(subs) == 0 {
			select {
			case <-r.wake:
			case <-s.ctx.Done():
				return
			case <-time.After(s.o.readBlock):
			}
			continue
		}
		var batches [][]*stSub
		for i := 0; i < len(subs); i += subsPerRead {
			batches = append(batches, subs[i:min(i+subsPerRead, len(subs))])
		}
		got, failed := false, false
		for i, batch := range batches {
			block := time.Duration(-1)
			if i == len(batches)-1 && !got {
				block = s.o.readBlock
			}
			n, err := s.readBatch(batch, block)
			if err != nil {
				if s.ctx.Err() != nil {
					return
				}
				failed = true
				s.stats.readErrors.Add(1)
				s.o.logger.Warn("redis backplane: stream read failed; retrying from the same positions", "err", err)
				for _, sub := range batch {
					sub.mu.Lock()
					sub.suspect = true
					sub.mu.Unlock()
				}
				break
			}
			got = got || n > 0
		}
		if !failed {
			backoff = 50 * time.Millisecond
			continue
		}
		select {
		case <-time.After(backoff):
		case <-s.ctx.Done():
			return
		}
		backoff = min(2*backoff, 2*time.Second)
	}
}

// readBatch reads one batch and delivers what came; it returns how many
// entries came. A WRONGTYPE key is quarantined rather than failing the
// batch.
func (s *Streams) readBatch(batch []*stSub, block time.Duration) (int, error) {
	streams := make([]string, 0, 4*len(batch))
	byKey := make(map[string]struct {
		sub *stSub
		idx int
	}, 2*len(batch))
	var ids []string
	// The positions the read starts from: a gap is what was trimmed after
	// them, not after where the read leaves the cursors.
	from := make(map[*stSub]string, len(batch))
	for _, sub := range batch {
		sub.mu.Lock()
		cur := sub.cursors
		sub.mu.Unlock()
		from[sub] = cur[docIdx]
		for idx, k := range sub.keys {
			streams = append(streams, k)
			ids = append(ids, cur[idx])
			byKey[k] = struct {
				sub *stSub
				idx int
			}{sub, idx}
		}
	}
	streams = append(streams, ids...)
	start := time.Now()
	res, err := s.rdb.XRead(s.ctx, &redis.XReadArgs{Streams: streams, Count: readCount, Block: block}).Result()
	if time.Since(start) > max(block, 0)+time.Second {
		// The read took far longer than it may block: the connection was
		// down and the client got it back on its own, so the error never
		// reached here. Check what was trimmed meanwhile.
		for _, sub := range batch {
			sub.mu.Lock()
			sub.suspect = true
			sub.mu.Unlock()
		}
	}
	if errors.Is(err, redis.Nil) {
		s.checkGaps(batch, from)
		return 0, nil
	}
	if err != nil {
		if strings.HasPrefix(err.Error(), "WRONGTYPE") {
			s.quarantine(batch)
			return 0, nil
		}
		return 0, err
	}
	n := 0
	for _, st := range res {
		at, ok := byKey[st.Stream]
		if !ok {
			continue
		}
		for _, msg := range st.Messages {
			s.deliver(at.sub, at.idx, msg)
			n++
		}
		if at.idx == docIdx && len(st.Messages) == readCount {
			// Behind: check that nothing was trimmed under it.
			at.sub.mu.Lock()
			at.sub.suspect = true
			at.sub.mu.Unlock()
		}
	}
	s.checkGaps(batch, from)
	return n, nil
}

func (s *Streams) deliver(sub *stSub, idx int, msg redis.XMessage) {
	sub.mu.Lock()
	if sub.gone {
		sub.mu.Unlock()
		return
	}
	sub.cursors[idx] = msg.ID
	sub.mu.Unlock()
	origin, _ := msg.Values["o"].(string)
	data, _ := msg.Values["d"].(string)
	if origin == s.originStr {
		s.stats.ownSkipped.Add(1)
		return
	}
	if idx == awareIdx {
		if ms, _, ok := parseID(msg.ID); ok && time.Since(time.UnixMilli(int64(ms))) > s.o.awarenessMaxAge {
			// Presence from before a reconnect would bring back users who
			// have left.
			s.stats.staleAwareness.Add(1)
			return
		}
	}
	sub.lane.push([]byte(data))
}

// checkGaps checks the document stream of each suspect subscription: a
// stream that deleted (trimmed) an entry past the position the read started
// from (from) lost updates for that subscription. They are counted and
// logged; the shared Store holds them, which a reload of the document
// brings back. Before Redis 7 (no record of deletions) a full stream whose
// first entry is past the position counts, which may be a false alarm.
func (s *Streams) checkGaps(batch []*stSub, from map[*stSub]string) {
	for _, sub := range batch {
		sub.mu.Lock()
		suspect, key := sub.suspect, sub.keys[docIdx]
		sub.suspect = false
		sub.mu.Unlock()
		cursor := from[sub]
		if !suspect || cursor == "0-0" {
			continue
		}
		ctx, cancel := context.WithTimeout(s.ctx, s.o.subscribeTimeout)
		info, err := s.rdb.XInfoStream(ctx, key).Result()
		cancel()
		if err != nil {
			continue // no stream: it expired, and what comes next is newer
		}
		gap := false
		if info.MaxDeletedEntryID != "" && info.MaxDeletedEntryID != "0-0" {
			gap = idAfter(info.MaxDeletedEntryID, cursor)
		} else if info.Length >= s.o.maxLen {
			// Before Redis 7 there is no record of deletions: a full stream
			// that starts past the position may have trimmed some.
			ctx, cancel := context.WithTimeout(s.ctx, s.o.subscribeTimeout)
			first, err := s.rdb.XRangeN(ctx, key, "-", "+", 1).Result()
			cancel()
			gap = err == nil && len(first) > 0 && idAfter(first[0].ID, cursor)
		}
		if gap {
			s.stats.gaps.Add(1)
			s.o.logger.Warn("redis backplane: a document stream was trimmed past a reader; updates for it are lost until the document is reloaded", "key", key)
		}
	}
}

// quarantine finds the subscriptions in batch whose keys hold something
// other than a stream and stops reading them.
func (s *Streams) quarantine(batch []*stSub) {
	ctx, cancel := context.WithTimeout(s.ctx, s.o.subscribeTimeout)
	defer cancel()
	for _, sub := range batch {
		for _, k := range sub.keys {
			t, err := s.rdb.Type(ctx, k).Result()
			if err != nil || t == "stream" || t == "none" {
				continue
			}
			sub.mu.Lock()
			sub.quarantined = true
			sub.mu.Unlock()
			s.o.logger.Error("redis backplane: a key holds a non-stream value; its document is not read", "key", k, "type", t)
			break
		}
	}
}

func parseID(id string) (ms, seq uint64, ok bool) {
	a, b, found := strings.Cut(id, "-")
	if !found {
		return 0, 0, false
	}
	ms, err1 := strconv.ParseUint(a, 10, 64)
	seq, err2 := strconv.ParseUint(b, 10, 64)
	return ms, seq, err1 == nil && err2 == nil
}

// idAfter reports whether stream ID a is after b.
func idAfter(a, b string) bool {
	am, as, ok1 := parseID(a)
	bm, bs, ok2 := parseID(b)
	if !ok1 || !ok2 {
		return false
	}
	return am > bm || am == bm && as > bs
}

// Close stops the Backplane: Publish and Subscribe return ErrClosed, queued
// publishes are sent within a short drain window, the readers stop after
// their current read (at most the read block, unless the network is silent,
// when they finish on the client's own timeouts), and every lane stops after
// its handler call in progress. It does not close the Redis client.
// Idempotent.
func (s *Streams) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	s.pub.close()
	s.cancel()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(s.o.readBlock + time.Second):
	}
	for _, r := range s.readers {
		r.mu.Lock()
		for sub := range r.subs {
			sub.lane.close()
		}
		r.subs = map[*stSub]struct{}{}
		r.mu.Unlock()
	}
	return nil
}
