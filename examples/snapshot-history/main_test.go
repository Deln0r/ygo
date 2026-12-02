package main

import (
	"strings"
	"testing"
)

// TestRun runs the example: run fails when a version comes back other than
// recorded, when restoring changes the live document, when a replica
// rebuilds another text, or when a GC document is not refused; the
// transcript is printed from the restored documents.
func TestRun(t *testing.T) {
	var out strings.Builder
	if err := run(&out); err != nil {
		t.Fatal(err)
	}
	want := `current: "Draft two."
v1 (4-byte snapshot): "Draft one."
v2 (4-byte snapshot): "Draft one. A second sentence."
v3 (8-byte snapshot): "Draft two. A second sentence."
v4 (10-byte snapshot): "Draft two."
v2 on a replica: "Draft one. A second sentence."
a document with GC on: ErrSnapshotGC
`
	if out.String() != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", out.String(), want)
	}
}
