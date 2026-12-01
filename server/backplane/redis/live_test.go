package redis

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// liveClient connects to the real Redis at YGO_REDIS_ADDR (CI runs one), or
// skips. Each test gets its own prefix.
func liveClient(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("YGO_REDIS_ADDR")
	if addr == "" {
		t.Skip("YGO_REDIS_ADDR not set")
	}
	c := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("Redis at %s: %v", addr, err)
	}
	return c
}

func livePrefix(t *testing.T) string {
	return fmt.Sprintf("ygotest:%s:%d", t.Name(), time.Now().UnixNano())
}

// TestLive_ContractAndBurst: the contract and a burst on a real Redis.
func TestLive_ContractAndBurst(t *testing.T) {
	ups, _ := arrayUpdates(t, 1000)
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			ra, rb := liveClient(t), liveClient(t)
			p := WithPrefix(livePrefix(t))
			a, err := tr.mk(ra, p, WithMaxLen(5000), WithPublishQueue(4096))
			if err != nil {
				t.Fatal(err)
			}
			b, err := tr.mk(rb, p, WithMaxLen(5000))
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			defer b.Close()
			var own, got collector
			ua, _ := a.Subscribe("doc", own.add)
			defer ua()
			ub, err := b.Subscribe("doc", func(u []byte) { time.Sleep(200 * time.Microsecond); got.add(u) })
			if err != nil {
				t.Fatal(err)
			}
			defer ub()
			for _, u := range ups {
				if err := a.Publish(context.Background(), "doc", append([]byte{kindDocument}, u...)); err != nil {
					t.Fatal(err)
				}
			}
			waitUntil(t, "1000 items", func() bool { return itemsOf(t, got.snapshot()) == 1000 })
			if len(own.snapshot()) != 0 {
				t.Fatal("self-delivery")
			}
		})
	}
}

// TestLive_StreamsKilledReader: a reader whose connection Redis kills
// (CLIENT KILL) resumes without loss.
func TestLive_StreamsKilledReader(t *testing.T) {
	ra, rb, admin := liveClient(t), liveClient(t), liveClient(t)
	p := WithPrefix(livePrefix(t))
	a, _ := NewStreams(ra, p)
	b, _ := NewStreams(rb, p)
	defer a.Close()
	defer b.Close()
	var got collector
	u, _ := b.Subscribe("doc", got.add)
	defer u()
	ctx := context.Background()
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				_ = admin.ClientKillByFilter(ctx, "TYPE", "normal", "SKIPME", "yes").Err()
			}
		}
	}()
	for i := 0; i < 200; i++ {
		_ = a.Publish(ctx, "doc", docPayload(byte(i)))
		time.Sleep(time.Millisecond)
	}
	close(stop)
	// Appends that hit a killed connection are retried.
	waitUntil(t, "a's publishes", func() bool { return a.Stats().Published == 200 })
	waitUntil(t, "every update", func() bool { return len(dedup(got.snapshot())) == 200 })
}

// TestLive_StreamsGap: Redis 7 records deletions; a reader cut off while its
// stream is trimmed past it reports the gap.
func TestLive_StreamsGap(t *testing.T) {
	ra, admin := liveClient(t), liveClient(t)
	addr := os.Getenv("YGO_REDIS_ADDR")
	br := &breakable{addr: addr}
	rb := redis.NewClient(&redis.Options{Addr: addr, Dialer: br.dial, MaxRetries: -1})
	defer rb.Close()
	p := WithPrefix(livePrefix(t))
	a, _ := NewStreams(ra, p, WithMaxLen(5))
	b, _ := NewStreams(rb, p, WithMaxLen(5))
	defer a.Close()
	defer b.Close()
	var got collector
	u, _ := b.Subscribe("doc", got.add)
	defer u()
	ctx := context.Background()
	_ = a.Publish(ctx, "doc", docPayload(0))
	waitUntil(t, "the first update", func() bool { return len(got.snapshot()) == 1 })
	br.cut()
	for i := 1; i <= 100; i++ {
		_ = a.Publish(ctx, "doc", docPayload(byte(i)))
	}
	waitUntil(t, "the publishes", func() bool { return a.Stats().Published == 101 })
	_ = admin.XTrimMaxLen(ctx, b.keys("doc")[docIdx], 5).Err()
	time.Sleep(300 * time.Millisecond)
	br.heal()
	waitUntil(t, "the gap", func() bool { return b.Stats().Gaps > 0 })
}

// TestLive_PubSubKilled: a Pub/Sub connection Redis kills is re-established
// and later updates arrive.
func TestLive_PubSubKilled(t *testing.T) {
	ra, rb, admin := liveClient(t), liveClient(t), liveClient(t)
	p := WithPrefix(livePrefix(t))
	a, _ := New(ra, p)
	b, _ := New(rb, p)
	defer a.Close()
	defer b.Close()
	var got collector
	u, _ := b.Subscribe("doc", got.add)
	defer u()
	ctx := context.Background()
	if err := admin.ClientKillByFilter(ctx, "TYPE", "pubsub").Err(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the reconnect", func() bool { return b.Stats().Reconnects > 0 })
	deadline := time.Now().Add(10 * time.Second)
	for len(got.snapshot()) == 0 && time.Now().Before(deadline) {
		_ = a.Publish(ctx, "doc", docPayload(1))
		time.Sleep(100 * time.Millisecond)
	}
	if len(got.snapshot()) == 0 {
		t.Fatal("nothing arrived after the reconnect")
	}
}

// TestLive_WrongTypeQuarantined: Redis refuses XREAD on a key holding a
// string (WRONGTYPE); that document is quarantined and the others read with
// it go on.
func TestLive_WrongTypeQuarantined(t *testing.T) {
	ra, rb, admin := liveClient(t), liveClient(t), liveClient(t)
	p := WithPrefix(livePrefix(t))
	a, _ := NewStreams(ra, p)
	b, _ := NewStreams(rb, p, WithReaders(1))
	defer a.Close()
	defer b.Close()
	ctx := context.Background()
	// A subscription to a key that already holds a string fails outright.
	if err := admin.Set(ctx, b.keys("bad0")[docIdx], "not a stream", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Subscribe("bad0", func([]byte) {}); err == nil {
		t.Fatal("a subscription to a string key succeeded")
	}
	ub, err := b.Subscribe("bad", func([]byte) {})
	if err != nil {
		t.Fatal(err)
	}
	defer ub()
	// One that turns into a string later is quarantined.
	if err := admin.Set(ctx, b.keys("bad")[docIdx], "not a stream", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	var got collector
	ug, _ := b.Subscribe("good", got.add)
	defer ug()
	_ = a.Publish(ctx, "good", docPayload(1))
	waitUntil(t, "the good document", func() bool { return len(got.snapshot()) == 1 })
}
