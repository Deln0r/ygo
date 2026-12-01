package redis

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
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
// refuse new ones until healed (an outage seen by one client only), make its
// connections swallow writes and stall reads (a half-open connection), or
// make them deliver a few bytes at a time (a slow link).
type breakable struct {
	addr      string
	mu        sync.Mutex
	conns     []net.Conn
	broken    bool
	blackhole bool
	slow      bool
	// dropSubscribe swallows the next SUBSCRIBE written, the connection
	// otherwise working.
	dropSubscribe bool
	dropped       int
}

func (b *breakable) dial(ctx context.Context, network, _ string) (net.Conn, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.broken {
		return nil, errors.New("test: network down")
	}
	c, err := (&net.Dialer{}).DialContext(ctx, network, b.addr)
	if err != nil {
		return nil, err
	}
	w := &wconn{Conn: c, b: b}
	b.conns = append(b.conns, w)
	return w, nil
}

func (b *breakable) set(blackhole, slow bool) {
	b.mu.Lock()
	b.blackhole, b.slow = blackhole, slow
	b.mu.Unlock()
}

type wconn struct {
	net.Conn
	b        *breakable
	closed   atomic.Bool
	deadline atomic.Int64
}

func (c *wconn) modes() (bool, bool) {
	c.b.mu.Lock()
	defer c.b.mu.Unlock()
	return c.b.blackhole, c.b.slow
}

