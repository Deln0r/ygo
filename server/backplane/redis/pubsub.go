package redis

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Deln0r/ygo/server/backplane"
)

var _ backplane.Backplane = (*PubSub)(nil)

// testHookBeforeUnsubscribe, set by tests only, runs after the last
// subscription of a channel went and before its UNSUBSCRIBE is decided.
var testHookBeforeUnsubscribe func()

// PubSub is the Redis Pub/Sub Backplane (at-most-once). Construct with New.
type PubSub struct {
	rdb    redis.UniversalClient
	o      options
	origin []byte
	pub    *publisher
	stats  counters

	ctx    context.Context
	cancel context.CancelFunc

	initMu sync.Mutex // serializes creating the PubSub connection
	mu     sync.Mutex
	ps     *redis.PubSub
	chans  map[string]*channelState
	closed bool
	recv   chan struct{} // closed when the receive loop ends; nil before it starts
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
	if err := validateClient(rdb); err != nil {
		return nil, err
	}
	if o.prefix == "" {
		return nil, errors.New("redis backplane: empty prefix")
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &PubSub{rdb: rdb, o: o, origin: newOrigin(), chans: map[string]*channelState{}, ctx: ctx, cancel: cancel}
	b.pub = startPublisher(o, &b.stats, func(ctx context.Context, it pubItem) error {
		return rdb.Publish(ctx, it.target, it.payload).Err()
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
	return b.pub.publish(ctx, pubItem{target: b.channel(doc), payload: msg})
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
			unsub()
			return nil, err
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
	return unsub, nil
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
	go b.receive(ps)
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
// messages to their subscriptions' lanes, never waiting on a handler. A lost
// connection is re-established by go-redis, which subscribes again; what
// was published meanwhile is lost (counted in Reconnects).
func (b *PubSub) receive(ps *redis.PubSub) {
	defer close(b.recv)
	idle := time.Duration(0)
	backoff := 50 * time.Millisecond
	for b.ctx.Err() == nil {
		const wait = 2 * time.Second
		msg, err := ps.ReceiveTimeout(b.ctx, wait)
		if err != nil {
			if b.ctx.Err() != nil {
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				// A silent connection is checked now and then; a dead one
				// fails the PING and go-redis reconnects.
				if idle += wait; idle >= 30*time.Second {
					idle = 0
					pctx, cancel := context.WithTimeout(b.ctx, 5*time.Second)
					_ = ps.Ping(pctx)
					cancel()
				}
				continue
			}
			b.stats.reconnects.Add(1)
			b.o.logger.Warn("redis backplane: Pub/Sub connection lost; updates published meanwhile are lost", "err", err)
			select {
			case <-time.After(backoff):
			case <-b.ctx.Done():
				return
			}
			backoff = min(2*backoff, 2*time.Second)
			continue
		}
		idle, backoff = 0, 50*time.Millisecond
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
