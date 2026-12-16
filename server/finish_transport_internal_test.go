package server

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestFinishTransport_WaitsForTheServersClose: a close the server started
// on another goroutine (Shutdown, CloseDocument) reaches the client with
// its code even when the connection's own goroutine finishes first. Its
// CloseNow used to take the socket before the other goroutine's Close, and
// the client saw the connection drop with no code: a Hocuspocus session
// whose key's load ended with the shutdown got there first a few times in
// a thousand (TestLoadContext_MoreOutcomes "a Hocuspocus key" failed so in
// CI). The owner is held where that race was: after it took the close
// (terminate) and before its Close, where its logf runs.
func TestFinishTransport_WaitsForTheServersClose(t *testing.T) {
	setup := func(t *testing.T) (*conn, <-chan websocket.StatusCode) {
		c, client, _ := slowCloseSetup(t, time.Second)
		c.queue = newSendQueue(-1, -1, time.Second)
		code := make(chan websocket.StatusCode, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _, err := client.Read(ctx)
			code <- websocket.CloseStatus(err)
		}()
		return c, code
	}
	t.Run("the client gets the code", func(t *testing.T) {
		c, code := setup(t)
		inLog, release, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(closed)
			c.closeFromServerLogged(websocket.StatusGoingAway, shuttingDownReason, func() {
				close(inLog)
				<-release
			})
		}()
		<-inLog
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			c.finishTransport()
		}()
		select {
		case <-finished:
			t.Error("finishTransport returned before the server's close began")
		case <-time.After(200 * time.Millisecond):
		}
		close(release)
		<-closed
		<-finished
		if got := <-code; got != websocket.StatusGoingAway {
			t.Errorf("the client got %v, want %v", got, websocket.StatusGoingAway)
		}
	})
	t.Run("an owner whose logf panics does not hold it", func(t *testing.T) {
		c, code := setup(t)
		go func() {
			defer func() { _ = recover() }()
			c.closeFromServerLogged(websocket.StatusGoingAway, shuttingDownReason, func() { panic("logger") })
		}()
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			for c.queue.terminalCause() != causeServerClose {
				time.Sleep(time.Millisecond)
			}
			c.finishTransport()
		}()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Fatal("finishTransport still waits for a close that panicked before it began")
		}
		// No one sent a close frame: the transport was cut.
		if got := <-code; got != -1 {
			t.Errorf("the client got %v, want the connection dropped", got)
		}
	})
}
