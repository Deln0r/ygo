package redis

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Deln0r/ygo/server/backplane"
)

var _ backplane.Backplane = (*PubSub)(nil)

// testHookBeforeUnsubscribe, set by tests only, runs after the last
// subscription of a channel went and before its UNSUBSCRIBE is decided.
var testHookBeforeUnsubscribe func()

// testHookBeforeReplace, set by tests only, runs when the receive loop
// starts building a replacement connection.
var testHookBeforeReplace func()

// PubSub is the Redis Pub/Sub Backplane (at-most-once). Construct with New.
type PubSub struct {
	rdb    redis.UniversalClient
	o      options
	origin []byte
	pub    *publisher
	stats  counters

	ctx    context.Context
	cancel context.CancelFunc

	initMu sync.Mutex // serializes creating the PubSub connection, SUBSCRIBE and UNSUBSCRIBE
	mu     sync.Mutex
	ps     *redis.PubSub
	chans  map[string]*channelState
	closed bool
	recv   chan struct{} // closed when the receive loop ends; nil before it starts
	// rebuild asks the receive loop for a new connection (the old one went
	// silent); lastSeen is when the connection last delivered anything.
	rebuild  atomic.Bool
	lastSeen atomic.Int64
}

type channelState struct {
	subs    map[*psSub]struct{}
	acked   bool
	waiters []chan struct{}
}

type psSub struct {
	lane    *lane
	channel string
	once    sync.Once
}

// New returns a Pub/Sub Backplane over rdb. The caller owns rdb: Close does
// not close it. Each Backplane takes a random instance identity, so its own
// publishes are never delivered to its own handlers.
func New(rdb redis.UniversalClient, opts ...Option) (*PubSub, error) {
	o := defaultOptions(DefaultChannelPrefix)
	for _, f := range opts {
		f(&o)
	}
	if err := validateClient(rdb, true); err != nil {
		return nil, err
	}
	if o.prefix == "" {
		return nil, errors.New("redis backplane: empty prefix")
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &PubSub{rdb: rdb, o: o, origin: newOrigin(), chans: map[string]*channelState{}, ctx: ctx, cancel: cancel}
	// At-most-once: a failed PUBLISH is not retried.
	b.pub = startPublisher(o, &b.stats, false, func(ctx context.Context, items []*pubItem) []error {
		pipe := rdb.Pipeline()
		cmds := make([]*redis.IntCmd, len(items))
		for k, it := range items {
			cmds[k] = pipe.Publish(ctx, it.target, it.payload)
		}
		_, _ = pipe.Exec(ctx)
		errs := make([]error, len(items))
		for k, c := range cmds {
			errs[k] = c.Err()
		}
		return errs
	})
	return b, nil
}

func (b *PubSub) channel(doc string) string { return b.o.prefix + encodeName(doc) }

// Stats returns what the Backplane did so far.
func (b *PubSub) Stats() Stats { return b.stats.snapshot() }

// Publish queues update for every other instance subscribed to doc. It
// returns once the update is queued, on a cancelled ctx, or after Close.
func (b *PubSub) Publish(ctx context.Context, doc string, update []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	msg := make([]byte, 0, originLen+len(update))
	msg = append(msg, b.origin...)
	msg = append(msg, update...)
	return b.pub.publish(ctx, &pubItem{target: b.channel(doc), payload: msg})
}

// Subscribe delivers other instances' updates for doc to onUpdate and
// returns once Redis has confirmed the subscription, so an update published
// after it returns is delivered.
func (b *PubSub) Subscribe(doc string, onUpdate func(update []byte)) (func(), error) {
	ch := b.channel(doc)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, ErrClosed
	}
	sub := &psSub{lane: newLane(onUpdate, b.o, &b.stats), channel: ch}
	cs := b.chans[ch]
	first := cs == nil
	if first {
		cs = &channelState{subs: map[*psSub]struct{}{}}
		b.chans[ch] = cs
	}
	cs.subs[sub] = struct{}{}
	var wait chan struct{}
	if !cs.acked {
		wait = make(chan struct{})
		cs.waiters = append(cs.waiters, wait)
	}
	b.mu.Unlock()

	unsub := func() { b.unsubscribe(sub) }
	if first {
		if err := b.sendSubscribe(ch); err != nil {
			b.mu.Lock()
			running := b.ps != nil && !b.closed
			b.mu.Unlock()
			if !running {
				unsub()
				return nil, err
			}
			// The connection is failing: a replacement subscribes every
			// channel held, this one included; wait for its confirmation.
			b.requestRebuild()
		}
	}
	if wait != nil {
		timer := time.NewTimer(b.o.subscribeTimeout)
		defer timer.Stop()
		select {
		case <-wait:
		case <-timer.C:
			unsub()
			return nil, fmt.Errorf("redis backplane: no confirmation of the subscription to %q within %v", ch, b.o.subscribeTimeout)
		case <-b.ctx.Done():
			unsub()
			return nil, ErrClosed
		}
	}
	// Close also releases the waiters.
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		unsub()
		return nil, ErrClosed
	}
	return unsub, nil
}

