package server

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestSeed_CloseBoundsAHookIgnoringItsContext: Close waits for a seed at
// most the close limit, also when the hook does not return on its context.
func TestSeed_CloseBoundsAHookIgnoringItsContext(t *testing.T) {
	started := make(chan struct{})
	stuck := make(chan struct{})
	defer close(stuck)
	s := New(Options{
		OnSeed: func(context.Context, SeedInfo) ([]Seed, error) {
			close(started)
			<-stuck
			return nil, nil
		},
	})
	s.closeLimit = 100 * time.Millisecond
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.URL, "http")+"/room", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	<-started
	begin := time.Now()
	_ = s.Close(context.Background())
	if d := time.Since(begin); d > 3*time.Second {
		t.Errorf("Close took %v with a seed that ignores its context, want about the close limit", d)
	}
}
