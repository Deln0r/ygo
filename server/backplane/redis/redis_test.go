package redis

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	ygo "github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/server/backplane"
)

// breakable dials the Redis server and can cut every connection it made and
// refuse new ones until healed: an outage seen by one client only.
type breakable struct {
	addr   string
	mu     sync.Mutex
	conns  []net.Conn
	broken bool
}

func (b *breakable) dial(ctx context.Context, network, _ string) (net.Conn, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.broken {
		return nil, errors.New("test: network down")
	}
	c, err := (&net.Dialer{}).DialContext(ctx, network, b.addr)
	if err == nil {
		b.conns = append(b.conns, c)
	}
	return c, err
}

func (b *breakable) cut() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.broken = true
	for _, c := range b.conns {
		_ = c.Close()
	}
	b.conns = nil
}

func (b *breakable) heal() {
	b.mu.Lock()
	b.broken = false
	b.mu.Unlock()
}

func newClient(t *testing.T, m *miniredis.Miniredis) (*redis.Client, *breakable) {
	t.Helper()
	br := &breakable{addr: m.Addr()}
	c := redis.NewClient(&redis.Options{Addr: m.Addr(), Dialer: br.dial, MaxRetries: -1, DialTimeout: time.Second, ReadTimeout: 2 * time.Second})
	t.Cleanup(func() { _ = c.Close() })
	return c, br
}

type statser interface {
	backplane.Backplane
}

var transports = []struct {
	name string
	mk   func(rdb redis.UniversalClient, opts ...Option) (backplane.Backplane, error)
}{
	{"pubsub", func(r redis.UniversalClient, o ...Option) (backplane.Backplane, error) { return New(r, o...) }},
	{"streams", func(r redis.UniversalClient, o ...Option) (backplane.Backplane, error) { return NewStreams(r, o...) }},
	{"both", func(r redis.UniversalClient, o ...Option) (backplane.Backplane, error) { return NewBoth(r, o...) }},
}

// collector records what a handler got.
type collector struct {
	mu  sync.Mutex
	got [][]byte
}

func (c *collector) add(u []byte) {
	c.mu.Lock()
	c.got = append(c.got, append([]byte(nil), u...))
	c.mu.Unlock()
}

func (c *collector) snapshot() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]byte(nil), c.got...)
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func docPayload(b ...byte) []byte { return append([]byte{kindDocument}, b...) }

func awarePayload(b ...byte) []byte { return append([]byte{kindAwareness}, b...) }

// TestContract: for each transport, no self-delivery, order per kind, a
// publish right after Subscribe returns arrives, unsubscribe stops delivery,
// names map to distinct channels, Close refuses afterwards.
func TestContract(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			m := miniredis.RunT(t)
			ra, _ := newClient(t, m)
			rb, _ := newClient(t, m)
			a, err := tr.mk(ra)
			if err != nil {
				t.Fatal(err)
			}
			b, err := tr.mk(rb)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			defer b.Close()
			var own, got collector
			ua, err := a.Subscribe("doc", own.add)
			if err != nil {
				t.Fatal(err)
			}
			defer ua()
			ub, err := b.Subscribe("doc", got.add)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			for i := 0; i < 50; i++ {
				if err := a.Publish(ctx, "doc", docPayload(byte(i))); err != nil {
					t.Fatal(err)
				}
			}
			waitUntil(t, "50 updates", func() bool { return len(dedup(got.snapshot())) >= 50 })
			for i, u := range dedup(got.snapshot()) {
				if !bytes.Equal(u, docPayload(byte(i))) {
					t.Fatalf("update %d is %x", i, u)
				}
			}
			time.Sleep(100 * time.Millisecond)
			if n := len(own.snapshot()); n != 0 {
				t.Fatalf("the publisher got %d of its own updates", n)
			}
			// Unsubscribe stops delivery.
			ub()
			before := len(got.snapshot())
			_ = a.Publish(ctx, "doc", docPayload(99))
			time.Sleep(300 * time.Millisecond)
			if len(got.snapshot()) != before {
				t.Fatal("an unsubscribed handler got an update")
			}
			// Names that differ only in characters special somewhere.
			names := []string{"", ":", "*", "?", " ", "a:b", "a", "{x}"}
			cols := make([]*collector, len(names))
			for i, n := range names {
				cols[i] = &collector{}
				u, err := b.Subscribe(n, cols[i].add)
				if err != nil {
					t.Fatal(err)
				}
				defer u()
			}
			for i, n := range names {
				_ = a.Publish(ctx, n, docPayload(byte(i)))
			}
			for i := range names {
				i := i
				waitUntil(t, fmt.Sprintf("name %q", names[i]), func() bool { return len(cols[i].snapshot()) > 0 })
			}
			time.Sleep(200 * time.Millisecond)
			for i, c := range cols {
				for _, u := range dedup(c.snapshot()) {
					if !bytes.Equal(u, docPayload(byte(i))) {
						t.Fatalf("name %q got %x", names[i], u)
					}
				}
			}
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 32; i++ {
				if err := b.Publish(ctx, "doc", docPayload(1)); !errors.Is(err, ErrClosed) {
					t.Fatalf("Publish after Close: %v", err)
				}
			}
			if _, err := b.Subscribe("doc", got.add); !errors.Is(err, ErrClosed) {
				t.Fatalf("Subscribe after Close: %v", err)
			}
		})
	}
}

