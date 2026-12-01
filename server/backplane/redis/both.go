package redis

import (
	"context"
	"errors"
	"sync"

	"github.com/redis/go-redis/v9"

	"github.com/Deln0r/ygo/server/backplane"
)

var _ backplane.Backplane = (*Both)(nil)

// Both publishes on Pub/Sub and Streams and subscribes to both, for moving a
// running deployment from one transport to the other: move every instance
// to Both, then every instance to the target. An update usually arrives
// twice, which is harmless (updates are idempotent). Construct with NewBoth.
type Both struct {
	ps *PubSub
	st *Streams
}

// NewBoth returns a Backplane on both transports over rdb. The options apply
// to both; WithPrefix, when given, is the channel prefix of the Pub/Sub side
// and the hash tag of the Streams side, so it has to match the prefix of the
// instances it moves from and to.
func NewBoth(rdb redis.UniversalClient, opts ...Option) (*Both, error) {
	ps, err := New(rdb, opts...)
	if err != nil {
		return nil, err
	}
	st, err := NewStreams(rdb, opts...)
	if err != nil {
		_ = ps.Close()
		return nil, err
	}
	return &Both{ps: ps, st: st}, nil
}

// Stats returns what each side did so far.
func (b *Both) Stats() (pubsub, streams Stats) { return b.ps.Stats(), b.st.Stats() }

// Publish queues update on both transports.
func (b *Both) Publish(ctx context.Context, doc string, update []byte) error {
	return errors.Join(b.ps.Publish(ctx, doc, update), b.st.Publish(ctx, doc, update))
}

// Subscribe subscribes to both transports; onUpdate is called one update at
// a time across them.
func (b *Both) Subscribe(doc string, onUpdate func(update []byte)) (func(), error) {
	var mu sync.Mutex
	serial := func(u []byte) {
		mu.Lock()
		defer mu.Unlock()
		onUpdate(u)
	}
	u1, err := b.ps.Subscribe(doc, serial)
	if err != nil {
		return nil, err
	}
	u2, err := b.st.Subscribe(doc, serial)
	if err != nil {
		u1()
		return nil, err
	}
	return func() { u1(); u2() }, nil
}

// Close closes both sides.
func (b *Both) Close() error {
	return errors.Join(b.ps.Close(), b.st.Close())
}
