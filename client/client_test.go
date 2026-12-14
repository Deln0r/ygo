package client_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo/client"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/internal/types"
	"github.com/Deln0r/ygo/server"
)

func startServer(t *testing.T) string {
	t.Helper()
	srv := server.New(server.Options{OriginPatterns: []string{"*"}})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close(context.Background())
	})
	return "ws://" + strings.TrimPrefix(ts.URL, "http://")
}

func dial(t *testing.T, url, docName string, clientID uint64) *client.Client {
	t.Helper()
	c, err := client.New(client.Options{
		URL:     url,
		DocName: docName,
		Doc:     doc.NewDocWithOptions(doc.Options{ClientID: clientID}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func mapOf(c *client.Client) *types.Map {
	return types.NewMap(c.Doc().Branch("settings"))
}

// getKey reads one map key under a read transaction: with a live
// client applying remote updates concurrently, unsynchronized reads
// race (the wrappers' lock-free read contract requires the caller to
// hold a transaction).
func getKey(c *client.Client, key string) any {
	m := mapOf(c)
	rtxn := c.Doc().ReadTxn()
	defer rtxn.Close()
	return m.Get(key)
}

// TestClient_TwoClients_Converge: a local edit on A reaches B through
// a real server, with no manual frame plumbing.
func TestClient_TwoClients_Converge(t *testing.T) {
	url := startServer(t)
	a := dial(t, url, "room", 41)
	b := dial(t, url, "room", 42)
	waitFor(t, "a synced", a.Synced)
	waitFor(t, "b synced", b.Synced)

	am := mapOf(a)
	txn := a.Doc().WriteTxn()
	am.Set(txn, "theme", "dark")
	txn.Commit()

	waitFor(t, "b sees theme", func() bool {
		return getKey(b, "theme") == "dark"
	})

	// And the reverse direction.
	bm := mapOf(b)
	txn = b.Doc().WriteTxn()
	bm.Set(txn, "lang", "go")
	txn.Commit()
	waitFor(t, "a sees lang", func() bool {
		return getKey(a, "lang") == "go"
	})
}

// TestClient_LateJoiner_GetsHistory: edits made before B ever
// connected arrive via the handshake.
func TestClient_LateJoiner_GetsHistory(t *testing.T) {
	url := startServer(t)
	a := dial(t, url, "room", 43)
	waitFor(t, "a synced", a.Synced)

	am := mapOf(a)
	txn := a.Doc().WriteTxn()
	am.Set(txn, "k", "early")
	txn.Commit()
	waitFor(t, "server has the edit", func() bool {
		// A round-trip through a second observer is the only external
		// signal; just give the update a beat to land.
		return true
	})

	b := dial(t, url, "room", 44)
	waitFor(t, "b sees pre-connect edit", func() bool {
		return getKey(b, "k") == "early"
	})
}

// TestClient_OfflineEditsFlowOnConnect: edits made BEFORE Connect are
// pushed up by the handshake diff.
func TestClient_OfflineEditsFlowOnConnect(t *testing.T) {
	url := startServer(t)

	offline, err := client.New(client.Options{
		URL: url, DocName: "room",
		Doc: doc.NewDocWithOptions(doc.Options{ClientID: 45}),
	})
	if err != nil {
		t.Fatal(err)
	}
	om := types.NewMap(offline.Doc().Branch("settings"))
	txn := offline.Doc().WriteTxn()
	om.Set(txn, "made", "offline")
	txn.Commit()

	if err := offline.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = offline.Close() })

	b := dial(t, url, "room", 46)
	waitFor(t, "offline edit reached b", func() bool {
		return getKey(b, "made") == "offline"
	})
}

// TestClient_AwarenessPropagates: A's awareness state shows up in B's
// awareness map.
func TestClient_AwarenessPropagates(t *testing.T) {
	url := startServer(t)
	a := dial(t, url, "room", 47)
	b := dial(t, url, "room", 48)
	waitFor(t, "b synced", b.Synced)

	a.SetAwarenessState([]byte(`{"name":"alice"}`))

	waitFor(t, "b sees alice", func() bool {
		states := b.Awareness().States()
		return string(states[47]) == `{"name":"alice"}`
	})
}

// TestClient_SyncedCallback fires true after the handshake.
func TestClient_SyncedCallback(t *testing.T) {
	url := startServer(t)
	synced := make(chan bool, 4)
	c, err := client.New(client.Options{
		URL: url, DocName: "room",
		OnSynced: func(v bool) { synced <- v },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	select {
	case v := <-synced:
		if !v {
			t.Error("first OnSynced = false, want true")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OnSynced never fired")
	}
}

// After a remote update, a local edit sends only this client's own change.
// The remote content came from the server, which has it; it used to go back
// with the next local edit, so in a room with several writers every message
// also carried the others' changes since the sender's last send, and large
// ones went past the server's ReadLimit.
func TestClient_LocalEditCarriesOnlyOwnChanges(t *testing.T) {
	srv := server.New(server.Options{OriginPatterns: []string{"*"}})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close(context.Background())
	})
	// What a client sent is read off the wire, in front of the server: the
	// server's OnChange gets what an update changed, so an update that
	// carried A's change back would reach it as B's edit alone.
	url, sent := wireTap(t, "ws://"+strings.TrimPrefix(ts.URL, "http://"))
	// sentBy returns the first update on the wire that carries an item of
	// client cid, or nil.
	sentBy := func(cid uint64) []byte {
		for _, u := range sent() {
			if dec, _, err := encoding.DecodeUpdate(u); err == nil && len(dec.Blocks[cid]) > 0 {
				return u
			}
		}
		return nil
	}
	a := dial(t, url, "room", 51)
	b := dial(t, url, "room", 52)
	waitFor(t, "a synced", a.Synced)
	waitFor(t, "b synced", b.Synced)

	am, bm := mapOf(a), mapOf(b) // before any transaction: Branch takes the doc lock
	big := strings.Repeat("x", 20000)
	txn := a.Doc().WriteTxn()
	am.Set(txn, "big", big)
	txn.Commit()
	waitFor(t, "b sees big", func() bool { return getKey(b, "big") == big })
	if n := len(sentBy(51)); n < 20000 {
		t.Fatalf("the wire tap read A's edit as %d bytes: it does not see what clients send", n)
	}

	txn = b.Doc().WriteTxn()
	bm.Set(txn, "small", "y")
	txn.Commit()
	waitFor(t, "B's edit is on the wire", func() bool { return sentBy(52) != nil })
	if n := len(sentBy(52)); n > 1000 {
		t.Fatalf("B's one small edit went out as a %d-byte update: it carried A's change back", n)
	}
}

// wireTap is a WebSocket proxy in front of the server at backend. It
// returns its own URL and a function giving the document updates clients
// have sent through it so far (the payloads of their SyncStep2 and
// SyncUpdate messages), as they were on the wire.
func wireTap(t *testing.T, backend string) (url string, sent func() [][]byte) {
	t.Helper()
	var mu sync.Mutex
	var updates [][]byte
	ctx, cancel := context.WithCancel(context.Background())
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cc, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer cc.CloseNow()
		bc, _, err := websocket.Dial(ctx, backend+r.URL.Path, nil)
		if err != nil {
			return
		}
		defer bc.CloseNow()
		cc.SetReadLimit(-1)
		bc.SetReadLimit(-1)
		done := make(chan struct{}, 2)
		pipe := func(from, to *websocket.Conn, record bool) {
			defer func() { done <- struct{}{} }()
			for {
				typ, msg, err := from.Read(ctx)
				if err != nil {
					return
				}
				if record {
					if f, _, err := syncpkg.DecodeEnvelope(msg); err == nil && f.Type == syncpkg.MessageSync &&
						(f.SyncSub == syncpkg.SyncStep2 || f.SyncSub == syncpkg.SyncUpdate) {
						mu.Lock()
						updates = append(updates, append([]byte(nil), f.Payload...))
						mu.Unlock()
					}
				}
				if err := to.Write(ctx, typ, msg); err != nil {
					return
				}
			}
		}
		go pipe(bc, cc, false)
		go pipe(cc, bc, true)
		<-done
	}))
	t.Cleanup(func() {
		cancel()
		ts.Close()
	})
	return "ws://" + strings.TrimPrefix(ts.URL, "http://"), func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return append([][]byte(nil), updates...)
	}
}

