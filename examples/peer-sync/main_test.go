package main

import (
	"strings"
	"testing"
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
