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
B sends its state vector (3 bytes), A answers with what it lacks (28 bytes)
A sends its state vector (3 bytes), B answers with what it lacks (28 bytes)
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
					p.edit("x")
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
	if len(text) != 1000 {
		t.Fatalf("%d edits arrived, want 1000", len(text))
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
	link(a, c, true)
	if _, _, err := handshake(a, c); err != nil {
		t.Fatal(err)
	}
	<-editing
	text, err := converge(a, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(text) != 250 {
		t.Fatalf("%d edits on C, want 250", len(text))
	}
}
