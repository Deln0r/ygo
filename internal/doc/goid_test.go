package doc

import (
	"runtime"
	"testing"
)

func TestParseGoid(t *testing.T) {
	for _, c := range []struct {
		in   string
		want uint64
	}{
		{"goroutine 18 [running]:\nmain.main()", 18},
		{"goroutine 1 [running]:", 1},
		{"goroutine 18446744073709551615 [running]:", 1<<64 - 1},
		{"goroutine 18446744073709551616 [running]:", 0}, // overflows
		{"goroutine 99999999999999999999999 [", 0},
		{"goroutine 18", 0},  // cut before the space
		{"goroutine ", 0},    // no digits
		{"goroutine x [", 0}, // not a number
		{"goroutine 018 [", 0},
		{"goroutine 0 [", 0},
		{"goroutine -1 [", 0},
		{"goroutine 18[running]", 0},
		{"Goroutine 18 [", 0},
		{"gorout", 0},
		{"", 0},
	} {
		if got := parseGoid([]byte(c.in)); got != c.want {
			t.Errorf("parseGoid(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

// The ID is the same on one goroutine and differs on another, on the Go
// this runs on (CI: the oldest supported and the latest).
func TestGoid(t *testing.T) {
	a, b := goid(), goid()
	if a == 0 || a != b {
		t.Fatalf("goid on one goroutine: %d, %d (%s)", a, b, runtime.Version())
	}
	other := make(chan uint64)
	go func() { other <- goid() }()
	if o := <-other; o == 0 || o == a {
		t.Fatalf("goid on another goroutine: %d, this one %d", o, a)
	}
}
