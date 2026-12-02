package main

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRun runs the example: every phase is checked inside run (run fails
// when peers do not converge, or B is not cut off), and the transcript,
// printed from the peers' observed state, is the expected one.
func TestRun(t *testing.T) {
	var out strings.Builder
	if err := run(&out); err != nil {
		t.Fatal(err)
	}
	want := `offline: A="Hello from A. " B="Hello from B. "
B sends a step 1 with its state vector (6 bytes), A answers with a step 2 holding what it lacks (31 bytes)
A sends a step 1 with its state vector (6 bytes), B answers with a step 2 holding what it lacks (31 bytes)
synced: "Hello from A. Hello from B. "
live: "Hello from A. Hello from B. A again. B again. "
with C: "Hello from A. Hello from B. A again. B again. C joins. "
after B is back: "Hello from A. Hello from B. A again. B again. C joins. A meanwhile. B offline. "
`
	if out.String() != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", out.String(), want)
	}
}

// TestBusyPeersDoNotBlock: many concurrent commits on linked peers, more
// than an inbox holds, neither deadlock (callbacks only stage) nor lose
// an update, and shutdown returns.
func TestBusyPeersDoNotBlock(t *testing.T) {
	a, b := newPeer("A", 1), newPeer("B", 2)
	link(a, b, true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for _, p := range []*peer{a, b} {
			wg.Add(1)
			go func(p *peer) {
				defer wg.Done()
				for i := 0; i < 500; i++ {
					p.edit(letter(p))
				}
			}(p)
		}
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("concurrent commits deadlocked")
	}
	text, err := converge(a, b)
	if err != nil {
		t.Fatal(err)
	}
	if na, nb := strings.Count(text, "a"), strings.Count(text, "b"); na != 500 || nb != 500 {
		t.Fatalf("%d edits from A and %d from B arrived, want 500 each", na, nb)
	}
	stopped := make(chan struct{})
	go func() { shutdown(a, b); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown hung")
	}
}