// dedup drops consecutive repeats (Both delivers each update twice).
func dedup(us [][]byte) [][]byte {
	var out [][]byte
	seen := map[string]bool{}
	for _, u := range us {
		if seen[string(u)] {
			continue
		}
		seen[string(u)] = true
		out = append(out, u)
	}
	return out
}

// TestSubscribeThenPublish: a publish right after Subscribe returns is
// delivered (the server subscribes before it loads a document).
func TestSubscribeThenPublish(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			m := miniredis.RunT(t)
			ra, _ := newClient(t, m)
			rb, _ := newClient(t, m)
			a, _ := tr.mk(ra)
			b, _ := tr.mk(rb)
			defer a.Close()
			defer b.Close()
			for i := 0; i < 20; i++ {
				var got collector
				name := fmt.Sprintf("doc-%d", i)
				u, err := b.Subscribe(name, got.add)
				if err != nil {
					t.Fatal(err)
				}
				_ = a.Publish(context.Background(), name, docPayload(7))
				waitUntil(t, name, func() bool { return len(got.snapshot()) > 0 })
				u()
			}
		})
	}
}

// arrayUpdates are n V1 updates, each pushing one item to "a", and the
// state holding all of them.
func arrayUpdates(t *testing.T, n int) ([][]byte, []byte) {
	t.Helper()
	d := ygo.NewDoc()
	var ups [][]byte
	for i := 0; i < n; i++ {
		sv := ygo.EncodeStateVector(d)
		txn := d.WriteTxn()
		ygo.ArrayIn(txn, "a").Push(txn, i)
		txn.Commit()
		u, err := ygo.EncodeDiff(d, sv)
		if err != nil {
			t.Fatal(err)
		}
		ups = append(ups, u)
	}
	return ups, ygo.EncodeStateAsUpdate(d)
}

func itemsOf(t *testing.T, updates [][]byte) int {
	t.Helper()
	d := ygo.NewDoc()
	for _, u := range updates {
		if len(u) == 0 || u[0] != kindDocument {
			continue
		}
		if err := ygo.ApplyUpdate(d, u[1:]); err != nil {
			t.Fatal(err)
		}
	}
	txn := d.WriteTxn()
	defer txn.Commit()
	return int(ygo.ArrayIn(txn, "a").Len())
}

