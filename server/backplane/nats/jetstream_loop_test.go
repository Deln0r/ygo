package nats

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	natstest "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// fakeIter is a msgIter fed by the test: each item is a message or an error,
// returned in order. With hold set, a Next whose context is cancelled
// returns only once hold is closed, as nats.go's Next does while a reset is
// in progress.
type fakeIter struct {
	items  chan any
	hold   chan struct{}
	inNext atomic.Bool
	stops  atomic.Int32
	// stopInNext records a Stop that ran while Next was running.
	stopInNext atomic.Bool
}

func newFakeIter(items ...any) *fakeIter {
	f := &fakeIter{items: make(chan any, 64)}
	for _, it := range items {
		f.items <- it
	}
	return f
}

func (f *fakeIter) Next(ctx context.Context) (jetstream.Msg, error) {
	f.inNext.Store(true)
	defer f.inNext.Store(false)
	select {
	case it := <-f.items:
		if err, ok := it.(error); ok {
			return nil, err
		}
		return it.(jetstream.Msg), nil
	case <-ctx.Done():
		if f.hold != nil {
			<-f.hold
		}
		return nil, ctx.Err()
	}
}

func (f *fakeIter) Stop() {
	if f.inNext.Load() {
		f.stopInNext.Store(true)
	}
	f.stops.Add(1)
}

// fakeIters stands in for JetStream.newIter: it records each start sequence
// and hands out the prepared iterators, then errors.
type fakeIters struct {
	mu     sync.Mutex
	starts []uint64
	iters  []*fakeIter
}

func (ff *fakeIters) newIter(_ context.Context, _ string, start uint64) (msgIter, error) {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	ff.starts = append(ff.starts, start)
	if len(ff.iters) == 0 {
		return nil, errors.New("fake: no consumer")
	}
	it := ff.iters[0]
	ff.iters = ff.iters[1:]
	return it, nil
}

func (ff *fakeIters) startsSoFar() []uint64 {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	return append([]uint64(nil), ff.starts...)
}

func msgAt(seq uint64, data ...byte) fakeMsg {
	return fakeMsg{data: data, hdr: nats.Header{}, seq: seq}
}

func ownAt(j *JetStream, seq uint64, data ...byte) fakeMsg {
	return fakeMsg{data: data, hdr: nats.Header{originHeader: []string{j.origin}}, seq: seq}
}

func awaitDone(t *testing.T, sub *jsSub, within time.Duration) {
	t.Helper()
	select {
	case <-sub.done:
	case <-time.After(within):
		t.Fatalf("the delivery loop still runs %v later", within)
	}
}

func stopSub(sub *jsSub) {
	sub.stopped.Store(true)
	sub.stop()
}

// When the iterator stops itself (a reset that failed), the loop makes a new
// one starting after the last message Next returned (an own publish
// included), so nothing is skipped or delivered twice; the old iterator is
// stopped by the loop.
func TestJetStreamLoop_RebuildsAfterTheCheckpoint(t *testing.T) {
	j := newJetStream(t, runJetStreamServer(t))
	second := newFakeIter(msgAt(10, 10))
	ff := &fakeIters{iters: []*fakeIter{second}}
	j.newIter = ff.newIter
	// Sequences 6 and 7 are another document's messages, which the filter
	// skips; 9 is this instance's own publish, the last before the stop.
	first := newFakeIter(msgAt(5, 5), msgAt(8, 8), ownAt(j, 9, 9), jetstream.ErrMsgIteratorClosed)
	cb := newCollector()
	sub := newJSSub()
	go j.deliver(sub, "d", first, 4, cb.onUpdate)
	cb.await(t, 3)
	for i, want := range []byte{5, 8, 10} {
		if got := cb.at(i); !bytes.Equal(got, []byte{want}) {
			t.Fatalf("delivery %d = %v, want [%d]", i, got, want)
		}
	}
	if got := ff.startsSoFar(); len(got) != 1 || got[0] != 10 {
		t.Fatalf("rebuilt at %v, want [10], after the last message Next returned (the own publish)", got)
	}
	stopSub(sub)
	awaitDone(t, sub, 5*time.Second)
	if first.stops.Load() != 1 || second.stops.Load() != 1 {
		t.Fatalf("stops: first %d, second %d; want 1 each", first.stops.Load(), second.stops.Load())
	}
}

