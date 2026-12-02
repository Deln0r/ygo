package main

import (
	"strings"
	"testing"
)

// TestRun runs the example: run fails when an edit or presence does not
// cross from one server to the other, or presence outlives its client.
// The servers have no Store, so only the backplane carries anything after
// both clients have synced.
func TestRun(t *testing.T) {
	var out strings.Builder
	if err := run(&out); err != nil {
		t.Fatal(err)
	}
	want := `alice on server one, bob on server two
both see: [alice: draft the plan bob: review it]
bob sees alice's presence: {"name":"alice"}
alice left: her presence is gone on server two
`
	if out.String() != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", out.String(), want)
	}
}
