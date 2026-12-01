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
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Deln0r/ygo/server/backplane"
)

var _ backplane.Backplane = (*Streams)(nil)

const (
	maxReadBlock = 250 * time.Millisecond
	minReadBlock = time.Millisecond
	// keysPerRead bounds the stream keys in one XREAD.
	keysPerRead = 512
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
	// clockSkew is Redis's clock minus this instance's, in milliseconds:
	// entry IDs carry Redis's time.
	clockSkew atomic.Int64

	ctx     context.Context
	cancel  context.CancelFunc
	readers []*reader
	wg      sync.WaitGroup

	mu     sync.Mutex
	closed bool
	// seqs numbers this instance's entries per stream, so a reader finds
	// what it missed. A stream not written for the key TTL loses its entry
	// and starts a new numbering (epoch) when written again.
	seqMu sync.Mutex
	seqs  map[string]*seqState
	pubs  uint64
}

type seqState struct {
	epoch uint64
	n     uint64
	used  time.Time
}

// appendScript appends one entry and renews the key's expiry, atomically,
// and only if the append succeeded (a key that holds something else keeps
// its own expiry).
var appendScript = redis.NewScript(`
local id = redis.call('XADD', KEYS[1], 'MAXLEN', '~', ARGV[1], '*', 'o', ARGV[2], 'e', ARGV[3], 's', ARGV[4], 'd', ARGV[5])
redis.call('PEXPIRE', KEYS[1], ARGV[6])
return id
`)

const (
	docIdx   = 0
	awareIdx = 1
)

type stSub struct {
	lane *lane
	keys [2]string // document, presence

	mu      sync.Mutex
	cursors [2]string
	// This instance's own document entries numbered up to ownSeq in
	// ownEpoch (published before the subscription, appended or not yet) are
	// replayed to it.
	ownEpoch, ownSeq uint64
	// seen is the last number per instance and numbering; origins, the
	// instances seen at all.
	seen        map[string]uint64
	origins     map[string]bool
	gone        bool
	quarantined bool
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
	if err := validateClient(rdb, false); err != nil {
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
	s := &Streams{rdb: rdb, o: o, originStr: string(newOrigin()), ctx: ctx, cancel: cancel, seqs: map[string]*seqState{}}
	// At-least-once: a failed append is retried until it succeeds or the
	// backplane closes.
	s.pub = startPublisher(o, &s.stats, true, s.send)
	for i := 0; i < o.readers; i++ {
		r := &reader{subs: map[*stSub]struct{}{}, wake: make(chan struct{}, 1)}
		s.readers = append(s.readers, r)
		s.wg.Add(1)
		go s.read(r)
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.syncClock()
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-t.C:
				s.syncClock()
			}
		}
	}()
	return s, nil
}

// syncClock measures Redis's clock against this instance's (presence age is
// judged by Redis's clock, which entry IDs carry). Until it succeeds the
// instance's own clock is used.
func (s *Streams) syncClock() {
	ctx, cancel := context.WithTimeout(s.ctx, s.o.subscribeTimeout)
	defer cancel()
	before := time.Now()
	t, err := s.rdb.Time(ctx).Result()
	if err != nil {
		if s.ctx.Err() == nil {
			s.o.logger.Warn("redis backplane: could not read Redis's clock; presence age uses this instance's", "err", err)
		}
		return
	}
	mid := before.Add(time.Since(before) / 2)
	s.clockSkew.Store(t.UnixMilli() - mid.UnixMilli())
}

func (s *Streams) keys(doc string) [2]string {
	tag := "{" + s.o.prefix + "}"
	name := encodeName(doc)
	return [2]string{tag + "d:" + name, tag + "a:" + name}
}

// Stats returns what the Backplane did so far.
func (s *Streams) Stats() Stats { return s.stats.snapshot() }