// A rebuild before the first delivery starts at the pinned start itself, so
// a message published there is not skipped.
func TestJetStreamLoop_RebuildBeforeTheFirstDelivery(t *testing.T) {
	j := newJetStream(t, runJetStreamServer(t))
	ff := &fakeIters{iters: []*fakeIter{newFakeIter(msgAt(5, 5))}}
	j.newIter = ff.newIter
	cb := newCollector()
	sub := newJSSub()
	go j.deliver(sub, "d", newFakeIter(errors.New("reset failed")), 4, cb.onUpdate)
	cb.await(t, 1)
	if got := ff.startsSoFar(); len(got) != 1 || got[0] != 5 {
		t.Fatalf("rebuilt at %v, want [5], the pinned start", got)
	}
	stopSub(sub)
	awaitDone(t, sub, 5*time.Second)
}

// unsub and Close do not stop the iterator themselves: nats.go's ordered
// iterator can be installing a replacement inside Next, and a Stop from
// outside would stop the old one and leave the new one running. They cancel
// the loop's context; the loop stops the iterator after Next has returned,
// once, and exits.
func TestJetStreamLoop_TheLoopAloneStopsTheIterator(t *testing.T) {
	url := runJetStreamServer(t)
	for _, how := range []string{"unsub", "Close"} {
		t.Run(how, func(t *testing.T) {
			j := newJetStream(t, url)
			it := newFakeIter()
			it.hold = make(chan struct{})
			ff := &fakeIters{iters: []*fakeIter{it}}
			j.newIter = ff.newIter
			unsub, err := j.Subscribe("d", func([]byte) {})
			if err != nil {
				t.Fatal(err)
			}
			sub := soleSub(t, j)
			deadline := time.Now().Add(5 * time.Second)
			for !it.inNext.Load() {
				if time.Now().After(deadline) {
					t.Fatal("the loop never called Next")
				}
				time.Sleep(time.Millisecond)
			}
			if how == "unsub" {
				unsub()
			} else {
				_ = j.Close()
			}
			if n := it.stops.Load(); n != 0 {
				t.Fatalf("%s stopped the iterator while its Next ran", how)
			}
			close(it.hold)
			awaitDone(t, sub, 5*time.Second)
			if it.stops.Load() != 1 || it.stopInNext.Load() {
				t.Fatalf("stops %d (during Next: %v); want 1, after Next", it.stops.Load(), it.stopInNext.Load())
			}
		})
	}
}

// A closed connection ends the loop without a rebuild.
func TestJetStreamLoop_ConnectionClosedEndsTheLoop(t *testing.T) {
	j := newJetStream(t, runJetStreamServer(t))
	ff := &fakeIters{iters: []*fakeIter{newFakeIter()}}
	j.newIter = ff.newIter
	it := newFakeIter(fmt.Errorf("%w: %w", jetstream.ErrMsgIteratorClosed, jetstream.ErrConnectionClosed))
	sub := newJSSub()
	go j.deliver(sub, "d", it, 0, func([]byte) {})
	awaitDone(t, sub, 5*time.Second)
	if got := ff.startsSoFar(); len(got) != 0 {
		t.Fatalf("rebuilt at %v after the connection closed", got)
	}
	if it.stops.Load() != 1 {
		t.Fatalf("iterator stopped %d times, want 1", it.stops.Load())
	}
}