// TestLane_Coalesces: a lane whose handler is held merges the queued
// document updates, losing none.
func TestLane_Coalesces(t *testing.T) {
	ups, _ := arrayUpdates(t, 300)
	var stats counters
	release := make(chan struct{})
	var got collector
	l := newLane(func(u []byte) { <-release; got.add(u) }, options{laneCap: 16, logger: defaultOptions("x").logger}, &stats)
	defer l.close()
	for _, u := range ups {
		l.push(append([]byte{kindDocument}, u...))
	}
	close(release)
	waitUntil(t, "all items", func() bool { return itemsOf(t, got.snapshot()) == 300 })
	if stats.coalesced.Load() == 0 || len(got.snapshot()) >= 300 {
		t.Fatalf("nothing merged: %d deliveries, %d coalesced", len(got.snapshot()), stats.coalesced.Load())
	}
}

// TestLane_AwarenessKeepsLatest and hard drops of what cannot merge.
func TestLane_AwarenessAndHardDrops(t *testing.T) {
	var stats counters
	release := make(chan struct{})
	var got collector
	l := newLane(func(u []byte) { <-release; got.add(u) }, options{laneCap: 4, logger: defaultOptions("x").logger}, &stats)
	defer l.close()
	l.push(docPayload(1, 2, 3)) // held by the handler
	time.Sleep(20 * time.Millisecond)
	for i := 0; i < 5; i++ {
		l.push(awarePayload(byte(i)))
	}
	for i := 0; i < 30; i++ {
		l.push(docPayload(0xff, 0xff)) // not an update: cannot merge
	}
	close(release)
	waitUntil(t, "the latest presence", func() bool {
		for _, u := range got.snapshot() {
			if bytes.Equal(u, awarePayload(4)) {
				return true
			}
		}
		return false
	})
	for _, u := range got.snapshot() {
		if u[0] == kindAwareness && !bytes.Equal(u, awarePayload(4)) {
			t.Fatalf("an older presence update was delivered: %x", u)
		}
	}
	if stats.superseded.Load() != 4 || stats.hardDrops.Load() == 0 {
		t.Fatalf("superseded %d, hard drops %d", stats.superseded.Load(), stats.hardDrops.Load())
	}
}

// TestIsolation: a document whose handler is stuck does not hold another.
func TestIsolation(t *testing.T) {
	for _, tr := range transports[:2] {
		t.Run(tr.name, func(t *testing.T) {
			m := miniredis.RunT(t)
			ra, _ := newClient(t, m)
			rb, _ := newClient(t, m)
			a, _ := tr.mk(ra)
			b, _ := tr.mk(rb, WithReaders(1))
			defer a.Close()
			defer b.Close()
			stuck := make(chan struct{})
			defer close(stuck)
			var slow atomic.Int64
			u1, _ := b.Subscribe("slow", func([]byte) { slow.Add(1); <-stuck })
			defer u1()
			var fast collector
			u2, _ := b.Subscribe("fast", fast.add)
			defer u2()
			ctx := context.Background()
			for i := 0; i < 100; i++ {
				_ = a.Publish(ctx, "slow", docPayload(1))
			}
			for i := 0; i < 10; i++ {
				_ = a.Publish(ctx, "fast", docPayload(byte(i)))
			}
			waitUntil(t, "the fast document", func() bool { return len(fast.snapshot()) == 10 })
		})
	}
}

// TestBurstLosesNothing: thousands of updates to a document with a slow
// handler all reach it (merged), past go-redis's own buffer of 100.
func TestBurstLosesNothing(t *testing.T) {
	ups, _ := arrayUpdates(t, 2000)
	for _, tr := range transports[:2] {
		t.Run(tr.name, func(t *testing.T) {
			m := miniredis.RunT(t)
			ra, _ := newClient(t, m)
			rb, _ := newClient(t, m)
			a, _ := tr.mk(ra, WithMaxLen(10000))
			b, _ := tr.mk(rb, WithMaxLen(10000))
			defer a.Close()
			defer b.Close()
			var got collector
			u, _ := b.Subscribe("doc", func(p []byte) { time.Sleep(time.Millisecond); got.add(p) })
			defer u()
			ctx := context.Background()
			for _, up := range ups {
				if err := a.Publish(ctx, "doc", append([]byte{kindDocument}, up...)); err != nil {
					t.Fatal(err)
				}
			}
			waitUntil(t, "2000 items", func() bool { return itemsOf(t, got.snapshot()) == 2000 })
		})
	}
}