// A client runs the format cleanup after a remote update and forwards it
// like any local edit, as a yjs client does: B bolds offline what A bolds
// online; when B connects, both clean up the duplicate opening marker (the
// lower client's, 271828182:0) and the server receives that deletion.
//
// Usually both clients send it as an update of its own (yjs 13.6.33
// encodes it as 0001d689cf8101010001), but on a slow machine the deletion
// can reach the server inside another update. The test used to require the
// separate update: it failed in one of six CI attempts on 8 Nov 2026, and
// in 5 of 150 runs in a Linux container limited to 0.25 CPU with -race and
// coverage, where this version passed 150 of 150.
func TestClient_ForwardsFormatCleanup(t *testing.T) {
	var mu sync.Mutex
	var applied [][]byte
	srv := server.New(server.Options{
		OriginPatterns: []string{"*"},
		OnChange: func(_ string, update []byte) {
			mu.Lock()
			applied = append(applied, append([]byte(nil), update...))
			mu.Unlock()
		},
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close(context.Background())
	})
	url := "ws://" + strings.TrimPrefix(ts.URL, "http://")
	a := dial(t, url, "room", 3141592653)
	waitFor(t, "a synced", a.Synced)
	at := types.NewText(a.Doc().Branch("t"))
	txn := a.Doc().WriteTxn()
	_ = at.Insert(txn, 0, "xy")
	txn.Commit()

	bdoc := doc.NewDocWithOptions(doc.Options{ClientID: 271828182})
	bt := types.NewText(bdoc.Branch("t"))
	if err := encoding.ApplyUpdate(bdoc, encoding.EncodeStateAsUpdate(a.Doc())); err != nil {
		t.Fatal(err)
	}
	txn = bdoc.WriteTxn()
	_ = bt.Format(txn, 0, 2, types.Attrs{"bold": true})
	txn.Commit()
	txn = a.Doc().WriteTxn()
	_ = at.Format(txn, 0, 2, types.Attrs{"bold": true})
	txn.Commit()

	b, err := client.New(client.Options{URL: url, DocName: "room", Doc: bdoc})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	waitFor(t, "the server gets the cleanup", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, u := range applied {
			dec, _, err := encoding.DecodeUpdate(u)
			if err == nil && dec.DeleteSet.Contains(271828182, 0) {
				return true
			}
		}
		return false
	})
}