// TestEditsWhileJoining: a peer that joins while another keeps editing
// ends up with every edit (linked before it catches up).
func TestEditsWhileJoining(t *testing.T) {
	a, c := newPeer("A", 1), newPeer("C", 3)
	defer shutdown(a, c)
	for i := 0; i < 50; i++ {
		a.edit("a")
	}
	editing := make(chan struct{})
	go func() {
		defer close(editing)
		for i := 0; i < 200; i++ {
			a.edit("b")
		}
	}()
	join(c, a)
	<-editing
	text, err := converge(a, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(text) != 250 {
		t.Fatalf("%d edits on C, want 250", len(text))
	}
}

// TestShutdownWhileForwarding: shutdown during heavy forwarding, without
// waiting for convergence, neither panics (no send on a closed inbox) nor
// hangs.
func TestShutdownWhileForwarding(t *testing.T) {
	for round := 0; round < 20; round++ {
		a, b, c := newPeer("A", 1), newPeer("B", 2), newPeer("C", 3)
		link(a, b, true)
		link(b, c, true)
		link(a, c, true)
		var wg sync.WaitGroup
		for _, p := range []*peer{a, b, c} {
			wg.Add(1)
			go func(p *peer) {
				defer wg.Done()
				for i := 0; i < 100; i++ {
					p.edit(letter(p))
				}
			}(p)
		}
		wg.Wait()
		stopped := make(chan struct{})
		go func() { shutdown(a, b, c); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("shutdown hung")
		}
	}
}

// TestThreePeersJoinWhileEditing: C joins while A and B keep editing; it
// catches up from both and ends up with every edit.
func TestThreePeersJoinWhileEditing(t *testing.T) {
	for round := 0; round < 10; round++ {
		a, b, c := newPeer("A", 1), newPeer("B", 2), newPeer("C", 3)
		link(a, b, true)
		var wg sync.WaitGroup
		for _, p := range []*peer{a, b} {
			wg.Add(1)
			go func(p *peer) {
				defer wg.Done()
				for i := 0; i < 100; i++ {
					p.edit(letter(p))
				}
			}(p)
		}
		join(c, a, b)
		wg.Wait()
		text, err := converge(a, b, c)
		if err != nil {
			t.Fatal(err)
		}
		if na, nb := strings.Count(text, "a"), strings.Count(text, "b"); na != 100 || nb != 100 {
			t.Fatalf("round %d: %d edits from A and %d from B, want 100 each", round, na, nb)
		}
		shutdown(a, b, c)
	}
}

// letter is what a peer types in the concurrent tests: a letter of its
// own, so two peers holding only their own edits never look converged.
func letter(p *peer) string { return strings.ToLower(p.name) }

// TestJoinSyncsWithEveryPeer: a peer joins two that are not synced with
// each other; it gets what each of them holds, since neither forwards what
// it received from the other.
func TestJoinSyncsWithEveryPeer(t *testing.T) {
	a, b, c := newPeer("A", 1), newPeer("B", 2), newPeer("C", 3)
	defer shutdown(a, b, c)
	for i := 0; i < 20; i++ {
		a.edit("a")
		b.edit("b")
	}
	// Forwarded to no one before C is linked, so only the sync carries them.
	if err := settle(a, b); err != nil {
		t.Fatal(err)
	}
	join(c, a, b)
	err := waitUntil("C to hold the edits of A and B", func() bool {
		text := c.text()
		return strings.Count(text, "a") == 20 && strings.Count(text, "b") == 20
	})
	if err != nil {
		t.Fatalf("%v: C=%q", err, c.text())
	}
}

// TestRejoinWhileEditing: B is cut off and edits while A and C keep
// editing, and joins again while they still do; everyone ends up with
// every edit.
func TestRejoinWhileEditing(t *testing.T) {
	for round := 0; round < 10; round++ {
		a, b, c := newPeer("A", 1), newPeer("B", 2), newPeer("C", 3)
		link(a, b, true)
		link(b, c, true)
		link(a, c, true)
		link(a, b, false)
		link(b, c, false)
		for i := 0; i < 50; i++ {
			b.edit("b")
		}
		var wg sync.WaitGroup
		for _, p := range []*peer{a, c} {
			wg.Add(1)
			go func(p *peer) {
				defer wg.Done()
				for i := 0; i < 100; i++ {
					p.edit(letter(p))
				}
			}(p)
		}
		join(b, a, c)
		wg.Wait()
		text, err := converge(a, b, c)
		if err != nil {
			t.Fatal(err)
		}
		na, nb, nc := strings.Count(text, "a"), strings.Count(text, "b"), strings.Count(text, "c")
		if na != 100 || nb != 50 || nc != 100 {
			t.Fatalf("round %d: %d edits from A, %d from B, %d from C; want 100, 50, 100", round, na, nb, nc)
		}
		shutdown(a, b, c)
	}
}

// TestSimultaneousStep1: two peers that edited apart send each other a
// step 1 at the same time; each handler answers through its own sender, to
// the peer the step 1 came from, and both end up with every edit.
func TestSimultaneousStep1(t *testing.T) {
	for round := 0; round < 20; round++ {
		a, b := newPeer("A", 1), newPeer("B", 2)
		for i := 0; i < 30; i++ {
			a.edit("a")
			b.edit("b")
		}
		if err := settle(a, b); err != nil {
			t.Fatal(err)
		}
		link(a, b, true)
		var wg sync.WaitGroup
		for _, pair := range [][2]*peer{{a, b}, {b, a}} {
			wg.Add(1)
			go func(pair [2]*peer) {
				defer wg.Done()
				handshake(pair[0], pair[1])
			}(pair)
		}
		wg.Wait()
		text, err := converge(a, b)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(text, "a") != 30 || strings.Count(text, "b") != 30 {
			t.Fatalf("round %d: %q", round, text)
		}
		if a.lastReply.Load() == 0 || b.lastReply.Load() == 0 {
			t.Fatalf("round %d: a step 1 went unanswered (A sent %d, B %d)", round, a.lastReply.Load(), b.lastReply.Load())
		}
		shutdown(a, b)
	}
}
