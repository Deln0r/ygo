package server_test

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/internal/types"
	"github.com/Deln0r/ygo/server"
)

// slowDial dials l and gives the client an end that takes what the server
// sends at rate bytes per second; delivered, when not nil, counts the bytes
// taken. Over net.Pipe the server's write completes only as the client
// reads, so the server's progress is exactly the client's: a loopback TCP
// proxy let the kernel hold megabytes in between (sized by autotuning and
// load), which made the next write and a pong wait for that backlog and the
// tests flaky on a busy Linux runner.
func (l *pipeListener) slowDial(rate int, delivered *atomic.Int64) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := l.dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &slowReadConn{Conn: c, rate: rate, delivered: delivered}, nil
	}
}

// slowReadConn paces Read at rate bytes per second, in reads of at most
// 16 KiB.
type slowReadConn struct {
	net.Conn
	rate      int
	delivered *atomic.Int64
}

func (c *slowReadConn) Read(p []byte) (int, error) {
	if len(p) > 16<<10 {
		p = p[:16<<10]
	}
	n, err := c.Conn.Read(p)
	if n > 0 {
		if c.delivered != nil {
			c.delivered.Add(int64(n))
		}
		time.Sleep(time.Duration(int64(n) * int64(time.Second) / int64(c.rate)))
	}
	return n, err
}

// dialWith opens a WebSocket to docName on l through dial.
func dialWith(ctx context.Context, t *testing.T, dial func(context.Context, string, string) (net.Conn, error), docName string) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.Dial(ctx, "ws://pipe/"+docName, &websocket.DialOptions{HTTPClient: &http.Client{Transport: &http.Transport{DialContext: dial}}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A ping that arrives while the server writes one long message to that
// client gets its pong, and the client is not dropped. The server answers
// pings from its read loop, and the pong needs the connection's frame
// lock; the message used to go out as one frame under that lock, so a
// write of more than 5 seconds made the pong fail and the read loop end
// the connection. Here 8 MiB reaches the client at 1 MiB/s.
func TestServer_PingDuringLongWrite(t *testing.T) {
	l, _ := startPipeServer(t, server.Options{
		OriginPatterns: []string{"*"}, ReadLimit: 64 << 20,
		MaxSendQueueBytes: 64 << 20, WriteTimeout: time.Minute,
	})
	var delivered atomic.Int64
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	slow := dialWith(ctx, t, l.slowDial(1<<20, &delivered), "room")
	defer slow.CloseNow()
	slow.SetReadLimit(-1)
	got := make(chan int, 1)
	readErr := make(chan error, 1)
	go func() {
		for {
			_, msg, err := slow.Read(ctx)
			if err != nil {
				readErr <- err
				return
			}
			if len(msg) > 4<<20 {
				got <- len(msg)
				return
			}
		}
	}()
	time.Sleep(300 * time.Millisecond) // the handshake frames are through

	peer := dialWith(ctx, t, l.dial, "room")
	defer peer.CloseNow()
	go func() { // a client reads as it writes: a pipe holds nothing unread
		for {
			if _, _, err := peer.Read(ctx); err != nil {
				return
			}
		}
	}()
	d := doc.NewDocWithOptions(doc.Options{ClientID: 77})
	m := types.NewMap(d.Branch("m"))
	txn := d.WriteTxn()
	m.Set(txn, "blob", []byte(strings.Repeat("x", 8<<20)))
	txn.Commit()
	if err := peer.Write(ctx, websocket.MessageBinary, syncpkg.EncodeSyncUpdate(encoding.EncodeStateAsUpdate(d))); err != nil {
		t.Fatal(err)
	}

	// Ping once the server is a megabyte into the 8 MiB write.
	for delivered.Load() < 1<<20 {
		time.Sleep(20 * time.Millisecond)
	}
	pctx, pcancel := context.WithTimeout(ctx, 15*time.Second)
	defer pcancel()
	if err := slow.Ping(pctx); err != nil {
		t.Fatalf("no pong during the long write: %v", err)
	}
	select {
	case n := <-got:
		if n < 8<<20 {
			t.Errorf("got %d bytes, want the whole update", n)
		}
	case err := <-readErr:
		t.Fatalf("the connection ended during the long write: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the update never arrived")
	}
}

// A slow client joins a room whose document takes longer than WriteTimeout
// to send, while a peer keeps editing, and converges. The write timeout
// bounded the whole message, so the initial sync was cut every time; and
// the peer's edits, queued while it was written, counted as the client
// falling behind its room. Now the timeout is how long a write may make no
// progress, and fan-out queued during the connection's own reply waits
// from the reply's end. Here 6 MiB goes at 1 MiB/s with a 2-second
// WriteTimeout and an edit every 300 ms.
func TestServer_SlowClientGetsLargeDocument(t *testing.T) {
	l, _ := startPipeServer(t, server.Options{
		OriginPatterns: []string{"*"}, ReadLimit: 64 << 20,
		MaxSendQueueBytes: 64 << 20, WriteTimeout: 2 * time.Second,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	peer := dialWith(ctx, t, l.dial, "room")
	defer peer.CloseNow()
	peer.SetReadLimit(-1)
	go func() { // drain what the server sends the peer
		for {
			if _, _, err := peer.Read(ctx); err != nil {
				return
			}
		}
	}()
	d := doc.NewDocWithOptions(doc.Options{ClientID: 78})
	m := types.NewMap(d.Branch("m"))
	txn := d.WriteTxn()
	m.Set(txn, "blob", []byte(strings.Repeat("y", 6<<20)))
	txn.Commit()
	if err := peer.Write(ctx, websocket.MessageBinary, syncpkg.EncodeSyncUpdate(encoding.EncodeStateAsUpdate(d))); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond) // the server has the document

	stop := make(chan struct{})
	defer close(stop)
	go func() { // a small edit every 300 ms
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(300 * time.Millisecond):
			}
			rtxn := d.ReadTxn()
			sv := rtxn.Store().GetStateVector()
			rtxn.Close()
			txn := d.WriteTxn()
			m.Set(txn, "n", int64(i))
			txn.Commit()
			rtxn = d.ReadTxn()
			diff := encoding.EncodeDiff(d, rtxn, sv)
			rtxn.Close()
			if err := peer.Write(ctx, websocket.MessageBinary, syncpkg.EncodeSyncUpdate(diff)); err != nil {
				return
			}
		}
	}()

	slow := dialWith(ctx, t, l.slowDial(1<<20, nil), "room")
	defer slow.CloseNow()
	slow.SetReadLimit(-1)
	type read struct {
		msg []byte
		err error
	}
	reads := make(chan read, 64)
	go func() { // reading from the start: a pipe holds nothing unread
		for {
			_, msg, err := slow.Read(ctx)
			reads <- read{msg, err}
			if err != nil {
				return
			}
		}
	}()
	// Ask for the document, as a y-websocket client opens.
	if err := slow.Write(ctx, websocket.MessageBinary, syncpkg.EncodeSyncStep1([]byte{0})); err != nil {
		t.Fatal(err)
	}
	big, after := false, 0
	for after < 3 {
		r := <-reads
		if r.err != nil {
			t.Fatalf("the slow client was cut (%v); document received: %v, updates after it: %d", r.err, big, after)
		}
		if len(r.msg) > 4<<20 {
			big = true
		} else if big {
			after++
		}
	}
}
