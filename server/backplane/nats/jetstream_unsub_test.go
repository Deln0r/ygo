package nats

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// nats.go can deliver after ConsumeContext.Stop returns (a pull
// subscription unsubscribes later in its cleanup goroutine; an ordered
// consumer's reset can install a new pull subscription after Stop), so the
// adapter decides admission itself. These tests drive that decision through
// the handler and the test hooks, without depending on the race.

// fakeMsg is a jetstream.Msg with only the methods the handler reads.
type fakeMsg struct {
	jetstream.Msg
	data []byte
	hdr  nats.Header
}

func (m fakeMsg) Data() []byte         { return m.data }
func (m fakeMsg) Headers() nats.Header { return m.hdr }

func foreign(b ...byte) fakeMsg { return fakeMsg{data: b, hdr: nats.Header{}} }

func TestJetStreamHandler_DropsOnceStopped(t *testing.T) {
	j := &JetStream{origin: "me", subs: map[*jsSub]struct{}{}}
	sub := &jsSub{}
	var got [][]byte
	h := j.handler(sub, func(u []byte) { got = append(got, u) })
	h(foreign(1))
	h(fakeMsg{data: []byte{9}, hdr: nats.Header{originHeader: []string{"me"}}})
	sub.stopped.Store(true)
	h(foreign(2))
	if len(got) != 1 || !bytes.Equal(got[0], []byte{1}) {
		t.Fatalf("delivered %v, want [[1]] (own publish skipped, nothing after the stop)", got)
	}
}

// Deliveries of one subscription never overlap, even when two consumers
// (an ordered consumer's old one and its reset replacement) call the
// handler at once.
func TestJetStreamHandler_OneCallAtATime(t *testing.T) {
	j := &JetStream{origin: "me", subs: map[*jsSub]struct{}{}}
	sub := &jsSub{}
	var inside, most atomic.Int32
	entered := make(chan byte, 2)
	release := make(chan struct{})
	h := j.handler(sub, func(u []byte) {
		n := inside.Add(1)
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		entered <- u[0]
		<-release
		inside.Add(-1)
	})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); h(foreign(1)) }()
	first := <-entered
	go func() { defer wg.Done(); h(foreign(2)) }()
	// The second call either enters onUpdate (overlap) or blocks on the
	// subscription's mutex inside the handler; wait for one of the two.
	deadline := time.Now().Add(10 * time.Second)
	for !blockedInHandlerLock() {
		select {
		case second := <-entered:
			t.Fatalf("delivery %d began while %d was still running", second, first)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the second delivery neither ran nor blocked in the handler")
		}
		runtime.Gosched()
	}
	close(release)
	<-entered
	wg.Wait()
	if most.Load() != 1 {
		t.Fatalf("%d deliveries ran at once, want 1", most.Load())
	}
}

// blockedInHandlerLock reports whether a goroutine waits for a mutex inside
// the JetStream message handler.
func blockedInHandlerLock() bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "Mutex).lockSlow") && strings.Contains(g, "(*JetStream).handler.func") {
			return true
		}
	}
	return false
}

// soleSub returns the one registered subscription of j.
func soleSub(t *testing.T, j *JetStream) *jsSub {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.subs) != 1 {
		t.Fatalf("%d subscriptions registered, want 1", len(j.subs))
	}
	for s := range j.subs {
		return s
	}
	return nil
}

func TestJetStream_UnsubAndCloseStopAdmission(t *testing.T) {
	url := runJetStreamServer(t)
	j := newJetStream(t, url)
	unsub, err := j.Subscribe("d", func([]byte) {})
	if err != nil {
		t.Fatal(err)
	}
	s := soleSub(t, j)
	unsub()
	if !s.stopped.Load() {
		t.Fatal("unsub left the subscription admitting deliveries")
	}

	k := newJetStream(t, url)
	if _, err := k.Subscribe("d", func([]byte) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Subscribe("e", func([]byte) {}); err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	var subs []*jsSub
	for s := range k.subs {
		subs = append(subs, s)
	}
	k.mu.Unlock()
	// Concurrent Closes: whichever returns first has closed admission.
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = k.Close()
			for _, s := range subs {
				if !s.stopped.Load() {
					t.Error("a Close returned while a subscription still admitted deliveries")
				}
			}
		}()
	}
	wg.Wait()
}

// A Close while Subscribe is making its consumer stops that subscription
// too: Subscribe returns ErrClosed and nothing published afterwards reaches
// onUpdate, also in the window where the consumer already runs.
func TestJetStream_CloseDuringSubscribe(t *testing.T) {
	url := runJetStreamServer(t)
	for _, when := range []string{"before Consume", "after Consume"} {
		t.Run(when, func(t *testing.T) {
			a := newJetStream(t, url)
			b := newJetStream(t, url)
			cb := newCollector()
			var consumed jetstream.ConsumeContext
			hook := func() {
				_ = b.Close()
				if err := a.Publish(context.Background(), "d", []byte{7}); err != nil {
					t.Error(err)
				}
				time.Sleep(300 * time.Millisecond)
			}
			if when == "before Consume" {
				b.testBeforeConsume = hook
				b.testAfterConsume = func(cc jetstream.ConsumeContext) { consumed = cc }
			} else {
				b.testAfterConsume = func(cc jetstream.ConsumeContext) { consumed = cc; hook() }
			}
			unsub, err := b.Subscribe("d", cb.onUpdate)
			if !errors.Is(err, ErrClosed) || unsub != nil {
				t.Fatalf("Subscribe = %v, %v; want ErrClosed", unsub != nil, err)
			}
			if err := a.Publish(context.Background(), "d", []byte{8}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(300 * time.Millisecond)
			if n := cb.count(); n != 0 {
				t.Fatalf("%d deliveries to a subscription closed while it was made (first %v)", n, cb.at(0))
			}
			b.mu.Lock()
			left := len(b.subs)
			b.mu.Unlock()
			if left != 0 {
				t.Fatalf("%d subscriptions left registered", left)
			}
			// The consumer made meanwhile is stopped, not left pulling.
			select {
			case <-consumed.Closed():
			case <-time.After(5 * time.Second):
				t.Fatal("the consumer Subscribe made stayed running after it returned ErrClosed")
			}
		})
	}
}

// onUpdate may unsubscribe: unsub does not wait for the running call.
func TestJetStream_UnsubFromOnUpdate(t *testing.T) {
	url := runJetStreamServer(t)
	a := newJetStream(t, url)
	b := newJetStream(t, url)
	cb := newCollector()
	var unsub func()
	ready := make(chan struct{})
	u, err := b.Subscribe("d", func(p []byte) {
		<-ready
		unsub()
		cb.onUpdate(p)
	})
	if err != nil {
		t.Fatal(err)
	}
	unsub = u
	close(ready)
	if err := a.Publish(context.Background(), "d", []byte{1}); err != nil {
		t.Fatal(err)
	}
	cb.await(t, 1)
	if err := a.Publish(context.Background(), "d", []byte{2}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if n := cb.count(); n != 1 || !bytes.Equal(cb.at(0), []byte{1}) {
		t.Fatalf("deliveries %d (first %v), want only [1]", n, cb.at(0))
	}
}