func (c *wconn) Read(p []byte) (int, error) {
	for {
		bh, slow := c.modes()
		if !bh {
			if slow {
				time.Sleep(20 * time.Millisecond)
				p = p[:min(len(p), 64)]
			}
			return c.Conn.Read(p)
		}
		if c.closed.Load() {
			return 0, net.ErrClosed
		}
		if d := c.deadline.Load(); d != 0 && time.Now().UnixNano() > d {
			return 0, os.ErrDeadlineExceeded
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (c *wconn) Write(p []byte) (int, error) {
	if bh, _ := c.modes(); bh {
		return len(p), nil
	}
	c.b.mu.Lock()
	drop := c.b.dropSubscribe && bytes.Contains(bytes.ToLower(p), []byte("\r\nsubscribe\r\n"))
	if drop {
		c.b.dropSubscribe = false
		c.b.dropped++
	}
	c.b.mu.Unlock()
	if drop {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *wconn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func (c *wconn) SetDeadline(t time.Time) error {
	c.SetReadDeadline(t)
	return c.Conn.SetDeadline(t)
}

func (c *wconn) SetReadDeadline(t time.Time) error {
	if t.IsZero() {
		c.deadline.Store(0)
	} else {
		c.deadline.Store(t.UnixNano())
	}
	return c.Conn.SetReadDeadline(t)
}

func withHealth(every, dead time.Duration) Option {
	return func(o *options) { o.healthEvery, o.deadAfter = every, dead }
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
	if stats.merged.Load() != 4 || stats.hardDrops.Load() == 0 {
		t.Fatalf("merged %d, hard drops %d", stats.merged.Load(), stats.hardDrops.Load())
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
	if n := b.Stats().Reconnects; n != 1 {
		t.Fatalf("one outage counted %d times", n)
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
	waitUntil(t, "the replay", func() bool { return len(got.snapshot()) >= 1 })
	// Alone, so a lane merging queued presence cannot hide it.
	time.Sleep(300 * time.Millisecond)
	for _, p := range got.snapshot() {
		if p[0] == kindAwareness {
			t.Fatal("presence from before the subscription was replayed")
		}
	}
	_ = a.Publish(ctx, "doc", awarePayload(2))
	waitUntil(t, "the new presence", func() bool { return len(got.snapshot()) == 2 })
	if p := got.snapshot()[1]; !bytes.Equal(p, awarePayload(2)) {
		t.Fatalf("presence %x", p)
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
	ub, err := b.Subscribe("bad", func([]byte) {})
	if err != nil {
		t.Fatal(err)
	}
	defer ub()
	// The key turns into a string after the subscription.
	if err := m.Set(b.keys("bad")[docIdx], "not a stream"); err != nil {
		t.Fatal(err)
	}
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

// awareness builds a y-protocols awareness update with one entry per
// (client, clock, state).
func awareness(entries ...[3]any) []byte {
	b := []byte{kindAwareness}
	b = appendUvarint(b, uint64(len(entries)))
	for _, e := range entries {
		b = appendUvarint(b, e[0].(uint64))
		b = appendUvarint(b, e[1].(uint64))
		st := e[2].(string)
		b = appendUvarint(b, uint64(len(st)))
		b = append(b, st...)
	}
	return b
}

func appendUvarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

// TestLane_PresenceMergedPerClient: queued presence from two clients is
// merged, each client's latest state kept.
func TestLane_PresenceMergedPerClient(t *testing.T) {
	var stats counters
	release := make(chan struct{})
	var got collector
	l := newLane(func(u []byte) { <-release; got.add(u) }, options{laneCap: 4, logger: defaultOptions("x").logger}, &stats)
	defer l.close()
	l.push(docPayload(1)) // held by the handler
	time.Sleep(20 * time.Millisecond)
	l.push(awareness([3]any{uint64(1), uint64(1), `{"a":1}`}))
	l.push(awareness([3]any{uint64(2), uint64(5), `{"b":5}`}))
	l.push(awareness([3]any{uint64(1), uint64(2), `{"a":2}`}))
	close(release)
	want := awareness([3]any{uint64(1), uint64(2), `{"a":2}`}, [3]any{uint64(2), uint64(5), `{"b":5}`})
	waitUntil(t, "the merged presence", func() bool {
		for _, u := range got.snapshot() {
			if bytes.Equal(u, want) {
				return true
			}
		}
		return false
	})
}

// TestPubSub_SlowFrameNotLost: a message that takes seconds to arrive on a
// slow link is delivered whole, with no reconnect.
func TestPubSub_SlowFrameNotLost(t *testing.T) {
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
	br.set(false, true)
	// A read already in progress takes what comes in one call; a small
	// message ends it, so the big one is read slowly.
	_ = a.Publish(context.Background(), "doc", docPayload(1))
	waitUntil(t, "the small message", func() bool { return len(got.snapshot()) == 1 })
	big := docPayload(bytes.Repeat([]byte{7}, 12000)...)
	start := time.Now()
	_ = a.Publish(context.Background(), "doc", big)
	waitUntil(t, "the slow message", func() bool { return len(got.snapshot()) == 2 })
	if time.Since(start) < 2*time.Second {
		t.Fatalf("the message took only %v: the link was not slow", time.Since(start))
	}
	if !bytes.Equal(got.snapshot()[1], big) || b.Stats().Reconnects != 0 {
		t.Fatalf("reconnects %d", b.Stats().Reconnects)
	}
}

// TestPubSub_SilentConnectionReplaced: a connection that stops answering
// without an error (half-open) is replaced, and updates arrive again.
func TestPubSub_SilentConnectionReplaced(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, br := newClient(t, m)
	a, _ := New(ra)
	b, _ := New(rb, withHealth(50*time.Millisecond, 300*time.Millisecond))
	defer a.Close()
	defer b.Close()
	var got collector
	u, _ := b.Subscribe("doc", got.add)
	defer u()
	br.set(true, false)
	waitUntil(t, "the silent connection noticed", func() bool { return b.Stats().Reconnects > 0 })
	br.set(false, false)
	deadline := time.Now().Add(10 * time.Second)
	for len(got.snapshot()) == 0 && time.Now().Before(deadline) {
		_ = a.Publish(context.Background(), "doc", docPayload(1))
		time.Sleep(50 * time.Millisecond)
	}
	if len(got.snapshot()) == 0 {
		t.Fatal("nothing arrived after the connection was replaced")
	}
}

// TestPubSub_SubscribeTimeoutRollsBack: a SUBSCRIBE Redis never confirms
// fails within the timeout and leaves nothing behind.
func TestPubSub_SubscribeTimeoutRollsBack(t *testing.T) {
	m := miniredis.RunT(t)
	rb, br := newClient(t, m)
	b, _ := New(rb, WithSubscribeTimeout(300*time.Millisecond))
	defer b.Close()
	u, err := b.Subscribe("first", func([]byte) {})
	if err != nil {
		t.Fatal(err)
	}
	defer u()
	br.set(true, false)
	start := time.Now()
	if _, err := b.Subscribe("second", func([]byte) {}); err == nil {
		t.Fatal("an unconfirmed subscription succeeded")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
	b.mu.Lock()
	_, left := b.chans[b.channel("second")]
	b.mu.Unlock()
	if left {
		t.Fatal("the failed subscription left its channel state")
	}
}

// TestStreams_PublishRetried: appends that fail while the publisher's
// connection is down are retried and all arrive.
func TestStreams_PublishRetried(t *testing.T) {
	m := miniredis.RunT(t)
	ra, bra := newClient(t, m)
	rb, _ := newClient(t, m)
	a, _ := NewStreams(ra)
	b, _ := NewStreams(rb)
	defer a.Close()
	defer b.Close()
	var got collector
	u, _ := b.Subscribe("doc", got.add)
	defer u()
	bra.cut()
	for i := 0; i < 10; i++ {
		if err := a.Publish(context.Background(), "doc", docPayload(byte(i))); err != nil {
			t.Fatal(err)
		}
	}
	// Longer than the client's own dial retries, so the sends fail.
	time.Sleep(1500 * time.Millisecond)
	bra.heal()
	waitUntil(t, "every update", func() bool { return len(got.snapshot()) == 10 })
	for i, p := range got.snapshot() {
		if !bytes.Equal(p, docPayload(byte(i))) {
			t.Fatalf("update %d is %x", i, p)
		}
	}
	if a.Stats().PublishErrors == 0 || a.Stats().PublishDrops != 0 {
		t.Fatalf("stats %+v", a.Stats())
	}
}

// TestPublish_FullQueueRefusedAtOnce: with Redis not answering, Publish past
// the queue returns ErrQueueFull at once (the server's write path must not
// wait), and Close returns within the drain window.
func TestPublish_FullQueueRefusedAtOnce(t *testing.T) {
	for _, tr := range transports[:2] {
		t.Run(tr.name, func(t *testing.T) {
			m := miniredis.RunT(t)
			ra, bra := newClient(t, m)
			a, _ := tr.mk(ra, WithPublishQueue(2))
			bra.set(true, false)
			var full error
			start := time.Now()
			for i := 0; i < 10 && full == nil; i++ {
				if err := a.Publish(context.Background(), "doc", docPayload(1)); err != nil {
					full = err
				}
			}
			if !errors.Is(full, ErrQueueFull) || time.Since(start) > 500*time.Millisecond {
				t.Fatalf("%v after %v", full, time.Since(start))
			}
			start = time.Now()
			_ = a.Close()
			if d := time.Since(start); d > 3*time.Second {
				t.Fatalf("Close took %v", d)
			}
		})
	}
}

// TestStreams_TwoSubscriptionsOneDocument: two subscriptions of one
// document (an eviction overlapping a reload) each get every update once,
// in order.
func TestStreams_TwoSubscriptionsOneDocument(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, _ := newClient(t, m)
	a, _ := NewStreams(ra)
	b, _ := NewStreams(rb, WithReaders(1))
	defer a.Close()
	defer b.Close()
	// b's own entries, replayed to each copy once: the second
	// subscription's read from the start must not hand them to the first
	// again (foreign entries would be caught by their numbers as well).
	_ = b.Publish(context.Background(), "doc", docPayload(200))
	_ = b.Publish(context.Background(), "doc", docPayload(201))
	waitUntil(t, "b's own entries", func() bool { return b.Stats().Published == 2 })
	want := [][]byte{docPayload(200), docPayload(201)}
	for i := 0; i < 40; i++ {
		want = append(want, docPayload(byte(i)))
	}
	var one, two collector
	u1, _ := b.Subscribe("doc", one.add)
	defer u1()
	for i := 0; i < 20; i++ {
		_ = a.Publish(context.Background(), "doc", docPayload(byte(i)))
	}
	waitUntil(t, "the first subscription", func() bool { return len(one.snapshot()) == 22 })
	u2, _ := b.Subscribe("doc", two.add)
	defer u2()
	for i := 20; i < 40; i++ {
		_ = a.Publish(context.Background(), "doc", docPayload(byte(i)))
	}
	waitUntil(t, "both", func() bool { return len(one.snapshot()) >= 42 && len(two.snapshot()) >= 42 })
	time.Sleep(200 * time.Millisecond)
	for name, c := range map[string]*collector{"one": &one, "two": &two} {
		got := c.snapshot()
		if len(got) != len(want) {
			t.Fatalf("%s got %d updates, want %d", name, len(got), len(want))
		}
		for i, p := range got {
			if !bytes.Equal(p, want[i]) {
				t.Fatalf("%s update %d is %x, want %x", name, i, p, want[i])
			}
		}
	}
}

// TestStreams_OwnUpdatesReplayedToAReloadedCopy: a document reloaded on the
// instance that wrote to it gets that instance's retained updates; its later
// own updates are not delivered back.
func TestStreams_OwnUpdatesReplayedToAReloadedCopy(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	a, _ := NewStreams(ra)
	defer a.Close()
	ctx := context.Background()
	_ = a.Publish(ctx, "doc", docPayload(1))
	waitUntil(t, "the append", func() bool { return a.Stats().Published == 1 })
	var got collector
	u, _ := a.Subscribe("doc", got.add)
	defer u()
	waitUntil(t, "the replay", func() bool { return len(got.snapshot()) == 1 })
	_ = a.Publish(ctx, "doc", docPayload(2))
	waitUntil(t, "the second append", func() bool { return a.Stats().Published == 2 })
	time.Sleep(300 * time.Millisecond)
	if n := len(got.snapshot()); n != 1 {
		t.Fatalf("got %d updates", n)
	}
}

// TestStreams_PresenceAgeByRedisClock: presence age is measured with
// Redis's clock, so an instance whose clock is ahead still gets presence.
func TestStreams_PresenceAgeByRedisClock(t *testing.T) {
	m := miniredis.RunT(t)
	m.SetTime(time.Now().Add(-time.Minute)) // Redis a minute behind
	ra, _ := newClient(t, m)
	rb, _ := newClient(t, m)
	a, _ := NewStreams(ra)
	b, _ := NewStreams(rb)
	defer a.Close()
	defer b.Close()
	var got collector
	u, _ := b.Subscribe("doc", got.add)
	defer u()
	_ = a.Publish(context.Background(), "doc", awareness([3]any{uint64(1), uint64(1), "{}"}))
	waitUntil(t, "the presence", func() bool { return len(got.snapshot()) == 1 })
}

// TestRingRefusedForPubSub: a Ring client subscribes on one shard and
// publishes on another; Pub/Sub refuses it, Streams takes it.
func TestRingRefusedForPubSub(t *testing.T) {
	ring := redis.NewRing(&redis.RingOptions{Addrs: map[string]string{"a": "127.0.0.1:1"}})
	defer ring.Close()
	if _, err := New(ring); err == nil {
		t.Error("Pub/Sub took a Ring client")
	}
	s, err := NewStreams(ring)
	if err != nil {
		t.Fatalf("Streams refused a Ring client: %v", err)
	}
	_ = s.Close()
}

// TestPubSub_CloseDuringSubscribe: a Subscribe waiting for its confirmation
// when Close comes returns ErrClosed, not a dead subscription.
func TestPubSub_CloseDuringSubscribe(t *testing.T) {
	m := miniredis.RunT(t)
	rb, br := newClient(t, m)
	b, _ := New(rb)
	u, err := b.Subscribe("first", func([]byte) {})
	if err != nil {
		t.Fatal(err)
	}
	defer u()
	br.set(true, false)
	done := make(chan error, 1)
	go func() {
		_, err := b.Subscribe("second", func([]byte) {})
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	_ = b.Close()
	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("Subscribe returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Subscribe did not return after Close")
	}
}

// pausePublisher replaces s's publisher with one whose sends wait for the
// returned release.
func pausePublisher(s *Streams, queue int) (release func()) {
	ch := make(chan struct{})
	s.pub.close()
	o := s.o
	o.publishQueue = queue
	s.pub = startPublisher(o, &s.stats, true, func(ctx context.Context, items []*pubItem) []error {
		select {
		case <-ch:
		case <-ctx.Done():
		}
		return s.send(ctx, items)
	})
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

// TestBurst_DefaultsDropNothing: 5,000 updates published as fast as possible
// with the default options all arrive, none refused.
func TestBurst_DefaultsDropNothing(t *testing.T) {
	ups, _ := arrayUpdates(t, 5000)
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
			u, _ := b.Subscribe("doc", got.add)
			defer u()
			for _, up := range ups {
				if err := a.Publish(context.Background(), "doc", append([]byte{kindDocument}, up...)); err != nil {
					t.Fatal(err)
				}
			}
			waitUntil(t, "5000 items", func() bool { return itemsOf(t, got.snapshot()) == 5000 })
		})
	}
}

// TestStreams_RefusedAppendDoesNotHoldOthers: an append Redis refuses (the
// key holds a string) is dropped and counted; the next update goes out, and
// the string key keeps its own (absent) expiry.
func TestStreams_RefusedAppendDoesNotHoldOthers(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, _ := newClient(t, m)
	a, _ := NewStreams(ra)
	b, _ := NewStreams(rb)
	defer a.Close()
	defer b.Close()
	bad := a.keys("bad")[docIdx]
	if err := m.Set(bad, "someone else's"); err != nil {
		t.Fatal(err)
	}
	var got collector
	u, _ := b.Subscribe("good", got.add)
	defer u()
	ctx := context.Background()
	_ = a.Publish(ctx, "bad", docPayload(1))
	waitUntil(t, "the refused append", func() bool { return a.Stats().PublishErrors > 0 })
	// A later batch: one held by a retried refusal would never be sent.
	_ = a.Publish(ctx, "good", docPayload(2))
	waitUntil(t, "the good update", func() bool { return len(got.snapshot()) == 1 })
	time.Sleep(200 * time.Millisecond)
	if n := a.Stats().PublishErrors; n != 1 {
		t.Fatalf("the refused append was counted %d times, want once", n)
	}
	if ttl := m.TTL(bad); ttl != 0 {
		t.Fatalf("the foreign key got an expiry: %v", ttl)
	}
}

// TestStreams_NewNumberingAfterEviction: after this instance's numbering of
// a stream is evicted and restarts, readers take the new numbering (no
// update skipped as a duplicate), and count an entry of it lost before they
// read it.
func TestStreams_NewNumberingAfterEviction(t *testing.T) {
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
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		_ = a.Publish(ctx, "doc", docPayload(byte(i)))
	}
	waitUntil(t, "the first numbering", func() bool { return len(got.snapshot()) == 5 })
	key := a.keys("doc")[docIdx]
	evict := func() {
		a.seqMu.Lock()
		delete(a.seqs, key)
		a.seqMu.Unlock()
	}
	evict()
	for i := 5; i < 8; i++ {
		_ = a.Publish(ctx, "doc", docPayload(byte(i)))
	}
	waitUntil(t, "the second numbering", func() bool { return len(got.snapshot()) == 8 })
	if g := b.Stats().Gaps; g != 0 {
		t.Fatalf("%d false gaps", g)
	}
	// A third numbering whose first entry is lost before the reader reads it.
	br.cut()
	evict()
	_ = a.Publish(ctx, "doc", docPayload(8))
	waitUntil(t, "the append", func() bool { return a.Stats().Published == 9 })
	last, _ := ra.XRevRangeN(ctx, key, "+", "-", 1).Result()
	_ = ra.XDel(ctx, key, last[0].ID).Err()
	_ = a.Publish(ctx, "doc", docPayload(9))
	_ = a.Publish(ctx, "doc", docPayload(10))
	waitUntil(t, "the appends", func() bool { return a.Stats().Published == 11 })
	time.Sleep(1500 * time.Millisecond)
	br.heal()
	waitUntil(t, "the rest", func() bool { return len(got.snapshot()) == 10 })
	waitUntil(t, "the lost entry counted", func() bool { return b.Stats().Gaps == 1 })
}

// TestStreams_OwnQueuedUpdateReplayed: an update this instance published
// before a subscription, still queued when it subscribed, is replayed to it.
func TestStreams_OwnQueuedUpdateReplayed(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	a, _ := NewStreams(ra)
	defer a.Close()
	release := pausePublisher(a, 16)
	defer release()
	_ = a.Publish(context.Background(), "doc", docPayload(1))
	var got collector
	u, err := a.Subscribe("doc", got.add)
	if err != nil {
		t.Fatal(err)
	}
	defer u()
	release()
	waitUntil(t, "the replay", func() bool { return len(got.snapshot()) == 1 })
}

// TestStreams_DroppedUpdateIsAGap: an update refused on a full queue leaves
// its number unused, which readers count.
func TestStreams_DroppedUpdateIsAGap(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, _ := newClient(t, m)
	a, _ := NewStreams(ra)
	b, _ := NewStreams(rb)
	defer a.Close()
	defer b.Close()
	var got collector
	u, _ := b.Subscribe("doc", got.add)
	defer u()
	release := pausePublisher(a, 1)
	ctx := context.Background()
	refused := 0
	for i := 0; i < 4; i++ {
		if err := a.Publish(ctx, "doc", docPayload(byte(i))); errors.Is(err, ErrQueueFull) {
			refused++
		}
		time.Sleep(20 * time.Millisecond)
	}
	if refused == 0 {
		t.Fatal("nothing refused")
	}
	release()
	waitUntil(t, "the queued appends", func() bool { return a.Stats().Published == uint64(4-refused) })
	_ = a.Publish(ctx, "doc", docPayload(9))
	waitUntil(t, "the gap", func() bool { return b.Stats().Gaps == uint64(refused) })
}

// TestPubSub_ReplacementReadAtOnce: after a long silence and the network's
// return, subscriptions work (a replacement is not closed again before it
// is read).
func TestPubSub_ReplacementReadAtOnce(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, br := newClient(t, m)
	a, _ := New(ra)
	b, _ := New(rb, withHealth(20*time.Millisecond, 100*time.Millisecond), WithSubscribeTimeout(2*time.Second))
	defer a.Close()
	defer b.Close()
	var first collector
	u, _ := b.Subscribe("first", first.add)
	defer u()
	br.set(true, false)
	time.Sleep(1500 * time.Millisecond)
	br.set(false, false)
	time.Sleep(500 * time.Millisecond)
	// Subscriptions made while the replacement is being built wait for it.
	ok := 0
	for i := 0; i < 10; i++ {
		var got collector
		u, err := b.Subscribe(fmt.Sprintf("later-%d", i), got.add)
		if err != nil {
			continue
		}
		_ = a.Publish(context.Background(), fmt.Sprintf("later-%d", i), docPayload(1))
		deadline := time.Now().Add(2 * time.Second)
		for len(got.snapshot()) == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if len(got.snapshot()) == 1 {
			ok++
		}
		u()
	}
	if ok < 8 {
		t.Fatalf("%d of 10 subscriptions worked after the network came back", ok)
	}
	// The channel held through the outage: a replacement whose SUBSCRIBE
	// went into the void answers PING but is deaf, unless it was confirmed.
	deadline := time.Now().Add(6 * time.Second)
	for len(first.snapshot()) == 0 && time.Now().Before(deadline) {
		_ = a.Publish(context.Background(), "first", docPayload(1))
		time.Sleep(100 * time.Millisecond)
	}
	if len(first.snapshot()) == 0 {
		t.Fatal("the channel held through the outage is deaf after the network came back")
	}
}

// TestPubSub_ReplacementConfirmed: a replacement connection whose SUBSCRIBE
// is lost answers PING but delivers nothing; it is not used until Redis has
// confirmed every subscription, so it is replaced again.
func TestPubSub_ReplacementConfirmed(t *testing.T) {
	m := miniredis.RunT(t)
	ra, _ := newClient(t, m)
	rb, br := newClient(t, m)
	a, _ := New(ra)
	b, _ := New(rb, withHealth(20*time.Millisecond, 200*time.Millisecond), WithSubscribeTimeout(time.Second))
	defer a.Close()
	defer b.Close()
	var got collector
	u, err := b.Subscribe("doc", got.add)
	if err != nil {
		t.Fatal(err)
	}
	defer u()
	var once sync.Once
	replacing := make(chan struct{})
	testHookBeforeReplace = func() {
		once.Do(func() {
			br.mu.Lock()
			br.dropSubscribe = true
			br.mu.Unlock()
			br.set(false, false)
			close(replacing)
		})
	}
	defer func() { testHookBeforeReplace = nil }()
	br.set(true, false) // silent: the connection is replaced
	select {
	case <-replacing:
	case <-time.After(5 * time.Second):
		t.Fatal("the silent connection was not replaced")
	}
	deadline := time.Now().Add(6 * time.Second)
	for len(got.snapshot()) == 0 && time.Now().Before(deadline) {
		_ = a.Publish(context.Background(), "doc", docPayload(1))
		time.Sleep(100 * time.Millisecond)
	}
	if len(got.snapshot()) == 0 {
		t.Fatal("the replacement whose SUBSCRIBE was lost is deaf")
	}
	br.mu.Lock()
	dropped := br.dropped
	br.mu.Unlock()
	if dropped != 1 {
		t.Fatalf("%d SUBSCRIBEs dropped, want 1: the test did not reach a replacement", dropped)
	}
}