// send appends a batch of entries in one round trip, each with the append
// script (append and expiry together, and only on success). A reply lost and
// retried may append an entry again, which readers skip by its number.
func (s *Streams) send(ctx context.Context, items []*pubItem) []error {
	errs := make([]error, len(items))
	for attempt := 0; attempt < 2; attempt++ {
		pipe := s.rdb.Pipeline()
		cmds := make([]*redis.Cmd, len(items))
		for k, it := range items {
			cmds[k] = appendScript.EvalSha(ctx, pipe, []string{it.target},
				it.maxLen, s.originStr, it.epoch, it.seq, it.payload, s.o.keyTTL.Milliseconds())
		}
		_, _ = pipe.Exec(ctx)
		noScript := false
		for k, c := range cmds {
			errs[k] = c.Err()
			if errs[k] != nil && strings.HasPrefix(errs[k].Error(), "NOSCRIPT") {
				noScript = true
			}
		}
		if !noScript {
			break
		}
		// Redis lost the script (a restart, SCRIPT FLUSH): load it, send again.
		if err := appendScript.Load(ctx, s.rdb).Err(); err != nil {
			break
		}
	}
	return errs
}

// Publish numbers update for doc's document or presence stream (by its kind
// byte) and queues it. It returns once queued, at once with ErrQueueFull
// when the queue is full (its number then stays unused, a gap readers
// count), or ErrClosed after Close.
func (s *Streams) Publish(ctx context.Context, doc string, update []byte) error {
	keys := s.keys(doc)
	it := &pubItem{target: keys[docIdx], payload: update, maxLen: s.o.maxLen}
	if len(update) > 0 && update[0] == kindAwareness {
		it.target, it.maxLen = keys[awareIdx], s.o.awarenessMaxLen
	}
	s.seqMu.Lock()
	st := s.seqs[it.target]
	if st == nil {
		st = &seqState{epoch: uint64(time.Now().UnixNano())}
		s.seqs[it.target] = st
	}
	st.n++
	it.epoch, it.seq = st.epoch, st.n
	st.used = time.Now()
	if s.pubs++; s.pubs%4096 == 0 {
		for k, v := range s.seqs {
			if time.Since(v.used) > s.o.keyTTL {
				delete(s.seqs, k)
			}
		}
	}
	s.seqMu.Unlock()
	return s.pub.publish(ctx, it)
}

// Subscribe delivers updates for doc to onUpdate: every retained document
// update (from the oldest; this instance's own too, for a copy reloaded
// here), then other instances' document updates and presence published from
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
	tails := [2]string{"0-0", "0-0"}
	for idx, k := range keys {
		last, err := s.rdb.XRevRangeN(ctx, k, "+", "-", 1).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return nil, fmt.Errorf("redis backplane: read the stream of %q: %w", doc, err)
		}
		if len(last) > 0 {
			tails[idx] = last[0].ID
		}
	}
	sub := &stSub{
		lane:    newLane(onUpdate, s.o, &s.stats),
		keys:    keys,
		cursors: [2]string{"0-0", tails[awareIdx]},
		seen:    map[string]uint64{},
		origins: map[string]bool{},
	}
	s.seqMu.Lock()
	if st := s.seqs[keys[docIdx]]; st != nil {
		sub.ownEpoch, sub.ownSeq = st.epoch, st.n
	}
	s.seqMu.Unlock()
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

// streamRead is one key in a read: the subscriptions reading it and where
// the read starts (the earliest of their positions).
type streamRead struct {
	key  string
	idx  int
	subs []*stSub
	from string
}

