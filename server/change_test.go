package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/awareness"
	"github.com/Deln0r/ygo/internal/doc"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/server"
)

// changeLog records what OnChangeFrom reports.
type changeLog struct {
	mu  sync.Mutex
	got []server.Change
}

func (l *changeLog) add(c server.Change) {
	c.Update = append([]byte(nil), c.Update...)
	l.mu.Lock()
	l.got = append(l.got, c)
	l.mu.Unlock()
}

func (l *changeLog) all() []server.Change {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]server.Change(nil), l.got...)
}

func (l *changeLog) wait(t *testing.T, n int) []server.Change {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if got := l.all(); len(got) >= n {
			return got
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("%d changes, want %d", len(l.all()), n)
	return nil
}

// dialAs connects a y-websocket client sending the X-User header.
func dialAs(t *testing.T, wsURL, docName string, clientID uint64, user string) *wsClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	h := http.Header{}
	if user != "" {
		h.Set("X-User", user)
	}
	c, _, err := websocket.Dial(ctx, strings.TrimRight(wsURL, "/")+"/"+docName, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	return &wsClient{conn: c, ctx: ctx, cancel: cancel, doc: doc.NewDocWithOptions(doc.Options{ClientID: clientID}), awareness: awareness.New(clientID)}
}

// TestChangeFrom_WebSocketSender: each client's change carries what
// OnConnectContext attached to its connection, its connection ID (the one
// OnConnectContext and OnDisconnect saw) and its upgrade request; a
// connection it refused gets no OnDisconnect, one it admitted does.
func TestChangeFrom_WebSocketSender(t *testing.T) {
	var log changeLog
	var mu sync.Mutex
	connIDs := map[string]string{}
	var disconnected []string
	wsURL, _ := startTestServer(t, server.Options{
		OnConnectContext: func(ci server.ConnectInfo) (any, error) {
			user := ci.Request.Header.Get("X-User")
			if user == "" {
				return nil, errors.New("who are you")
			}
			if ci.SocketID != ci.ConnID {
				t.Errorf("SocketID %q, ConnID %q: equal on y-websocket", ci.SocketID, ci.ConnID)
			}
			mu.Lock()
			connIDs[user] = ci.ConnID
			mu.Unlock()
			return user, nil
		},
		OnDisconnect: func(connID, _ string) {
			mu.Lock()
			disconnected = append(disconnected, connID)
			mu.Unlock()
		},
		OnChangeFrom: log.add,
	})
	alice := dialAs(t, wsURL, "doc", 1, "alice")
	syncClient(t, alice)
	bob := dialAs(t, wsURL, "doc", 2, "bob")
	syncClient(t, bob)
	alice.write(t, pushEnvelope(alice, "a"))
	log.wait(t, 1)
	bob.write(t, pushEnvelope(bob, "b"))
	got := log.wait(t, 2)
	for i, user := range []string{"alice", "bob"} {
		c := got[i]
		mu.Lock()
		id := connIDs[user]
		mu.Unlock()
		if c.Context != user || c.ConnID != id || c.SocketID != id || c.Source != server.SourceConnection ||
			c.Request == nil || c.Request.Header.Get("X-User") != user || c.Origin != nil || c.DocName != "doc" || len(c.Update) == 0 {
			t.Errorf("change %d: %+v, want sent by %s on %s", i, c, user, id)
		}
	}

	nobody := dialAs(t, wsURL, "doc", 3, "")
	if code := readUntilClosed(t, nobody); code != websocket.StatusPolicyViolation {
		t.Errorf("a refused connection closed with %d", code)
	}
	alice.close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(disconnected)
		mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(disconnected) != 1 || disconnected[0] != connIDs["alice"] {
		t.Errorf("OnDisconnect for %v, want only alice's %s", disconnected, connIDs["alice"])
	}
}

// TestChangeFrom_OnConnectContextPanic: a panic in OnConnectContext tears
// the connection down like OnConnect's, without OnDisconnect, and the
// server goes on.
func TestChangeFrom_OnConnectContextPanic(t *testing.T) {
	var mu sync.Mutex
	disconnects := 0
	wsURL, _ := startTestServer(t, server.Options{
		OnConnectContext: func(ci server.ConnectInfo) (any, error) {
			if ci.Request.Header.Get("X-User") == "boom" {
				panic("boom")
			}
			return "ok", nil
		},
		OnDisconnect: func(string, string) {
			mu.Lock()
			disconnects++
			mu.Unlock()
		},
	})
	boom := dialAs(t, wsURL, "doc", 1, "boom")
	readUntilClosed(t, boom)
	fine := dialAs(t, wsURL, "doc", 2, "fine")
	syncClient(t, fine)
	fine.close()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if disconnects > 1 {
		t.Errorf("%d disconnects, want at most the admitted one", disconnects)
	}
}

// readAuth reads frames for key until its auth reply, skipping the sync
// and awareness traffic other keys of the socket cause.
func readAuth(t *testing.T, x *hpSocket, key string) *syncpkg.Frame {
	t.Helper()
	for {
		k, f := x.read(t)
		if k == key && f.Type == syncpkg.MessageAuth {
			return f
		}
	}
}

// TestChangeFrom_HocuspocusKeys: two keys of one document on one socket,
// with different tokens: each change carries its own key's context and
// connection, the socket ID they share; a renewed token replaces the
// key's context and permission together; a refused one closes that key
// alone.
func TestChangeFrom_HocuspocusKeys(t *testing.T) {
	var log changeLog
	var mu sync.Mutex
	var refreshes []string
	url, _ := startTestServer(t, server.Options{
		OnAuthenticateContext: func(ai server.AuthenticateInfo) (server.AuthResult, error) {
			if ai.Token == "bad" {
				return server.AuthResult{}, errors.New("refused")
			}
			if ai.Refresh {
				mu.Lock()
				refreshes = append(refreshes, ai.Key+"="+ai.Token)
				mu.Unlock()
			}
			return server.AuthResult{Context: ai.Token, ReadOnly: ai.Token == "viewer"}, nil
		},
		OnChangeFrom: log.add,
	})
	x := hpDial(t, url)
	k1, k2 := "doc", "doc\x00s2"
	x.auth(t, k1, "alice", syncpkg.ScopeReadWrite)
	hpSync(t, x, k1)
	x.auth(t, k2, "bob", syncpkg.ScopeReadWrite)
	hpSync(t, x, k2)

	x.send(t, k1, syncpkg.EncodeSyncUpdate(hpUpdate(t, "from alice")))
	log.wait(t, 1)
	x.send(t, k2, syncpkg.EncodeSyncUpdate(hpUpdate(t, "from bob")))
	got := log.wait(t, 2)
	if got[0].Context != "alice" || got[1].Context != "bob" {
		t.Fatalf("contexts %v, %v", got[0].Context, got[1].Context)
	}
	if got[0].SocketID == "" || got[0].SocketID != got[1].SocketID || got[0].ConnID == got[1].ConnID || got[0].ConnID == "" {
		t.Fatalf("ids: %q/%q and %q/%q: one socket, two keys", got[0].ConnID, got[0].SocketID, got[1].ConnID, got[1].SocketID)
	}

	// Renewed: the key's context changes, its connection does not.
	x.send(t, k1, syncpkg.EncodeAuthToken("carol"))
	if f := readAuth(t, x, k1); f.AuthSub != syncpkg.AuthAuthenticated || string(f.Payload) != syncpkg.ScopeReadWrite {
		t.Fatalf("refresh reply %+v", f)
	}
	x.send(t, k1, syncpkg.EncodeSyncUpdate(hpUpdate(t, "from carol")))
	got = log.wait(t, 3)
	if got[2].Context != "carol" || got[2].ConnID != got[0].ConnID {
		t.Fatalf("after the refresh: %v on %q", got[2].Context, got[2].ConnID)
	}
	// Renewed as a viewer: read-only now, its update fires nothing.
	x.send(t, k2, syncpkg.EncodeAuthToken("viewer"))
	if f := readAuth(t, x, k2); string(f.Payload) != syncpkg.ScopeReadOnly {
		t.Fatalf("viewer refresh reply %+v", f)
	}
	x.send(t, k2, syncpkg.EncodeSyncUpdate(hpUpdate(t, "dropped")))
	// Refused: PermissionDenied, then the document's CLOSE, as Hocuspocus
	// closes the connection when onTokenSync throws; the other keys stay.
	x.send(t, k1, syncpkg.EncodeAuthToken("bad"))
	if f := readAuth(t, x, k1); f.AuthSub != syncpkg.AuthPermissionDenied {
		t.Fatalf("refused refresh reply %+v", f)
	}
	if f := readFor(t, x, k1, syncpkg.MessageClose); string(f.Payload) != "Unauthorized" {
		t.Fatalf("close after the refusal %+v", f)
	}
	// A write the refused sender had in flight is dropped, also once the
	// same key is authenticated again, by someone else: it never applies
	// under the new token.
	x.send(t, k1, syncpkg.EncodeSyncUpdate(hpUpdate(t, "in flight")))
	x.send(t, k1, syncpkg.EncodeAuthToken("frank"))
	if f := readAuth(t, x, k1); f.AuthSub != syncpkg.AuthAuthenticated {
		t.Fatalf("re-authentication reply %+v", f)
	}
	x.send(t, k1, syncpkg.EncodeSyncUpdate(hpUpdate(t, "from frank")))
	got = log.wait(t, 4)
	if got[3].Context != "frank" || fmt.Sprint(hpValues(t, got[3].Update)) != "[from frank]" {
		t.Fatalf("after re-authentication: %v %v", got[3].Context, hpValues(t, got[3].Update))
	}
	k3 := "doc\x00s3"
	x.send(t, k3, syncpkg.EncodeAuthToken("dave"))
	if f := readAuth(t, x, k3); f.AuthSub != syncpkg.AuthAuthenticated {
		t.Fatalf("sibling auth %+v", f)
	}
	x.send(t, k3, syncpkg.EncodeSyncUpdate(hpUpdate(t, "from dave")))
	log.wait(t, 5)
	time.Sleep(50 * time.Millisecond)
	got = log.all()
	if len(got) != 5 || got[4].Context != "dave" {
		t.Fatalf("changes after the refusal: %v", contexts(got))
	}
	for _, c := range got {
		if fmt.Sprint(hpValues(t, c.Update)) == "[in flight]" {
			t.Fatalf("the refused sender's write applied, as %v", c.Context)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(refreshes) != fmt.Sprint([]string{k1 + "=carol", k2 + "=viewer"}) {
		t.Errorf("refreshes %q", refreshes)
	}
}

// TestChangeFrom_RefusedReadmission: a revoked key whose next token is
// accepted but whose connection hook refuses it stays revoked, so a frame
// the refused sender had in flight is dropped, not queued for the token
// that is accepted after it.
func TestChangeFrom_RefusedReadmission(t *testing.T) {
	var log changeLog
	var refuseConnect atomic.Bool
	url, _ := startTestServer(t, server.Options{
		OnAuthenticateContext: func(ai server.AuthenticateInfo) (server.AuthResult, error) {
			if ai.Token == "bad" {
				return server.AuthResult{}, errors.New("refused")
			}
			return server.AuthResult{Context: ai.Token}, nil
		},
		OnConnectContext: func(server.ConnectInfo) (any, error) {
			if refuseConnect.Load() {
				return nil, errors.New("not now")
			}
			return nil, nil
		},
		OnChangeFrom: log.add,
	})
	x := hpDial(t, url)
	x.auth(t, "doc", "alice", syncpkg.ScopeReadWrite)
	hpSync(t, x, "doc")
	x.send(t, "doc", syncpkg.EncodeAuthToken("bad"))
	if f := readAuth(t, x, "doc"); f.AuthSub != syncpkg.AuthPermissionDenied {
		t.Fatalf("refused refresh reply %+v", f)
	}
	readFor(t, x, "doc", syncpkg.MessageClose)
	// The next token passes, the connection hook refuses the key.
	refuseConnect.Store(true)
	x.send(t, "doc", syncpkg.EncodeAuthToken("alice"))
	if f := readAuth(t, x, "doc"); f.AuthSub != syncpkg.AuthPermissionDenied || string(f.Payload) != "not now" {
		t.Fatalf("refused readmission reply %+v", f)
	}
	x.send(t, "doc", syncpkg.EncodeSyncUpdate(hpUpdate(t, "in flight")))
	refuseConnect.Store(false)
	x.send(t, "doc", syncpkg.EncodeAuthToken("bob"))
	if f := readAuth(t, x, "doc"); f.AuthSub != syncpkg.AuthAuthenticated {
		t.Fatalf("readmission reply %+v", f)
	}
	x.send(t, "doc", syncpkg.EncodeSyncUpdate(hpUpdate(t, "from bob")))
	log.wait(t, 1)
	time.Sleep(50 * time.Millisecond)
	got := log.all()
	if len(got) != 1 || got[0].Context != "bob" || fmt.Sprint(hpValues(t, got[0].Update)) != "[from bob]" {
		for _, c := range got {
			t.Logf("change %v as %v", hpValues(t, c.Update), c.Context)
		}
		t.Fatalf("%d changes, want only bob's", len(got))
	}
}

// TestChangeFrom_LargeRevokedKeys: keys of 1 MiB admitted and revoked one
// after another on one socket, one connection per document: each
// revocation frees the slot for the next key, every revoked key's frames
// stay dropped, and the session keeps a fixed-size fingerprint of each,
// not the key (the heap after a GC grows by far less than the keys).
func TestChangeFrom_LargeRevokedKeys(t *testing.T) {
	var log changeLog
	url, _ := startTestServer(t, server.Options{
		MaxConnsPerDoc: 1,
		OnAuthenticateContext: func(ai server.AuthenticateInfo) (server.AuthResult, error) {
			if ai.Token == "bad" {
				return server.AuthResult{}, errors.New("refused")
			}
			return server.AuthResult{Context: ai.Token}, nil
		},
		OnChangeFrom: log.add,
	})
	const n, size = 4, 1 << 20
	key := func(i int) string { return "doc\x00" + strings.Repeat(string(rune('a'+i)), size) }
	x := hpDial(t, url)
	x.ws.SetReadLimit(4 * size)
	// Megabytes masked and unmasked per frame: slow under -race with
	// coverage, so more than the dial's ten seconds.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	x.ctx = ctx
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := 0; i < n; i++ {
		k := key(i)
		x.auth(t, k, "alice", syncpkg.ScopeReadWrite)
		x.send(t, k, syncpkg.EncodeAuthToken("bad"))
		if f := readAuth(t, x, k); f.AuthSub != syncpkg.AuthPermissionDenied {
			t.Fatalf("key %d: refused refresh reply %+v", i, f)
		}
		readFor(t, x, k, syncpkg.MessageClose)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	grown := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("the heap grew by %d bytes over %d revoked keys of %d bytes", grown, n, size)
	if grown > n*size/2 {
		t.Fatalf("the heap grew by %d bytes over %d revoked keys of %d bytes", grown, n, size)
	}
	for _, i := range []int{0, n - 1} {
		x.send(t, key(i), syncpkg.EncodeSyncUpdate(hpUpdate(t, "dropped")))
	}
	k := key(0)
	x.auth(t, k, "bob", syncpkg.ScopeReadWrite)
	x.send(t, k, syncpkg.EncodeSyncUpdate(hpUpdate(t, "from bob")))
	// The update's SyncStatus carries the 1 MiB key and goes out before the
	// hooks run (Hocuspocus's order); read it, as a provider does.
	readFor(t, x, k, syncpkg.MessageSyncStatus)
	log.wait(t, 1)
	time.Sleep(50 * time.Millisecond)
	if got := log.all(); len(got) != 1 || got[0].Context != "bob" || fmt.Sprint(hpValues(t, got[0].Update)) != "[from bob]" {
		t.Fatalf("changes %v, want only bob's", contexts(got))
	}
}

// readFor reads frames until one of type typ for key, skipping the traffic
// of the socket's other keys.
func readFor(t *testing.T, x *hpSocket, key string, typ syncpkg.MessageType) *syncpkg.Frame {
	t.Helper()
	for {
		k, f := x.read(t)
		if k == key && f.Type == typ {
			return f
		}
	}
}

func contexts(cs []server.Change) []any {
	out := make([]any, len(cs))
	for i, c := range cs {
		out[i] = c.Context
	}
	return out
}

// TestChangeFrom_HTTPAndServerWrites: an HTTP sync POST reports its request
// and its *HTTPOrigin; a server write its *ServerOrigin (the transaction's
// own origin), no request, no connection; neither carries a context.
func TestChangeFrom_HTTPAndServerWrites(t *testing.T) {
	var log changeLog
	_, syncURL, s := startHTTPServer(t, server.Options{OnHTTPRequest: openHTTP, OnChangeFrom: log.add})
	if r := httpDo(t, http.MethodPost, syncURL+"doc", hpUpdate(t, "http"), map[string]string{"X-User": "poster"}); r.status/100 != 2 {
		t.Fatalf("POST %d", r.status)
	}
	got := log.wait(t, 1)
	h := got[0]
	ho, ok := h.Origin.(*server.HTTPOrigin)
	if h.Source != server.SourceHTTP || !ok || h.Request == nil || ho.Request != h.Request || h.Request.Header.Get("X-User") != "poster" ||
		h.ConnID != "" || h.SocketID != "" || h.Context != nil {
		t.Fatalf("HTTP change %+v", h)
	}

	ctx := context.Background()
	d, err := s.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var origin any
	if _, err := d.Apply(ctx, func(txn *doc.TransactionMut) error {
		origin = txn.Origin
		ygo.ArrayIn(txn, "items").Push(txn, "server")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got = log.wait(t, 2)
	w := got[1]
	if w.Source != server.SourceServer || w.Origin != origin || w.Request != nil || w.ConnID != "" || w.Context != nil {
		t.Fatalf("server change %+v (origin %p)", w, origin)
	}
	if err := d.ApplyUpdate(ctx, hpUpdate(t, "update")); err != nil {
		t.Fatal(err)
	}
	got = log.wait(t, 3)
	if _, ok := got[2].Origin.(*server.ServerOrigin); !ok || got[2].Source != server.SourceServer {
		t.Fatalf("ApplyUpdate change %+v", got[2])
	}
}

// TestChangeFrom_AloneAndAfterOnChange: OnChangeFrom alone (no Store, no
// OnChange, no backplane) still fires; with OnChange, it comes second; a
// read-only connection's update fires neither.
func TestChangeFrom_AloneAndAfterOnChange(t *testing.T) {
	var log changeLog
	wsURL, _ := startTestServer(t, server.Options{OnChangeFrom: log.add})
	c := dialClient(t, wsURL, "doc", 1)
	defer c.close()
	syncClient(t, c)
	c.write(t, pushEnvelope(c, "x"))
	log.wait(t, 1)

	var mu sync.Mutex
	var order []string
	wsURL, _ = startTestServer(t, server.Options{
		OnChange: func(string, []byte) {
			mu.Lock()
			order = append(order, "OnChange")
			mu.Unlock()
		},
		OnChangeFrom: func(server.Change) {
			mu.Lock()
			order = append(order, "OnChangeFrom")
			mu.Unlock()
		},
		ReadOnly: func(_ string, r *http.Request) bool { return r.Header.Get("X-User") == "viewer" },
	})
	viewer := dialAs(t, wsURL, "doc", 2, "viewer")
	defer viewer.close()
	syncClient(t, viewer)
	viewer.write(t, pushEnvelope(viewer, "dropped"))
	writer := dialAs(t, wsURL, "doc", 3, "writer")
	defer writer.close()
	syncClient(t, writer)
	writer.write(t, pushEnvelope(writer, "kept"))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(order)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(order) != "[OnChange OnChangeFrom]" {
		t.Errorf("calls %v, want one pair, OnChange first (the viewer's update fires nothing)", order)
	}
}

// TestChangeFrom_ConcurrentSources: WebSocket, HTTP and server writes at
// once each carry their own sender: the sender travels with the update,
// not on the document.
func TestChangeFrom_ConcurrentSources(t *testing.T) {
	var log changeLog
	wsURL, syncURL, s := startHTTPServer(t, server.Options{
		OnHTTPRequest:    openHTTP,
		OnConnectContext: func(ci server.ConnectInfo) (any, error) { return "ws-user", nil },
		OnChangeFrom:     log.add,
	})
	ctx := context.Background()
	d, err := s.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	c := dialClient(t, wsURL, "doc", 1)
	defer c.close()
	syncClient(t, c)
	const n = 20
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			httpDo(t, http.MethodPost, syncURL+"doc", hpUpdate(t, fmt.Sprint("h", i)), map[string]string{"X-User": "poster"})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			_ = d.ApplyUpdate(ctx, hpUpdate(t, fmt.Sprint("s", i)))
		}
	}()
	for i := 0; i < n; i++ {
		c.write(t, pushEnvelope(c, fmt.Sprint("w", i)))
	}
	wg.Wait()
	got := log.wait(t, 3*n)
	counts := map[server.ChangeSource]int{}
	for _, ch := range got {
		counts[ch.Source]++
		switch ch.Source {
		case server.SourceConnection:
			if ch.Context != "ws-user" || ch.Request == nil || ch.Origin != nil {
				t.Fatalf("WebSocket change %+v", ch)
			}
		case server.SourceHTTP:
			if ch.Context != nil || ch.Request == nil || ch.Request.Header.Get("X-User") != "poster" {
				t.Fatalf("HTTP change %+v", ch)
			}
		case server.SourceServer:
			if _, ok := ch.Origin.(*server.ServerOrigin); !ok || ch.Context != nil || ch.Request != nil {
				t.Fatalf("server change %+v", ch)
			}
		}
	}
	if counts[server.SourceConnection] != n || counts[server.SourceHTTP] != n || counts[server.SourceServer] != n {
		t.Fatalf("counts %v", counts)
	}
}

// TestChangeFrom_HocuspocusGate: with OnAuthenticateContext alone, a key's
// frames wait for its token: sent before it, an update applies only once
// the token is accepted, and never when it is refused.
func TestChangeFrom_HocuspocusGate(t *testing.T) {
	var log changeLog
	url, _ := startTestServer(t, server.Options{
		OnAuthenticateContext: func(ai server.AuthenticateInfo) (server.AuthResult, error) {
			if ai.Token == "bad" {
				return server.AuthResult{}, errors.New("refused")
			}
			return server.AuthResult{Context: ai.Token}, nil
		},
		OnChangeFrom: log.add,
	})
	x := hpDial(t, url)
	x.send(t, "refused", syncpkg.EncodeSyncUpdate(hpUpdate(t, "never")))
	x.send(t, "refused", syncpkg.EncodeAuthToken("bad"))
	if f := readAuth(t, x, "refused"); f.AuthSub != syncpkg.AuthPermissionDenied {
		t.Fatalf("reply %+v", f)
	}
	x.send(t, "doc", syncpkg.EncodeSyncUpdate(hpUpdate(t, "early")))
	time.Sleep(50 * time.Millisecond)
	if got := log.all(); len(got) != 0 {
		t.Fatalf("applied before any token: %v", contexts(got))
	}
	x.send(t, "doc", syncpkg.EncodeAuthToken("erin"))
	log.wait(t, 1)
	time.Sleep(50 * time.Millisecond)
	if got := log.all(); len(got) != 1 || got[0].Context != "erin" || got[0].DocName != "doc" {
		t.Fatalf("changes %v", contexts(got))
	}
}

// TestChangeFrom_RefreshKeepsTheReadOnlyCeiling: Options.ReadOnly keeps a
// key read-only whatever a renewed token says.
func TestChangeFrom_RefreshKeepsTheReadOnlyCeiling(t *testing.T) {
	url, _ := startTestServer(t, server.Options{
		OnAuthenticateContext: func(ai server.AuthenticateInfo) (server.AuthResult, error) {
			return server.AuthResult{Context: ai.Token}, nil
		},
		ReadOnly: func(string, *http.Request) bool { return true },
	})
	x := hpDial(t, url)
	x.auth(t, "doc", "first", syncpkg.ScopeReadOnly)
	hpSync(t, x, "doc")
	x.send(t, "doc", syncpkg.EncodeAuthToken("second"))
	if f := readAuth(t, x, "doc"); string(f.Payload) != syncpkg.ScopeReadOnly {
		t.Fatalf("after the refresh: %+v", f)
	}
}

// TestChange_DocRef: Change.Doc reads the copy the change was made to,
// after the hook returned and after that copy was let go: its last
// state, also when another copy was loaded in its place since.
func TestChange_DocRef(t *testing.T) {
	refs := make(chan server.Change, 8)
	wsURL, s := startTestServer(t, server.Options{OnChangeFrom: func(c server.Change) { refs <- c }})
	c := dialClient(t, wsURL, "doc", 1)
	syncClient(t, c)
	c.write(t, pushEnvelope(c, "first"))
	ch := <-refs
	if ch.Doc == nil || ch.Doc.Name() != "doc" {
		t.Fatalf("Doc %v", ch.Doc)
	}
	c.close()
	waitFor(t, 5*time.Second, func() bool { return s.Stats().Documents == 0 })
	if got := stateItems(t, ch.Doc.State()); fmt.Sprint(got) != "[first]" {
		t.Fatalf("the copy let go reads %v", got)
	}
	// A copy loaded afresh (no Store: empty) is another one.
	c2 := dialClient(t, wsURL, "doc", 2)
	defer c2.close()
	syncClient(t, c2)
	c2.write(t, pushEnvelope(c2, "second"))
	ch2 := <-refs
	if got := stateItems(t, ch2.Doc.State()); fmt.Sprint(got) != "[second]" {
		t.Fatalf("the new copy reads %v", got)
	}
	if got := stateItems(t, ch.Doc.State()); fmt.Sprint(got) != "[first]" {
		t.Fatalf("the old copy now reads %v", got)
	}
	var n int
	ch2.Doc.Read(func(txn *ygo.Transaction) { n = len(txn.RootBranches()) })
	if n != 1 {
		t.Fatalf("Read saw %d roots", n)
	}
}

// TestDisconnectContext: OnDisconnectContext gets the connection's
// request and its context as it is when it leaves, after OnDisconnect,
// on both dialects; a connection refused gets neither.
func TestDisconnectContext(t *testing.T) {
	var mu sync.Mutex
	var got []string
	wsURL, _ := startTestServer(t, server.Options{
		OnConnectContext: func(ci server.ConnectInfo) (any, error) {
			if ci.Request.URL.Query().Get("deny") != "" {
				return nil, errors.New("no")
			}
			return "ctx-" + ci.DocName, nil
		},
		OnDisconnect: func(connID, docName string) {
			mu.Lock()
			got = append(got, "plain "+docName)
			mu.Unlock()
		},
		OnDisconnectContext: func(di server.DisconnectInfo) {
			mu.Lock()
			got = append(got, fmt.Sprintf("info %s %v %s %v", di.DocName, di.Context, di.Request.URL.Query().Get("u"), di.ConnID != "" && di.SocketID != ""))
			mu.Unlock()
		},
	})
	c := dialClient(t, wsURL, "ws-doc?u=ann", 1)
	syncClient(t, c)
	c.close()
	h := hpDial(t, wsURL+"?u=bob")
	h.auth(t, "hp-doc", "", syncpkg.ScopeReadWrite)
	_ = h.ws.Close(websocket.StatusNormalClosure, "")
	waitFor(t, 5*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 4 })
	_ = dialExpectClose(t, wsURL, "denied?deny=1")
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	want := []string{"plain ws-doc", "info ws-doc ctx-ws-doc ann true", "plain hp-doc", "info hp-doc ctx-hp-doc bob true"}
	sort.Strings(got)
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

// TestCloseDocument_WaitsForDisconnectHooks: CloseDocument with force
// returns once the hooks of the connections it closed have returned, on
// both dialects; a hook that waits for the document itself holds it at
// most the close limit.
func TestCloseDocument_WaitsForDisconnectHooks(t *testing.T) {
	var done atomic.Int32
	var s *server.Server
	var wsURL string
	wsURL, s = startTestServer(t, server.Options{
		OnDisconnectContext: func(di server.DisconnectInfo) {
			time.Sleep(50 * time.Millisecond)
			done.Add(1)
		},
	})
	c := dialClient(t, wsURL, "doc", 1)
	syncClient(t, c)
	h := hpDial(t, wsURL)
	h.auth(t, "doc", "", syncpkg.ScopeReadWrite)
	hpAwaitStats(t, s, 1, 2)
	if err := s.CloseDocument(context.Background(), "doc", true); err != nil {
		t.Fatal(err)
	}
	if n := done.Load(); n != 2 {
		t.Fatalf("CloseDocument returned with %d of 2 disconnect hooks done", n)
	}

	// A hook that waits for the document it leaves: bounded by the close
	// limit.
	stuck := make(chan struct{})
	var s2 *server.Server
	wsURL2, s2 := startTestServer(t, server.Options{
		OnDisconnectContext: func(di server.DisconnectInfo) { <-stuck },
	})
	t.Cleanup(func() { close(stuck) }) // before the server's Close, which waits for the hook
	server.SetCloseHandshakeLimit(s2, 200*time.Millisecond)
	c2 := dialClient(t, wsURL2, "doc", 2)
	syncClient(t, c2)
	start := time.Now()
	if err := s2.CloseDocument(context.Background(), "doc", true); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("CloseDocument took %v with a hook that does not return", d)
	}
}

// TestClose_WaitsForDisconnectHooks: a connection that left on its own
// let its document go before its disconnect hook ran; Close waits for the
// hook all the same, within its context.
func TestClose_WaitsForDisconnectHooks(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var done atomic.Bool
	wsURL, s := startTestServer(t, server.Options{
		OnDisconnectContext: func(server.DisconnectInfo) {
			close(entered)
			<-release
			done.Store(true)
		},
	})
	c := dialClient(t, wsURL, "doc", 1)
	syncClient(t, c)
	c.close()
	<-entered
	waitFor(t, 5*time.Second, func() bool { return s.Stats().Documents == 0 })
	closed := make(chan error, 1)
	go func() { closed <- s.Close(context.Background()) }()
	select {
	case err := <-closed:
		t.Fatalf("Close returned (%v) while a disconnect hook ran", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-closed; err != nil || !done.Load() {
		t.Fatalf("Close: %v, hook done %v", err, done.Load())
	}
}

// TestClose_DisconnectHookBound: a disconnect hook that does not return
// holds Close at most the close limit.
func TestClose_DisconnectHookBound(t *testing.T) {
	stuck := make(chan struct{})
	entered := make(chan struct{})
	wsURL, s := startTestServer(t, server.Options{
		OnDisconnectContext: func(server.DisconnectInfo) {
			close(entered)
			<-stuck
		},
	})
	t.Cleanup(func() { close(stuck) }) // before the server's own cleanup
	server.SetCloseHandshakeLimit(s, 200*time.Millisecond)
	c := dialClient(t, wsURL, "doc", 1)
	syncClient(t, c)
	c.close()
	<-entered
	start := time.Now()
	if err := s.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Close took %v with a hook that does not return", d)
	}
}
