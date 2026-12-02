package main

import (
	"strings"
	"testing"

	"github.com/Deln0r/ygo"
)

// TestRun runs the example against its own server: run fails when the
// peers or the server do not converge, or when a request without the
// token is not refused or changes the document.
func TestRun(t *testing.T) {
	var out strings.Builder
	if err := run(&out); err != nil {
		t.Fatal(err)
	}
	want := `sync A: pulled changes false, now "Alice's line. "
sync B: pulled changes true, now "Alice's line. Bob's line. "
sync A: pulled changes true, now "Alice's line. Bob's line. "
converged: "Alice's line. Bob's line. "
poll with nothing new: pulled changes false
without the token: GET 401, POST 401, document unchanged
`
	if out.String() != want {
		t.Fatalf("transcript:\n%s\nwant:\n%s", out.String(), want)
	}
}

// TestPrintedUpdate: what -print-update writes is a V1 update with the
// text, what curl --data-binary posts.
func TestPrintedUpdate(t *testing.T) {
	src := ygo.NewDoc()
	appendText(src, "from curl")
	d := ygo.NewDoc()
	if err := ygo.ApplyUpdate(d, ygo.EncodeStateAsUpdate(src)); err != nil {
		t.Fatal(err)
	}
	if got := text(d); got != "from curl" {
		t.Fatalf("%q", got)
	}
}
