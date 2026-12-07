package server

import (
	"fmt"
	"testing"
)

// TestDrain: every call runs, in order, whatever panics; the panic that
// goes on is the last one raised.
func TestDrain(t *testing.T) {
	for _, c := range []struct {
		n      int
		panics map[int]bool
		want   any
	}{
		{0, nil, nil},
		{3, nil, nil},
		{3, map[int]bool{0: true}, "panic 0"},
		{3, map[int]bool{0: true, 1: true}, "panic 1"},
		{3, map[int]bool{2: true}, "panic 2"},
		{4, map[int]bool{0: true, 1: true, 2: true, 3: true}, "panic 3"},
	} {
		var ran []int
		got := func() (v any) {
			defer func() { v = recover() }()
			drain(c.n, func(i int) {
				ran = append(ran, i)
				if c.panics[i] {
					panic(fmt.Sprintf("panic %d", i))
				}
			})
			return nil
		}()
		want := make([]int, c.n)
		for i := range want {
			want[i] = i
		}
		if fmt.Sprint(ran) != fmt.Sprint(want) || got != c.want {
			t.Errorf("n=%d panics=%v: ran %v, recovered %v; want %v and %v", c.n, c.panics, ran, got, want, c.want)
		}
	}
}