// Two clients that start with the same client ID end up with different
// ones and converge: the first update that brings the other's edits under
// the shared ID gives the receiver a new ID, so the edits both make
// afterwards cannot collide. Before, each skipped the other's items as
// already known and the two diverged.
func TestClient_SameClientIDConverges(t *testing.T) {
	url := startServer(t)
	a := dial(t, url, "room", 77)
	waitFor(t, "a synced", a.Synced)
	am := mapOf(a)
	txn := a.Doc().WriteTxn()
	am.Set(txn, "first", "a")
	txn.Commit()
	b := dial(t, url, "room", 77)
	waitFor(t, "b got a's edit", func() bool { return getKey(b, "first") == "a" })
	// Both edit after the first exchange.
	txn = a.Doc().WriteTxn()
	am.Set(txn, "from-a", "x")
	txn.Commit()
	bm := mapOf(b)
	txn = b.Doc().WriteTxn()
	bm.Set(txn, "from-b", "y")
	txn.Commit()
	waitFor(t, "both edits on both sides", func() bool {
		return getKey(a, "from-b") == "y" && getKey(b, "from-a") == "x"
	})
	if b.Doc().ClientID() == 77 {
		t.Fatal("b kept client ID 77 after receiving a's edits under it")
	}
}

// The client in Hocuspocus mode syncs with the ygo server's base
// endpoint, which speaks Hocuspocus, with a y-websocket client of the same
// document on the document's path.
func TestClient_HocuspocusAgainstYgoServer(t *testing.T) {
	base := startServer(t)
	hc, err := client.New(client.Options{
		URL: base + "/", DocName: "room", Hocuspocus: true,
		Doc: doc.NewDocWithOptions(doc.Options{ClientID: 61}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := hc.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hc.Close() })
	ws := dial(t, base, "room", 62) // the client appends the document name to the URL
	waitFor(t, "both synced", func() bool { return hc.Synced() && ws.Synced() })

	hm := mapOf(hc)
	txn := hc.Doc().WriteTxn()
	hm.Set(txn, "from", "hocuspocus")
	txn.Commit()
	waitFor(t, "the y-websocket client to see the Hocuspocus client's edit", func() bool { return getKey(ws, "from") == "hocuspocus" })

	wm := mapOf(ws)
	txn = ws.Doc().WriteTxn()
	wm.Set(txn, "from2", "y-websocket")
	txn.Commit()
	waitFor(t, "the Hocuspocus client to see the y-websocket client's edit", func() bool { return getKey(hc, "from2") == "y-websocket" })
}