// TestPubSub_ResubscribeRace: subscribing and unsubscribing one document in
// a loop leaves the last subscription receiving.
func TestPubSub_ResubscribeRace(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, _ := newClient(t, m)
	a, _ := New(ra)
	b, _ := New(rb)
	defer a.Close()
	defer b.Close()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				u, err := b.Subscribe("doc", func([]byte) {})
				if err != nil {
					t.Error(err)
					return
				}
				u()
			}
		}()
	}
	wg.Wait()
	var got collector
	u, err := b.Subscribe("doc", got.add)
	if err != nil {
		t.Fatal(err)
	}
	defer u()
	_ = a.Publish(context.Background(), "doc", docPayload(5))
	waitUntil(t, "the last subscription", func() bool { return len(got.snapshot()) == 1 })
}

// TestPubSub_Reconnect: a lost connection is counted and re-established;
// later updates arrive.
func TestPubSub_Reconnect(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, br := newClient(t, m)
	a, _ := New(ra)
	b, _ := New(rb)
	defer a.Close()
	defer b.Close()
	var got collector
	u, _ := b.Subscribe("doc", got.add)
	defer u()
	br.cut()
	time.Sleep(300 * time.Millisecond)
	br.heal()
	waitUntil(t, "a reconnect", func() bool { return b.Stats().Reconnects > 0 })
	deadline := time.Now().Add(10 * time.Second)
	for len(got.snapshot()) == 0 && time.Now().Before(deadline) {
		_ = a.Publish(context.Background(), "doc", docPayload(1))
		time.Sleep(100 * time.Millisecond)
	}
	if len(got.snapshot()) == 0 {
		t.Fatal("nothing arrived after the reconnect")
	}
}

// TestStreams_ReplayAndPresenceTail: document updates published before a
// subscription are replayed from the oldest; presence from before is not.
func TestStreams_ReplayAndPresenceTail(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, _ := newClient(t, m)
	a, _ := NewStreams(ra)
	b, _ := NewStreams(rb)
	defer a.Close()
	defer b.Close()
	ctx := context.Background()
	_ = a.Publish(ctx, "doc", docPayload(1))
	_ = a.Publish(ctx, "doc", awarePayload(1))
	waitUntil(t, "the entries", func() bool { return a.Stats().Published == 2 })
	var got collector
	u, _ := b.Subscribe("doc", got.add)
	defer u()
	_ = a.Publish(ctx, "doc", awarePayload(2))
	waitUntil(t, "the replay and the new presence", func() bool { return len(got.snapshot()) == 2 })
	time.Sleep(200 * time.Millisecond)
	for _, p := range got.snapshot() {
		if bytes.Equal(p, awarePayload(1)) {
			t.Fatal("presence from before the subscription was replayed")
		}
	}
}

// TestStreams_StalePresenceSkipped: a presence entry older than 30 s is not
// delivered.
func TestStreams_StalePresenceSkipped(t *testing.T) {
	m := miniredis.RunT(t)
	rb, _ := newClient(t, m)
	b, _ := NewStreams(rb)
	defer b.Close()
	var got collector
	u, _ := b.Subscribe("doc", got.add)
	defer u()
	key := b.keys("doc")[awareIdx]
	if _, err := m.XAdd(key, "1000-0", []string{"o", "someone", "d", string(awarePayload(9))}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the stale entry skipped", func() bool { return b.Stats().StaleAwareness == 1 })
	if len(got.snapshot()) != 0 {
		t.Fatal("stale presence delivered")
	}
}

// TestStreams_ResumeAfterOutage: what another instance published while a
// reader's connection was down arrives once it is back.
func TestStreams_ResumeAfterOutage(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, br := newClient(t, m)
	a, _ := NewStreams(ra)
	b, _ := NewStreams(rb)
	defer a.Close()
	defer b.Close()
	var got collector
	u, _ := b.Subscribe("doc", got.add)
	defer u()
	br.cut()
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		_ = a.Publish(ctx, "doc", docPayload(byte(i)))
	}
	waitUntil(t, "the publishes", func() bool { return a.Stats().Published == 10 })
	time.Sleep(600 * time.Millisecond)
	if n := len(got.snapshot()); n != 0 {
		t.Fatalf("%d updates arrived through the cut", n)
	}
	br.heal()
	waitUntil(t, "the updates from the outage", func() bool { return len(got.snapshot()) == 10 })
}