// read is one reader's loop over its subscriptions' streams. All batches
// are read without blocking; only when all came back empty does the last
// one block, for at most ReadBlock (a blocked read cannot be interrupted),
// so a document past the first batch waits up to ReadBlock for an update.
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
		// One entry per key, however many subscriptions read it (two for
		// one document while an eviction overlaps a reload).
		byKey := map[string]*streamRead{}
		var reads []*streamRead
		for _, sub := range subs {
			sub.mu.Lock()
			cur := sub.cursors
			sub.mu.Unlock()
			for idx, k := range sub.keys {
				sr := byKey[k]
				if sr == nil {
					sr = &streamRead{key: k, idx: idx, from: cur[idx]}
					byKey[k] = sr
					reads = append(reads, sr)
				} else if idAfter(sr.from, cur[idx]) {
					sr.from = cur[idx]
				}
				sr.subs = append(sr.subs, sub)
			}
		}
		var batches [][]*streamRead
		for i := 0; i < len(reads); i += keysPerRead {
			batches = append(batches, reads[i:min(i+keysPerRead, len(reads))])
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
func (s *Streams) readBatch(batch []*streamRead, block time.Duration) (int, error) {
	streams := make([]string, 0, 2*len(batch))
	for _, sr := range batch {
		streams = append(streams, sr.key)
	}
	for _, sr := range batch {
		streams = append(streams, sr.from)
	}
	res, err := s.rdb.XRead(s.ctx, &redis.XReadArgs{Streams: streams, Count: readCount, Block: block}).Result()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	if err != nil {
		if strings.HasPrefix(err.Error(), "WRONGTYPE") {
			s.quarantine(batch)
			return 0, nil
		}
		return 0, err
	}
	at := make(map[string]*streamRead, len(batch))
	for _, sr := range batch {
		at[sr.key] = sr
	}
	n := 0
	for _, st := range res {
		sr := at[st.Stream]
		if sr == nil {
			continue
		}
		for _, msg := range st.Messages {
			for _, sub := range sr.subs {
				s.deliver(sub, sr.idx, msg)
			}
			n++
		}
	}
	return n, nil
}

// deliver hands one entry to one subscription, once: entries at or before
// its position (another subscription of the key read from earlier) are
// skipped.
func (s *Streams) deliver(sub *stSub, idx int, msg redis.XMessage) {
	origin, _ := msg.Values["o"].(string)
	data, _ := msg.Values["d"].(string)
	epoch, _ := strconv.ParseUint(fmt.Sprint(msg.Values["e"]), 10, 64)
	seq, _ := strconv.ParseUint(fmt.Sprint(msg.Values["s"]), 10, 64)
	sub.mu.Lock()
	if sub.gone || !idAfter(msg.ID, sub.cursors[idx]) {
		sub.mu.Unlock()
		return
	}
	sub.cursors[idx] = msg.ID
	if origin == s.originStr {
		// This instance's own entries: applied here already, except those
		// published before the subscription, which a copy loaded afterwards
		// replays.
		replay := idx == docIdx && epoch == sub.ownEpoch && seq <= sub.ownSeq
		sub.mu.Unlock()
		if !replay {
			s.stats.ownSkipped.Add(1)
			return
		}
		sub.lane.push([]byte(data))
		return
	}
	if idx == docIdx && seq > 0 {
		key := origin + "/" + strconv.FormatUint(epoch, 10)
		last, ok := sub.seen[key]
		switch {
		case ok && seq <= last:
			// The same entry appended again after a lost reply.
			sub.mu.Unlock()
			return
		case ok && seq > last+1, !ok && sub.origins[origin] && seq > 1:
			// Numbers of this instance skipped (dropped, trimmed or
			// expired), or a new numbering of an instance already seen
			// that does not start at 1.
			from := last
			missing := seq - from - 1
			s.stats.gaps.Add(missing)
			s.o.logger.Warn("redis backplane: document updates were lost before this instance read them; the document misses them until it is reloaded", "key", sub.keys[docIdx], "missing", missing)
		}
		sub.seen[key] = seq
		sub.origins[origin] = true
	}
	sub.mu.Unlock()
	if idx == awareIdx {
		if ms, _, ok := parseID(msg.ID); ok {
			now := time.Now().UnixMilli() + s.clockSkew.Load()
			if now-int64(ms) > s.o.awarenessMaxAge.Milliseconds() {
				// Presence from before a reconnect would bring back users
				// who have left.
				s.stats.staleAwareness.Add(1)
				return
			}
		}
	}
	sub.lane.push([]byte(data))
}

// quarantine finds the subscriptions in batch whose keys hold something
// other than a stream and stops reading them.
func (s *Streams) quarantine(batch []*streamRead) {
	ctx, cancel := context.WithTimeout(s.ctx, s.o.subscribeTimeout)
	defer cancel()
	for _, sr := range batch {
		t, err := s.rdb.Type(ctx, sr.key).Result()
		if err != nil || t == "stream" || t == "none" {
			continue
		}
		for _, sub := range sr.subs {
			sub.mu.Lock()
			sub.quarantined = true
			sub.mu.Unlock()
		}
		s.o.logger.Error("redis backplane: a key holds a non-stream value; its document is not read", "key", sr.key, "type", t)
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
