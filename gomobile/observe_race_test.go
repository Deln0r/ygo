package gomobile

import (
	"sync"
	"testing"

	"github.com/Deln0r/ygo"
)

type nopTextListener struct{}

func (nopTextListener) OnTextChange([]byte) {}

type nopMapListener struct{}

func (nopMapListener) OnMapChange([]byte) {}

type nopArrayListener struct{}

func (nopArrayListener) OnArrayChange([]byte) {}

// Concurrent ObserveChanges on one handle replace one another: one
// listener stays registered, none is left behind without a removal.
func TestObserveChanges_ConcurrentReplace(t *testing.T) {
	d := NewDoc()
	text, m, arr := d.Text("t"), d.Map("m"), d.Array("a")
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(3)
		go func() { defer wg.Done(); text.ObserveChanges(nopTextListener{}) }()
		go func() { defer wg.Done(); m.ObserveChanges(nopMapListener{}) }()
		go func() { defer wg.Done(); arr.ObserveChanges(nopArrayListener{}) }()
	}
	wg.Wait()
	for name, n := range map[string]int{
		"text":  len(text.inner.Branch().Observers),
		"map":   len(m.inner.Branch().Observers),
		"array": len(arr.inner.Branch().Observers),
	} {
		if n != 1 {
			t.Errorf("%s: %d observers registered, want 1", name, n)
		}
	}
}

type nopDeepListener struct{}

func (nopDeepListener) OnDeepChange([]byte) {}

// Concurrent ObserveDeepChanges and ObserveChanges on one handle, while
// another goroutine edits: each slot ends with one listener, and the deep
// one never removes the shallow one.
func TestObserveDeepChanges_ConcurrentReplace(t *testing.T) {
	d := NewDoc()
	text, m, arr := d.Text("t"), d.Map("m"), d.Array("a")
	var wg sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 64; i++ {
			_ = text.InsertAt(0, "x")
			m.SetString("k", "v")
			_ = arr.PushJSON([]byte(`1`))
		}
	}()
	for i := 0; i < 32; i++ {
		wg.Add(6)
		go func() { defer wg.Done(); text.ObserveDeepChanges(nopDeepListener{}) }()
		go func() { defer wg.Done(); m.ObserveDeepChanges(nopDeepListener{}) }()
		go func() { defer wg.Done(); arr.ObserveDeepChanges(nopDeepListener{}) }()
		go func() { defer wg.Done(); text.ObserveChanges(nopTextListener{}) }()
		go func() { defer wg.Done(); m.ObserveChanges(nopMapListener{}) }()
		go func() { defer wg.Done(); arr.ObserveChanges(nopArrayListener{}) }()
	}
	wg.Wait()
	<-done
	for name, b := range map[string]interface {
		Branch() *ygo.Branch
	}{"text": text.inner, "map": m.inner, "array": arr.inner} {
		if n := len(b.Branch().Observers); n != 1 {
			t.Errorf("%s: %d observers, want 1", name, n)
		}
		if n := len(b.Branch().DeepObservers); n != 1 {
			t.Errorf("%s: %d deep observers, want 1", name, n)
		}
	}
}