// TestStreams_GapDetected: a stream trimmed past a reader during an outage
// is reported.
func TestStreams_GapDetected(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, br := newClient(t, m)
	a, _ := NewStreams(ra, WithMaxLen(5))
	b, _ := NewStreams(rb, WithMaxLen(5))
	defer a.Close()
	defer b.Close()
	var got collector
	u, _ := b.Subscribe("doc", got.add)
	defer u()
	ctx := context.Background()
	_ = a.Publish(ctx, "doc", docPayload(0))
	waitUntil(t, "the first update", func() bool { return len(got.snapshot()) == 1 })
	br.cut()
	for i := 1; i <= 50; i++ {
		_ = a.Publish(ctx, "doc", docPayload(byte(i)))
	}
	waitUntil(t, "the publishes", func() bool { return a.Stats().Published == 51 })
	key := b.keys("doc")[docIdx]
	_, _ = ra.XTrimMaxLen(ctx, key, 5).Result()
	time.Sleep(300 * time.Millisecond)
	br.heal()
	waitUntil(t, "the gap", func() bool { return b.Stats().Gaps > 0 })
}

// TestStreams_WrongTypeQuarantined: a key holding a string stops its own
// document, not the others read with it.
func TestStreams_WrongTypeQuarantined(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, _ := newClient(t, m)
	a, _ := NewStreams(ra)
	b, _ := NewStreams(rb, WithReaders(1))
	defer a.Close()
	defer b.Close()
	if err := m.Set(b.keys("bad")[docIdx], "not a stream"); err != nil {
		t.Fatal(err)
	}
	ub, _ := b.Subscribe("bad", func([]byte) {})
	defer ub()
	var got collector
	ug, _ := b.Subscribe("good", got.add)
	defer ug()
	_ = a.Publish(context.Background(), "good", docPayload(1))
	waitUntil(t, "the good document", func() bool { return len(got.snapshot()) == 1 })
}

// TestStreams_ManyBatches: a reader with more documents than one read holds
// still delivers to the last of them promptly.
func TestStreams_ManyBatches(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, _ := newClient(t, m)
	a, _ := NewStreams(ra)
	b, _ := NewStreams(rb, WithReaders(1))
	defer a.Close()
	defer b.Close()
	var got collector
	for i := 0; i < 600; i++ {
		h := func([]byte) {}
		if i == 599 {
			h = got.add
		}
		u, err := b.Subscribe(fmt.Sprintf("doc-%03d", i), h)
		if err != nil {
			t.Fatal(err)
		}
		defer u()
	}
	start := time.Now()
	_ = a.Publish(context.Background(), "doc-599", docPayload(1))
	waitUntil(t, "the last document", func() bool { return len(got.snapshot()) == 1 })
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("took %v", d)
	}
}

// TestStreams_KeysTrimAndExpiry: key names, approximate trimming and the
// idle expiry set with each append.
func TestStreams_KeysTrimAndExpiry(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	a, _ := NewStreams(ra, WithMaxLen(10), WithKeyTTL(time.Minute))
	defer a.Close()
	ctx := context.Background()
	for i := 0; i < 100; i++ {
		_ = a.Publish(ctx, "doc", docPayload(byte(i)))
	}
	waitUntil(t, "the publishes", func() bool { return a.Stats().Published == 100 })
	key := "{" + DefaultStreamPrefix + "}d:ZG9j"
	if !m.Exists(key) {
		t.Fatalf("no key %s: %v", key, m.Keys())
	}
	if ttl := m.TTL(key); ttl <= 0 || ttl > time.Minute {
		t.Fatalf("TTL %v", ttl)
	}
	if n, _ := ra.XLen(ctx, key).Result(); n > 20 {
		t.Fatalf("%d entries kept", n)
	}
}