// requestRebuild asks the receive loop for a new connection and wakes it by
// closing the current one.
func (b *PubSub) requestRebuild() {
	b.rebuild.Store(true)
	b.mu.Lock()
	ps := b.ps
	b.mu.Unlock()
	if ps != nil {
		_ = ps.Close()
	}
}

// sendSubscribe sends SUBSCRIBE, creating the PubSub connection and its
// receive loop for the first channel.
func (b *PubSub) sendSubscribe(ch string) error {
	b.initMu.Lock()
	defer b.initMu.Unlock()
	b.mu.Lock()
	ps, closed := b.ps, b.closed
	b.mu.Unlock()
	if closed {
		return ErrClosed
	}
	ctx, cancel := context.WithTimeout(b.ctx, b.o.subscribeTimeout)
	defer cancel()
	if ps != nil {
		return ps.Subscribe(ctx, ch)
	}
	ps = b.rdb.Subscribe(ctx)
	if err := ps.Subscribe(ctx, ch); err != nil {
		_ = ps.Close()
		return err
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = ps.Close()
		return ErrClosed
	}
	b.ps = ps
	b.recv = make(chan struct{})
	b.mu.Unlock()
	b.lastSeen.Store(time.Now().UnixNano())
	go b.receive()
	go b.watch()
	return nil
}

func (b *PubSub) unsubscribe(sub *psSub) {
	sub.once.Do(func() {
		sub.lane.close()
		b.mu.Lock()
		cs := b.chans[sub.channel]
		last := false
		if cs != nil {
			delete(cs.subs, sub)
			if len(cs.subs) == 0 {
				delete(b.chans, sub.channel)
				last = true
			}
		}
		b.mu.Unlock()
		if !last {
			return
		}
		if testHookBeforeUnsubscribe != nil {
			testHookBeforeUnsubscribe()
		}
		// Under initMu, which every SUBSCRIBE is sent under, and only if no
		// subscription took the channel again meanwhile: an UNSUBSCRIBE sent
		// after a newer SUBSCRIBE would leave that subscription deaf.
		b.initMu.Lock()
		defer b.initMu.Unlock()
		b.mu.Lock()
		ps, closed, again := b.ps, b.closed, b.chans[sub.channel] != nil
		b.mu.Unlock()
		if ps == nil || closed || again {
			return
		}
		ctx, cancel := context.WithTimeout(b.ctx, b.o.subscribeTimeout)
		defer cancel()
		if err := ps.Unsubscribe(ctx, sub.channel); err != nil {
			b.o.logger.Warn("redis backplane: unsubscribe failed", "channel", sub.channel, "err", err)
		}
	})
}

// receive reads the PubSub connection: confirmations to their waiters,
// messages to their subscriptions' lanes, never waiting on a handler. It
// reads without a deadline (a deadline that falls inside a message leaves
// half of it on the connection). A lost connection is re-established by
// go-redis, which subscribes again; one that went silent is replaced
// (watch). What was published meanwhile is lost; each outage is counted
// once in Reconnects.
func (b *PubSub) receive() {
	defer close(b.recv)
	down := false
	backoff := 50 * time.Millisecond
	rebuildDelay := 50 * time.Millisecond
	for b.ctx.Err() == nil {
		b.mu.Lock()
		ps := b.ps
		b.mu.Unlock()
		msg, err := ps.Receive(b.ctx)
		if err != nil {
			if b.ctx.Err() != nil {
				return
			}
			if !down {
				down = true
				b.stats.reconnects.Add(1)
				b.o.logger.Warn("redis backplane: Pub/Sub connection lost; updates published until it is back are lost", "err", err)
			}
			if b.rebuild.Swap(false) {
				err := b.replace()
				if err == nil {
					// Read the new connection at once: a backoff here would
					// let the watch find it silent and close it again.
					backoff, rebuildDelay = 50*time.Millisecond, 50*time.Millisecond
					continue
				}
				b.o.logger.Warn("redis backplane: Pub/Sub connection not rebuilt yet", "err", err)
				b.rebuild.Store(true)
				select {
				case <-time.After(rebuildDelay):
				case <-b.ctx.Done():
					return
				}
				rebuildDelay = min(2*rebuildDelay, time.Second)
				continue
			}
			select {
			case <-time.After(backoff):
			case <-b.ctx.Done():
				return
			}
			backoff = min(2*backoff, 2*time.Second)
			continue
		}
		b.lastSeen.Store(time.Now().UnixNano())
		if down {
			down = false
			b.o.logger.Info("redis backplane: Pub/Sub connection back")
		}
		backoff = 50 * time.Millisecond
		switch m := msg.(type) {
		case *redis.Subscription:
			if m.Kind == "subscribe" {
				b.ack(m.Channel)
			}
		case *redis.Message:
			b.route(m.Channel, []byte(m.Payload))
		}
	}
}

