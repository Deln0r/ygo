package gomobile

import (
	"runtime"
	"sync"
	"weak"

	"github.com/Deln0r/ygo"
)

// The listener state of a document lives here, keyed by the core's
// document, so every wrapper of one document reaches the same state:
// wrappers made by NewDoc, by WithOrigin, and for a subdocument by
// SetSubdoc, GetSubdoc or an event. Both sides are weak: the registry keeps
// nothing alive. A docShared stays alive while a wrapper holds it, and once
// a listener is set, while the core's handler that ObserveUpdates or
// ObserveSubdocs registered holds it (core -> handler -> shared). A cycle
// listener -> wrapper -> core -> handler -> shared is then collected as a
// whole when nothing outside reaches it. A docShared collected while no
// handler held it had no listener, so a fresh one loses nothing and
// registers no second handler.
var registry struct {
	mu sync.Mutex
	m  map[weak.Pointer[ygo.Doc]]weak.Pointer[docShared]
}

// sharedFor returns the listener state of inner, making it on first use.
// The registry's mutex is a leaf: nothing is called while it is held.
func sharedFor(inner *ygo.Doc) *docShared {
	key := weak.Make(inner)
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.m == nil {
		registry.m = map[weak.Pointer[ygo.Doc]]weak.Pointer[docShared]{}
	}
	wp, known := registry.m[key]
	if sh := wp.Value(); known && sh != nil {
		return sh
	}
	sh := &docShared{}
	registry.m[key] = weak.Make(sh)
	if !known {
		// The key leaves when the core's document is collected.
		runtime.AddCleanup(inner, func(k weak.Pointer[ygo.Doc]) {
			registry.mu.Lock()
			delete(registry.m, k)
			registry.mu.Unlock()
		}, key)
	}
	return sh
}

// wrap returns a wrapper of inner with no origin, sharing inner's listener
// state with every other wrapper of it; nil for nil.
func wrap(inner *ygo.Doc) *Doc {
	if inner == nil {
		return nil
	}
	return &Doc{inner: inner, shared: sharedFor(inner)}
}