// While rebuilding fails, the loop waits between attempts, and an unsub
// during the wait ends it.
func TestJetStreamLoop_RebuildWaitEndsOnUnsub(t *testing.T) {
	j := newJetStream(t, runJetStreamServer(t))
	ff := &fakeIters{} // every rebuild fails
	j.newIter = ff.newIter
	sub := newJSSub()
	go j.deliver(sub, "d", newFakeIter(errors.New("reset failed")), 0, func([]byte) {})
	deadline := time.Now().Add(5 * time.Second)
	for len(ff.startsSoFar()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("%d rebuild attempts, want 2", len(ff.startsSoFar()))
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The first rebuild runs at once, the second after a wait.
	stopSub(sub)
	awaitDone(t, sub, 3*time.Second)
	if n := len(ff.startsSoFar()); n > 3 {
		t.Fatalf("%d rebuild attempts in a few seconds: the loop does not wait between them", n)
	}
}

// onUpdate calls of one subscription never overlap, also across a rebuild.
func TestJetStreamLoop_OneCallAtATime(t *testing.T) {
	j := newJetStream(t, runJetStreamServer(t))
	ff := &fakeIters{iters: []*fakeIter{newFakeIter(msgAt(3, 3), msgAt(4, 4))}}
	j.newIter = ff.newIter
	var inside, most atomic.Int32
	cb := newCollector()
	sub := newJSSub()
	go j.deliver(sub, "d", newFakeIter(msgAt(1, 1), msgAt(2, 2), jetstream.ErrMsgIteratorClosed), 0, func(u []byte) {
		n := inside.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		inside.Add(-1)
		cb.onUpdate(u)
	})
	cb.await(t, 4)
	stopSub(sub)
	awaitDone(t, sub, 5*time.Second)
	if most.Load() != 1 {
		t.Fatalf("%d onUpdate calls ran at once, want 1", most.Load())
	}
}

// Across a reconnect the subscriber's messages keep their order: the
// ordered consumer resets (its replacement starts after the last message
// handed out) while message k waits to be delivered, and k+1 comes after k.
// With the adapter's old Consume handler the replacement's delivery of k+1
// could run before k (docs/tech-debt.md, resolved).
func TestJetStream_OrderAcrossAReconnect(t *testing.T) {
	url := runJetStreamServer(t)
	a := newJetStream(t, url)
	ncB := dialReconnect(t, url)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b, err := NewJetStream(ctx, ncB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	const k = 3
	blocked, release := make(chan struct{}), make(chan struct{})
	b.testBeforeDeliver = func(m jetstream.Msg) {
		if bytes.Equal(m.Data(), []byte{k}) {
			close(blocked)
			<-release
		}
	}
	reconnected := make(chan struct{}, 1)
	ncB.SetReconnectHandler(func(*nats.Conn) { reconnected <- struct{}{} })
	cb := newCollector()
	if _, err := b.Subscribe("d", cb.onUpdate); err != nil {
		t.Fatal(err)
	}
	publish := func(from, to byte) {
		for i := from; i <= to; i++ {
			if err := a.Publish(context.Background(), "d", []byte{i}); err != nil {
				t.Fatal(err)
			}
		}
	}
	publish(1, k)
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("message k never reached the delivery")
	}
	if err := ncB.ForceReconnect(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reconnected:
	case <-time.After(10 * time.Second):
		t.Fatal("the subscriber did not reconnect")
	}
	publish(k+1, k+3)
	// While k waits, nothing after it may be delivered. (The replacement
	// consumer has the later messages by now; the old Consume handler let
	// them through here.)
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if n := cb.count(); n > k-1 {
			close(release)
			t.Fatalf("delivery %v arrived while message %d waited", cb.at(k-1), k)
		}
	}
	close(release)
	if !awaitPayload(t, cb, []byte{k + 3}, 15*time.Second) {
		t.Fatal("the messages after the reconnect never arrived")
	}
	time.Sleep(300 * time.Millisecond) // a duplicate would arrive meanwhile
	if n := cb.count(); n != k+3 {
		t.Fatalf("%d deliveries, want %d", n, k+3)
	}
	for i := 0; i < k+3; i++ {
		if got := cb.at(i); !bytes.Equal(got, []byte{byte(i + 1)}) {
			t.Fatalf("delivery %d = %v, want [%d]", i, got, i+1)
		}
	}
}