// watch pings an idle connection and, when nothing has come on it for
// deadAfter (a half-open TCP connection never errors), closes it and asks
// the receive loop for a new one.
func (b *PubSub) watch() {
	t := time.NewTicker(b.o.healthEvery)
	defer t.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-t.C:
		}
		if b.rebuild.Load() {
			continue // a replacement is on its way
		}
		idle := time.Since(time.Unix(0, b.lastSeen.Load()))
		b.mu.Lock()
		ps := b.ps
		b.mu.Unlock()
		if idle >= b.o.deadAfter {
			b.rebuild.Store(true)
			b.lastSeen.Store(time.Now().UnixNano())
			_ = ps.Close()
			continue
		}
		if idle >= b.o.healthEvery {
			ctx, cancel := context.WithTimeout(b.ctx, b.o.healthEvery)
			_ = ps.Ping(ctx)
			cancel()
		}
	}
}

// replace opens a new PubSub connection subscribed to every channel held.
func (b *PubSub) replace() error {
	if testHookBeforeReplace != nil {
		testHookBeforeReplace()
	}
	b.initMu.Lock()
	defer b.initMu.Unlock()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return ErrClosed
	}
	chans := make([]string, 0, len(b.chans))
	for ch := range b.chans {
		chans = append(chans, ch)
	}
	b.mu.Unlock()
	ctx, cancel := context.WithTimeout(b.ctx, b.o.subscribeTimeout)
	defer cancel()
	deadline := time.Now().Add(b.o.subscribeTimeout)
	ps := b.rdb.Subscribe(ctx)
	if len(chans) > 0 {
		if err := ps.Subscribe(ctx, chans...); err != nil {
			_ = ps.Close()
			return err
		}
		// Wait for every confirmation before using the connection: a
		// SUBSCRIBE lost on a silent network leaves its channels deaf on a
		// connection that still answers PING. What arrives meanwhile is
		// delivered; a timeout drops this connection (a deadline inside a
		// message never reaches a connection that is kept).
		pending := make(map[string]bool, len(chans))
		for _, ch := range chans {
			pending[ch] = true
		}
		for len(pending) > 0 {
			left := time.Until(deadline)
			if left <= 0 {
				_ = ps.Close()
				return fmt.Errorf("redis backplane: %d subscriptions not confirmed on the new connection", len(pending))
			}
			msg, err := ps.ReceiveTimeout(ctx, left)
			if err != nil {
				_ = ps.Close()
				return err
			}
			switch m := msg.(type) {
			case *redis.Subscription:
				if m.Kind == "subscribe" {
					delete(pending, m.Channel)
					b.ack(m.Channel)
				}
			case *redis.Message:
				b.route(m.Channel, []byte(m.Payload))
			}
		}
	}
	b.mu.Lock()
	old := b.ps
	b.ps = ps
	closed := b.closed
	b.mu.Unlock()
	b.lastSeen.Store(time.Now().UnixNano())
	_ = old.Close()
	if closed {
		_ = ps.Close()
	}
	return nil
}

func (b *PubSub) ack(ch string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cs := b.chans[ch]
	if cs == nil {
		return
	}
	cs.acked = true
	for _, w := range cs.waiters {
		close(w)
	}
	cs.waiters = nil
}

func (b *PubSub) route(ch string, msg []byte) {
	if len(msg) < originLen {
		b.o.logger.Warn("redis backplane: dropped a message without an origin", "channel", ch)
		return
	}
	if bytes.Equal(msg[:originLen], b.origin) {
		b.stats.ownSkipped.Add(1)
		return
	}
	payload := msg[originLen:]
	b.mu.Lock()
	cs := b.chans[ch]
	var lanes []*lane
	if cs != nil {
		for s := range cs.subs {
			lanes = append(lanes, s.lane)
		}
	}
	b.mu.Unlock()
	for i, l := range lanes {
		p := payload
		if i > 0 {
			p = append([]byte(nil), payload...)
		}
		l.push(p)
	}
}

// Close stops the Backplane: Publish and Subscribe return ErrClosed, queued
// publishes are sent within a short drain window, the PubSub connection is
// closed and every lane stops after its handler call in progress. It does
// not close the Redis client. Idempotent.
func (b *PubSub) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	ps, recv := b.ps, b.recv
	var lanes []*lane
	for _, cs := range b.chans {
		for s := range cs.subs {
			lanes = append(lanes, s.lane)
		}
		for _, w := range cs.waiters {
			close(w)
		}
	}
	b.chans = map[string]*channelState{}
	b.mu.Unlock()

	b.pub.close()
	b.cancel()
	if ps != nil {
		_ = ps.Close()
	}
	if recv != nil {
		select {
		case <-recv:
		case <-time.After(time.Second):
		}
	}
	for _, l := range lanes {
		l.close()
	}
	return nil
}
