package nats

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// The adapter decides admission itself: a message Next returns after unsub
// or Close is dropped. These tests drive that decision directly and through
// the test hooks, without depending on a race.

// fakeMsg is a jetstream.Msg with only the methods the loop reads.
type fakeMsg struct {
	jetstream.Msg
	data []byte
	hdr  nats.Header
	seq  uint64 // stream sequence
}

func (m fakeMsg) Data() []byte         { return m.data }
func (m fakeMsg) Headers() nats.Header { return m.hdr }
func (m fakeMsg) Metadata() (*jetstream.MsgMetadata, error) {
	return &jetstream.MsgMetadata{Sequence: jetstream.SequencePair{Stream: m.seq}}, nil
}

func foreign(b ...byte) fakeMsg { return fakeMsg{data: b, hdr: nats.Header{}} }

func TestJetStreamAdmit_DropsOnceStoppedAndOwn(t *testing.T) {
	j := &JetStream{origin: "me", subs: map[*jsSub]struct{}{}}
	sub := newJSSub()
	if !j.admit(sub, foreign(1)) {
		t.Error("a foreign message was not admitted")
	}
	if j.admit(sub, fakeMsg{data: []byte{9}, hdr: nats.Header{originHeader: []string{"me"}}}) {
		t.Error("the instance's own publish was admitted")
	}
	sub.stopped.Store(true)
	if j.admit(sub, foreign(2)) {
		t.Error("a message was admitted after the stop")
	}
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
	for _, when := range []string{"before the consumer", "after the consumer"} {
		t.Run(when, func(t *testing.T) {
			a := newJetStream(t, url)
			b := newJetStream(t, url)
			cb := newCollector()
			var consumed msgIter
			hook := func() {
				_ = b.Close()
				if err := a.Publish(context.Background(), "d", []byte{7}); err != nil {
					t.Error(err)
				}
				time.Sleep(300 * time.Millisecond)
			}
			if when == "before the consumer" {
				b.testBeforeIter = hook
				b.testAfterIter = func(it msgIter) { consumed = it }
			} else {
				b.testAfterIter = func(it msgIter) { consumed = it; hook() }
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
			closer, ok := consumed.(jsIter).MessagesContext.(interface{ Closed() <-chan struct{} })
			if !ok {
				t.Fatal("the iterator has no Closed")
			}
			select {
			case <-closer.Closed():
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