// TestOptionsRefused: replica reads, braces in a prefix, read blocks out of
// range.
func TestOptionsRefused(t *testing.T) {
	cc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{"127.0.0.1:1"}, ReadOnly: true})
	defer cc.Close()
	if _, err := New(cc); err == nil {
		t.Error("a read-only cluster client was taken")
	}
	m := miniredis.RunT(t)
	r, _ := newClient(t, m)
	for _, opts := range [][]Option{{WithPrefix("a{b}")}, {WithReadBlock(time.Second)}, {WithReadBlock(0)}, {WithReaders(0)}} {
		if s, err := NewStreams(r, opts...); err == nil {
			_ = s.Close()
			t.Errorf("options %d taken", len(opts))
		}
	}
}

// TestClose_NoGoroutinesLeft: after Close every goroutine of the backplane
// ends.
func TestClose_NoGoroutinesLeft(t *testing.T) {
	m := miniredis.RunT(t)
	for _, tr := range transports {
		r, _ := newClient(t, m)
		before := runtime.NumGoroutine()
		b, _ := tr.mk(r)
		for i := 0; i < 10; i++ {
			u, _ := b.Subscribe(fmt.Sprintf("d%d", i), func([]byte) {})
			_ = u
		}
		_ = b.Publish(context.Background(), "d1", docPayload(1))
		_ = b.Close()
		_ = r.Close()
		waitUntil(t, tr.name+" goroutines", func() bool { return runtime.NumGoroutine() <= before+2 })
	}
}

var _ statser = (*PubSub)(nil)

// TestPubSub_UnsubscribeAfterNewerSubscribe: the last subscription of a
// channel goes, and before its UNSUBSCRIBE is decided a new subscription
// takes the channel: the UNSUBSCRIBE is not sent, and the new one hears.
func TestPubSub_UnsubscribeAfterNewerSubscribe(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, _ := newClient(t, m)
	a, _ := New(ra)
	b, _ := New(rb)
	defer a.Close()
	defer b.Close()
	old, err := b.Subscribe("doc", func([]byte) {})
	if err != nil {
		t.Fatal(err)
	}
	var got collector
	resubscribed := make(chan struct{})
	var newer func()
	testHookBeforeUnsubscribe = func() {
		testHookBeforeUnsubscribe = nil
		go func() {
			var err error
			newer, err = b.Subscribe("doc", got.add)
			if err != nil {
				t.Error(err)
			}
			close(resubscribed)
		}()
		<-resubscribed
	}
	defer func() { testHookBeforeUnsubscribe = nil }()
	old()
	<-resubscribed
	defer newer()
	time.Sleep(100 * time.Millisecond)
	_ = a.Publish(context.Background(), "doc", docPayload(3))
	waitUntil(t, "the newer subscription", func() bool { return len(got.snapshot()) == 1 })
}

// TestBoth_HandlerOneAtATime: Both calls the handler one update at a time
// across its two transports.
func TestBoth_HandlerOneAtATime(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, _ := newClient(t, m)
	a, _ := NewBoth(ra)
	b, _ := NewBoth(rb)
	defer a.Close()
	defer b.Close()
	var inflight, overlap, calls atomic.Int64
	u, _ := b.Subscribe("doc", func([]byte) {
		if inflight.Add(1) > 1 {
			overlap.Add(1)
		}
		time.Sleep(2 * time.Millisecond)
		inflight.Add(-1)
		calls.Add(1)
	})
	defer u()
	for i := 0; i < 100; i++ {
		_ = a.Publish(context.Background(), "doc", docPayload(byte(i)))
	}
	waitUntil(t, "the calls", func() bool { return calls.Load() >= 100 })
	if overlap.Load() > 0 {
		t.Fatalf("%d overlapping calls", overlap.Load())
	}
}
