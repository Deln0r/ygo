package main

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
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

// TestPrintedUpdate: what -print-update writes (writeUpdate) is a V1
// update the server takes, as curl --data-binary posts it.
func TestPrintedUpdate(t *testing.T) {
	var buf bytes.Buffer
	if err := writeUpdate(&buf, "from curl"); err != nil {
		t.Fatal(err)
	}
	srv := newServer()
	base, stop, err := listen(srv, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	auth := http.Header{"Authorization": {"Bearer " + demoToken}}
	if status, err := post(base+"notes", auth, buf.Bytes()); err != nil || status != http.StatusNoContent {
		t.Fatalf("POST: %d %v", status, err)
	}
	if got, err := serverText(base+"notes", auth); err != nil || got != "from curl" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestBearer(t *testing.T) {
	for header, want := range map[string]bool{
		"Bearer " + demoToken: true, "bearer " + demoToken: true, "BEARER  " + demoToken: true,
		demoToken: false, "Basic " + demoToken: false, "Bearer": false, "Bearer wrong": false, "": false,
	} {
		if got := bearerIs(header, demoToken); got != want {
			t.Errorf("%q: %v, want %v", header, got, want)
		}
	}
}