// startServerWithoutJetStream starts a NATS server without JetStream on port.
func startServerWithoutJetStream(t *testing.T, port int) {
	t.Helper()
	opts := natstest.DefaultTestOptions
	opts.Port = port
	s := natstest.RunServer(&opts)
	t.Cleanup(func() {
		s.Shutdown()
		s.WaitForShutdown()
	})
}

// When the server comes back without JetStream for a while, the ordered
// consumer's reset fails and its iterator stops itself; the loop rebuilds
// until JetStream is back and resumes after the last message it received:
// updates published meanwhile arrive in order, once, and the instance's own
// publishes and another document's messages between them do not move the
// resume point wrongly.
func TestJetStream_RecoversWhenJetStreamReturnsLater(t *testing.T) {
	storeDir := t.TempDir()
	s := startJetStreamServerOn(t, -1, storeDir)
	port := s.Addr().(*net.TCPAddr).Port
	url := s.ClientURL()
	ncA, ncB := dialReconnect(t, url), dialReconnect(t, url)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a, err := NewJetStream(ctx, ncA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	b, err := NewJetStream(ctx, ncB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	// gate, while set, holds the loop's new consumers until the messages
	// published meanwhile are in the stream, so a rebuild that started at the
	// stream's tail instead of after its checkpoint would miss them.
	var (
		gateMu  sync.Mutex
		gate    chan struct{} // set: new consumers wait for it
		ungated int           // attempts that found no gate and have not returned
		failed  int           // attempts that returned an error
	)
	made := b.newIter
	b.newIter = func(ctx context.Context, docName string, start uint64) (msgIter, error) {
		gateMu.Lock()
		g := gate
		if g == nil {
			ungated++
		}
		gateMu.Unlock()
		defer func() {
			if g == nil {
				gateMu.Lock()
				ungated--
				gateMu.Unlock()
			}
		}()
		if g != nil {
			select {
			case <-g:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		it, err := made(ctx, docName, start)
		if err != nil {
			gateMu.Lock()
			failed++
			gateMu.Unlock()
		}
		return it, err
	}
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			gateMu.Lock()
			ok := cond()
			gateMu.Unlock()
			if ok {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	pub := func(j *JetStream, doc string, v byte) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			pctx, pcancel := context.WithTimeout(context.Background(), time.Second)
			err := j.Publish(pctx, doc, []byte{v})
			pcancel()
			if err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("publish %d: %v", v, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	pub(a, "d", 99) // history before Subscribe: not delivered
	cb := newCollector()
	if _, err := b.Subscribe("d", cb.onUpdate); err != nil {
		t.Fatal(err)
	}
	pub(a, "d", 1)
	pub(b, "d", 101) // own
	pub(a, "e", 51)  // another document
	pub(a, "d", 2)
	if !awaitPayload(t, cb, []byte{2}, 10*time.Second) {
		t.Fatal("the first messages never arrived")
	}

	s.Shutdown()
	s.WaitForShutdown()
	noJS := natstest.DefaultTestOptions
	noJS.Port = port
	plain := natstest.RunServer(&noJS)
	t.Cleanup(plain.Shutdown)
	// A new consumer failed against the server without JetStream; from now
	// on new consumers wait at the gate, and those already past it have
	// failed too before JetStream returns.
	waitFor("the loop never rebuilt while JetStream was away", func() bool { return failed >= 1 })
	held := make(chan struct{})
	gateMu.Lock()
	gate = held
	gateMu.Unlock()
	waitFor("an attempt that found no gate never returned", func() bool { return ungated == 0 })
	plain.Shutdown()
	plain.WaitForShutdown()
	startJetStreamServerOn(t, port, storeDir)

	pub(a, "d", 3)
	pub(b, "d", 102) // own
	pub(a, "e", 52)
	pub(a, "d", 4)
	gateMu.Lock()
	gate = nil
	gateMu.Unlock()
	close(held)
	if !awaitPayload(t, cb, []byte{4}, 30*time.Second) {
		t.Fatal("the messages after JetStream returned never arrived")
	}
	time.Sleep(300 * time.Millisecond)
	if n := cb.count(); n != 4 {
		t.Fatalf("%d deliveries, want 4", n)
	}
	for i, want := range []byte{1, 2, 3, 4} {
		if got := cb.at(i); !bytes.Equal(got, []byte{want}) {
			t.Fatalf("delivery %d = %v, want [%d]", i, got, want)
		}
	}
}

// Closing the NATS connection ends the subscription's loop.
func TestJetStream_ClosedConnectionEndsTheLoop(t *testing.T) {
	url := runJetStreamServer(t)
	nc := dial(t, url)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	j, err := NewJetStream(ctx, nc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.Subscribe("d", func([]byte) {}); err != nil {
		t.Fatal(err)
	}
	sub := soleSub(t, j)
	nc.Close()
	awaitDone(t, sub, 20*time.Second)
}

// Through Subscribe: when the first iterator fails before it returned a
// message, the rebuild starts at the pinned start Subscribe chose, so a
// message published there is not skipped.
func TestJetStream_RebuildKeepsThePinnedStart(t *testing.T) {
	j := newJetStream(t, runJetStreamServer(t))
	ff := &fakeIters{iters: []*fakeIter{newFakeIter(errors.New("reset failed")), newFakeIter()}}
	j.newIter = ff.newIter
	unsub, err := j.Subscribe("d", func([]byte) {})
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()
	deadline := time.Now().Add(5 * time.Second)
	for len(ff.startsSoFar()) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the loop never rebuilt")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := ff.startsSoFar(); got[1] != got[0] {
		t.Fatalf("Subscribe started at %d, the rebuild at %d; want the same", got[0], got[1])
	}
}

// failFirst is an iterator whose first Next fails as a reset that could not
// make its consumer: it stops the real iterator and reports an error.
type failFirst struct{ msgIter }

func (f failFirst) Next(context.Context) (jetstream.Msg, error) {
	f.msgIter.Stop()
	return nil, errors.New("reset failed")
}

// A message published at exactly the pinned start, before the loop's first
// Next, survives a first reset that fails: the rebuild starts at the pinned
// start, not after it. History before Subscribe is not delivered.
func TestJetStream_FailedFirstResetKeepsThePinnedMessage(t *testing.T) {
	url := runJetStreamServer(t)
	a := newJetStream(t, url)
	j := newJetStream(t, url)
	if err := a.Publish(context.Background(), "d", []byte{99}); err != nil {
		t.Fatal(err)
	}
	made := j.newIter
	first := true
	j.newIter = func(ctx context.Context, docName string, start uint64) (msgIter, error) {
		it, err := made(ctx, docName, start)
		if err != nil || !first {
			return it, err
		}
		first = false
		return failFirst{it}, nil
	}
	j.testAfterIter = func(msgIter) {
		if err := a.Publish(context.Background(), "d", []byte{7}); err != nil {
			t.Error(err)
		}
	}
	cb := newCollector()
	if _, err := j.Subscribe("d", cb.onUpdate); err != nil {
		t.Fatal(err)
	}
	if !awaitPayload(t, cb, []byte{7}, 10*time.Second) {
		t.Fatal("the message at the pinned start was skipped")
	}
	time.Sleep(300 * time.Millisecond)
	if n := cb.count(); n != 1 {
		t.Fatalf("%d deliveries, want 1", n)
	}
}

// With the connection still open, unsub and Close end the loop and stop
// the real iterator (the loop's Next waits on the context they cancel).
func TestJetStream_UnsubAndCloseStopTheIterator(t *testing.T) {
	url := runJetStreamServer(t)
	for _, how := range []string{"unsub", "Close"} {
		t.Run(how, func(t *testing.T) {
			j := newJetStream(t, url)
			var it msgIter
			j.testAfterIter = func(i msgIter) { it = i }
			unsub, err := j.Subscribe("d", func([]byte) {})
			if err != nil {
				t.Fatal(err)
			}
			sub := soleSub(t, j)
			time.Sleep(100 * time.Millisecond) // the loop waits in Next
			if how == "unsub" {
				unsub()
			} else {
				_ = j.Close()
			}
			awaitDone(t, sub, 5*time.Second)
			if !iterClosed(it, 5*time.Second) {
				t.Fatal("the iterator still runs after the loop returned")
			}
		})
	}
}

// A message Next has already returned is not delivered when unsub or Close
// runs before its delivery.
func TestJetStream_HeldMessageNotDeliveredAfterUnsub(t *testing.T) {
	url := runJetStreamServer(t)
	a := newJetStream(t, url)
	for _, how := range []string{"unsub", "Close"} {
		t.Run(how, func(t *testing.T) {
			j := newJetStream(t, url)
			blocked, release := make(chan struct{}), make(chan struct{})
			j.testBeforeDeliver = func(jetstream.Msg) {
				close(blocked)
				<-release
			}
			cb := newCollector()
			unsub, err := j.Subscribe("d", cb.onUpdate)
			if err != nil {
				t.Fatal(err)
			}
			sub := soleSub(t, j)
			if err := a.Publish(context.Background(), "d", []byte{5}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-blocked:
			case <-time.After(5 * time.Second):
				t.Fatal("the message never reached the delivery")
			}
			if how == "unsub" {
				unsub()
			} else {
				_ = j.Close()
			}
			close(release)
			awaitDone(t, sub, 5*time.Second)
			if n := cb.count(); n != 0 {
				t.Fatalf("%d deliveries after %s", n, how)
			}
		})
	}
}

// Once the caller closes the connection, messages Next still has buffered
// are not delivered, and the loop ends.
func TestJetStream_ClosedConnectionDeliversNothingMore(t *testing.T) {
	url := runJetStreamServer(t)
	a := newJetStream(t, url)
	nc := dial(t, url)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	j, err := NewJetStream(ctx, nc)
	if err != nil {
		t.Fatal(err)
	}
	blocked, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	j.testBeforeDeliver = func(jetstream.Msg) {
		once.Do(func() {
			close(blocked)
			<-release
		})
	}
	cb := newCollector()
	if _, err := j.Subscribe("d", cb.onUpdate); err != nil {
		t.Fatal(err)
	}
	sub := soleSub(t, j)
	for i := byte(1); i <= 5; i++ {
		if err := a.Publish(context.Background(), "d", []byte{i}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("the first message never reached the delivery")
	}
	time.Sleep(200 * time.Millisecond) // the rest arrive in Next's buffer
	nc.Close()
	close(release)
	awaitDone(t, sub, 5*time.Second)
	if n := cb.count(); n != 0 {
		t.Fatalf("%d deliveries after the connection closed", n)
	}
}

// A Close while the loop waits between failed rebuilds ends it.
func TestJetStream_CloseDuringTheRebuildWait(t *testing.T) {
	j := newJetStream(t, runJetStreamServer(t))
	ff := &fakeIters{iters: []*fakeIter{newFakeIter(errors.New("reset failed"))}}
	j.newIter = ff.newIter
	if _, err := j.Subscribe("d", func([]byte) {}); err != nil {
		t.Fatal(err)
	}
	sub := soleSub(t, j)
	deadline := time.Now().Add(5 * time.Second)
	for len(ff.startsSoFar()) < 3 { // Subscribe's, then two failed rebuilds
		if time.Now().After(deadline) {
			t.Fatal("the loop never retried its rebuild")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = j.Close()
	awaitDone(t, sub, 3*time.Second)
}

// Closing the connection while the loop rebuilds against a server without
// JetStream ends the loop: within the rebuild wait (at most 10 s) and one
// attempt.
func TestJetStream_ClosedConnectionDuringARebuild(t *testing.T) {
	storeDir := t.TempDir()
	s := startJetStreamServerOn(t, -1, storeDir)
	port := s.Addr().(*net.TCPAddr).Port
	nc := dialReconnect(t, s.ClientURL())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	j, err := NewJetStream(ctx, nc)
	if err != nil {
		t.Fatal(err)
	}
	var failed atomic.Int32
	made := j.newIter
	j.newIter = func(ctx context.Context, docName string, start uint64) (msgIter, error) {
		it, err := made(ctx, docName, start)
		if err != nil {
			failed.Add(1)
		}
		return it, err
	}
	if _, err := j.Subscribe("d", func([]byte) {}); err != nil {
		t.Fatal(err)
	}
	sub := soleSub(t, j)
	s.Shutdown()
	s.WaitForShutdown()
	startServerWithoutJetStream(t, port)
	deadline := time.Now().Add(30 * time.Second)
	for failed.Load() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("the loop never rebuilt while JetStream was away")
		}
		time.Sleep(20 * time.Millisecond)
	}
	nc.Close()
	awaitDone(t, sub, 25*time.Second)
}

// A slow onUpdate with a small buffer and a pull expiry and heartbeat shorter
// than the stall: every message arrives once and in order, the trailing one
// too, with no later publish to push it.
func TestJetStream_SlowConsumerSmallBuffer(t *testing.T) {
	url := runJetStreamServer(t)
	a := newJetStream(t, url)
	j := newJetStream(t, url)
	j.testMessagesOpts = []jetstream.PullMessagesOpt{
		jetstream.PullMaxMessages(2),
		jetstream.PullExpiry(1200 * time.Millisecond),
		jetstream.PullHeartbeat(500 * time.Millisecond), // nats.go's minimum
	}
	stall := make(chan struct{})
	var once sync.Once
	cb := newCollector()
	if _, err := j.Subscribe("d", func(u []byte) {
		once.Do(func() { <-stall })
		cb.onUpdate(u)
	}); err != nil {
		t.Fatal(err)
	}
	for i := byte(1); i <= 10; i++ {
		if err := a.Publish(context.Background(), "d", []byte{i}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(4 * time.Second) // past the expiry and several heartbeats
	close(stall)
	if !awaitPayload(t, cb, []byte{10}, 15*time.Second) {
		t.Fatal("the burst never arrived in full")
	}
	time.Sleep(2 * time.Second) // idle past the expiry again
	if err := a.Publish(context.Background(), "d", []byte{11}); err != nil {
		t.Fatal(err)
	}
	if !awaitPayload(t, cb, []byte{11}, 15*time.Second) {
		t.Fatal("the trailing message never arrived")
	}
	time.Sleep(300 * time.Millisecond)
	if n := cb.count(); n != 11 {
		t.Fatalf("%d deliveries, want 11", n)
	}
	for i := 0; i < 11; i++ {
		if got := cb.at(i); !bytes.Equal(got, []byte{byte(i + 1)}) {
			t.Fatalf("delivery %d = %v, want [%d]", i, got, i+1)
		}
	}
}

// iterClosed reports whether it's subscription is gone within d. Closed on
// a Messages iterator checks the subscription once and gives a channel
// that never closes when the unsubscribe Stop starts has not finished yet,
// so it is asked again until it reports the subscription gone.
func iterClosed(it msgIter, d time.Duration) bool {
	closer := it.(jsIter).MessagesContext.(interface{ Closed() <-chan struct{} })
	for end := time.Now().Add(d); time.Now().Before(end); {
		select {
		case <-closer.Closed():
			return true
		case <-time.After(100 * time.Millisecond):
		}
	}
	return false
}
