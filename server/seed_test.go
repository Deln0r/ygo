package server_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
	"github.com/Deln0r/ygo/internal/memstore"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/internal/types"
	"github.com/Deln0r/ygo/server"
)

// seedOf is a V1 update of a document whose array root holds values,
// written by client 900.
func seedOf(t *testing.T, root string, values ...any) []byte {
	t.Helper()
	return seedBy(t, 900, root, values...)
}

// seedBy is seedOf written by client.
func seedBy(t *testing.T, client uint64, root string, values ...any) []byte {
	t.Helper()
	d := doc.NewDocWithOptions(doc.Options{ClientID: client})
	txn := d.WriteTxn()
	types.NewArray(txn.GetOrCreateBranch(root)).Push(txn, values...)
	txn.Commit()
	return encoding.EncodeStateAsUpdate(d)
}

// serverValues opens docName on srv and returns its root's array values.
func serverValues(t *testing.T, srv *server.Server, docName, root string) []any {
	t.Helper()
	d, err := srv.OpenDocument(context.Background(), docName)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	state, err := d.State()
	if err != nil {
		t.Fatal(err)
	}
	local := doc.NewDoc()
	if err := encoding.ApplyUpdate(local, state); err != nil {
		t.Fatal(err)
	}
	return types.NewArray(local.Branch(root)).ToSlice()
}

func waitSeed(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestSeed_OnceAfterAdmission: OnSeed runs once per residency, for the first
// admitted connection, with its request and context; a refused connection
// never seeds. The seed reaches the clients, the Store and OnChangeFrom.
func TestSeed_OnceAfterAdmission(t *testing.T) {
	store, err := memstore.Open(filepath.Join(t.TempDir(), "rooms.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var mu sync.Mutex
	var infos []server.SeedInfo
	var changes []server.Change
	var ops []string
	url, _ := startTestServer(t, server.Options{
		Store: store,
		OnConnectContext: func(ci server.ConnectInfo) (any, error) {
			if ci.DocName == "deny" {
				return nil, errors.New("no")
			}
			return "ctx-" + ci.DocName, nil
		},
		OnSeed: func(_ context.Context, info server.SeedInfo) ([]server.Seed, error) {
			mu.Lock()
			infos = append(infos, info)
			mu.Unlock()
			return []server.Seed{{Root: "items", Update: seedOf(t, "items", "seeded")}}, nil
		},
		OnChangeFrom: func(c server.Change) {
			mu.Lock()
			changes = append(changes, c)
			mu.Unlock()
		},
		OnServerWrite: func(_ context.Context, w server.ServerWrite) error {
			mu.Lock()
			ops = append(ops, w.Op)
			mu.Unlock()
			return nil
		},
	})
	denied := dialClient(t, url, "deny", 3)
	if code := readUntilClosed(t, denied); code != websocket.StatusPolicyViolation {
		t.Fatalf("refused connection closed with %v", code)
	}
	a := dialClient(t, url, "room", 1)
	defer a.close()
	readUntilItems(t, "first client", a, 1)
	b := dialClient(t, url, "room", 2)
	defer b.close()
	b.write(t, syncpkg.EncodeSyncStep1([]byte{0})) // ask for the state
	readUntilItems(t, "second client", b, 1)

	mu.Lock()
	defer mu.Unlock()
	if len(infos) != 1 {
		t.Fatalf("OnSeed called %d times, want once (the refused connection must not seed)", len(infos))
	}
	if infos[0].DocName != "room" || infos[0].Request == nil || infos[0].Context != "ctx-room" || infos[0].Doc == nil {
		t.Errorf("SeedInfo %+v", infos[0])
	}
	updates, err := store.GetUpdates(context.Background(), "room")
	if err != nil || len(updates) == 0 {
		t.Fatalf("Store holds %d updates (%v), want the seed", len(updates), err)
	}
	seeded := false
	for _, c := range changes {
		if c.DocName == "room" && c.Source == server.SourceServer && bytes.Contains(c.Update, []byte("seeded")) {
			seeded = true
		}
	}
	if !seeded {
		t.Errorf("OnChangeFrom did not report the seed as a server change: %+v", changes)
	}
	if fmt.Sprint(ops) != "[seed]" {
		t.Errorf("OnServerWrite ops %v, want [seed]", ops)
	}
}

// TestSeed_OnlyIntoEmptyRoots: a seed whose root a client wrote first is
// not applied; another root of the same answer is.
func TestSeed_OnlyIntoEmptyRoots(t *testing.T) {
	release := make(chan struct{})
	url, srv := startTestServer(t, server.Options{
		OnSeed: func(context.Context, server.SeedInfo) ([]server.Seed, error) {
			<-release
			return []server.Seed{
				{Root: "items", Update: seedOf(t, "items", "seeded")},
				{Root: "gone", Update: seedOf(t, "gone", "seeded")},
				{Root: "other", Update: seedOf(t, "other", "seeded")},
			}, nil
		},
	})
	a := dialClient(t, url, "room", 1)
	defer a.close()
	pushItem(t, a, "items", "first")
	// "gone" held an item a client deleted: not empty for a seed either.
	gone := types.NewArray(a.doc.Branch("gone"))
	txn := a.doc.WriteTxn()
	gone.Push(txn, "x")
	txn.Commit()
	txn = a.doc.WriteTxn()
	gone.Delete(txn, 0, 1)
	txn.Commit()
	a.write(t, syncpkg.EncodeSyncUpdate(encoding.EncodeStateAsUpdate(a.doc)))
	waitSeed(t, "the client's item", func() bool { return len(serverValues(t, srv, "room", "items")) == 1 })
	time.Sleep(50 * time.Millisecond)
	close(release)
	waitSeed(t, "the other root's seed", func() bool { return len(serverValues(t, srv, "room", "other")) == 1 })
	if got := fmt.Sprint(serverValues(t, srv, "room", "items")); got != "[first]" {
		t.Errorf("items = %s, want [first]: the seed of a root a client wrote first must not apply", got)
	}
	if got := fmt.Sprint(serverValues(t, srv, "room", "gone")); got != "[]" {
		t.Errorf("gone = %s, want []: a root whose items were deleted is not empty", got)
	}
}

// TestSeed_DroppedForAnotherResidency: a seed that ends after its document
// was let go and loaded again is dropped; the new residency seeds again.
func TestSeed_DroppedForAnotherResidency(t *testing.T) {
	var calls, seedWrites atomic.Int32
	var lateChange atomic.Bool
	firstRelease := make(chan struct{})
	firstDone := make(chan struct{})
	url, srv := startTestServer(t, server.Options{
		OnSeed: func(context.Context, server.SeedInfo) ([]server.Seed, error) {
			if calls.Add(1) == 1 {
				defer close(firstDone)
				<-firstRelease
				return []server.Seed{{Root: "items", Update: seedOf(t, "items", "late")}}, nil
			}
			return []server.Seed{{Root: "items", Update: seedOf(t, "items", "second")}}, nil
		},
		OnServerWrite: func(_ context.Context, w server.ServerWrite) error {
			if w.Op == "seed" {
				seedWrites.Add(1)
			}
			return nil
		},
		OnChangeFrom: func(c server.Change) {
			if bytes.Contains(c.Update, []byte("late")) {
				lateChange.Store(true)
			}
		},
	})
	a := dialClient(t, url, "room", 1)
	a.close()
	waitSeed(t, "the first seed to start", func() bool { return calls.Load() == 1 })
	// The document is evicted once its only connection left (no idle
	// timeout); a new connection loads it again.
	var b *wsClient
	waitSeed(t, "a second residency", func() bool {
		if b != nil {
			b.close()
		}
		b = dialClient(t, url, "room", 2)
		time.Sleep(20 * time.Millisecond)
		return calls.Load() >= 2
	})
	defer b.close()
	b.write(t, syncpkg.EncodeSyncStep1([]byte{0}))
	readUntilItems(t, "client of the second residency", b, 1)
	close(firstRelease)
	<-firstDone
	time.Sleep(50 * time.Millisecond)
	if got := fmt.Sprint(serverValues(t, srv, "room", "items")); got != "[second]" {
		t.Errorf("items = %s, want [second]: a seed for a document let go must be dropped", got)
	}
	// Nor written to the copy let go: no server write, no change.
	if n := seedWrites.Load(); n != 1 {
		t.Errorf("%d seed writes, want 1 (the second residency's)", n)
	}
	if lateChange.Load() {
		t.Error("the late seed was reported as a change")
	}
}

// TestSeed_CloseCancelsAndDrops: Close ends the seed's context, and what
// the hook returns after that is not applied.
func TestSeed_CloseCancelsAndDrops(t *testing.T) {
	started := make(chan struct{})
	var applied atomic.Bool
	srv := server.New(server.Options{
		OnSeed: func(ctx context.Context, _ server.SeedInfo) ([]server.Seed, error) {
			close(started)
			<-ctx.Done()
			return []server.Seed{{Root: "items", Update: seedOf(t, "items", "late")}}, nil
		},
		OnServerWrite: func(_ context.Context, w server.ServerWrite) error {
			if w.Op == "seed" {
				applied.Store(true)
			}
			return nil
		},
	})
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()
	c := dialClient(t, "ws"+strings.TrimPrefix(httpSrv.URL, "http"), "room", 1)
	defer c.close()
	<-started
	done := make(chan error, 1)
	go func() { done <- srv.Close(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
	if applied.Load() {
		t.Error("a seed returned after Close was applied")
	}
}

// TestSeed_NotForHTTPOrServerOpens: HTTP sync requests and server-side
// opens do not seed.
func TestSeed_NotForHTTPOrServerOpens(t *testing.T) {
	var calls atomic.Int32
	srv := server.New(server.Options{
		OnSeed: func(context.Context, server.SeedInfo) ([]server.Seed, error) {
			calls.Add(1)
			return nil, nil
		},
	})
	defer srv.Close(context.Background())
	d, err := srv.OpenDocument(context.Background(), "open")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Apply(context.Background(), func(txn *doc.TransactionMut) error {
		types.NewArray(txn.GetOrCreateBranch("items")).Push(txn, "x")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d.Close()
	h := httptest.NewServer(srv.HTTPSyncHandler())
	defer h.Close()
	resp, err := http.Get(h.URL + "/read")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	time.Sleep(50 * time.Millisecond)
	if n := calls.Load(); n != 0 {
		t.Errorf("OnSeed called %d times by server opens and HTTP sync", n)
	}
}

// TestSeed_HocuspocusKey: a Hocuspocus key seeds once it is admitted, with
// the context authentication gave it, and gets the seed.
func TestSeed_HocuspocusKey(t *testing.T) {
	infos := make(chan server.SeedInfo, 2)
	url, _ := startTestServer(t, server.Options{
		OnAuthenticateContext: func(server.AuthenticateInfo) (server.AuthResult, error) {
			return server.AuthResult{Context: "user-1"}, nil
		},
		OnSeed: func(_ context.Context, info server.SeedInfo) ([]server.Seed, error) {
			infos <- info
			return []server.Seed{{Root: "items", Update: seedOf(t, "items", "seeded")}}, nil
		},
	})
	c := hpDial(t, url)
	c.auth(t, "room", "token", syncpkg.ScopeReadWrite)
	info := <-infos
	if info.DocName != "room" || info.Context != "user-1" || info.Request == nil {
		t.Errorf("SeedInfo %+v", info)
	}
	// The seed may land before the key is ready for broadcasts: ask for
	// the state, and again after each answer that does not hold it yet.
	c.send(t, "room", syncpkg.EncodeSyncStep1([]byte{0}))
	deadline := time.Now().Add(5 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("the key never got the seed")
		}
		_, f := c.read(t)
		if f.Type != syncpkg.MessageSync || (f.SyncSub != syncpkg.SyncUpdate && f.SyncSub != syncpkg.SyncStep2) {
			continue
		}
		if fmt.Sprint(hpValues(t, f.Payload)) == "[seeded]" {
			break
		}
		if f.SyncSub == syncpkg.SyncStep2 {
			time.Sleep(10 * time.Millisecond)
			c.send(t, "room", syncpkg.EncodeSyncStep1([]byte{0}))
		}
	}
}

// TestSeed_ApplyPanicLogged: a hook that panics during a seed's server
// write is logged instead of ending the process; the write stays and the
// next seed applies.
func TestSeed_ApplyPanicLogged(t *testing.T) {
	var buf syncBuffer
	var panicked atomic.Bool
	url, srv := startTestServer(t, server.Options{
		Logger: slog.New(slog.NewTextHandler(&buf, nil)),
		OnSeed: func(context.Context, server.SeedInfo) ([]server.Seed, error) {
			return []server.Seed{
				{Root: "items", Update: seedOf(t, "items", "first")},
				{Root: "other", Update: seedBy(t, 901, "other", "second")},
			}, nil
		},
		OnChangeFrom: func(c server.Change) {
			if c.Source == server.SourceServer && panicked.CompareAndSwap(false, true) {
				panic("boom")
			}
		},
	})
	c := dialClient(t, url, "room", 1)
	defer c.close()
	waitSeed(t, "the second seed", func() bool { return len(serverValues(t, srv, "room", "other")) == 1 })
	if got := fmt.Sprint(serverValues(t, srv, "room", "items")); got != "[first]" {
		t.Errorf("items = %s, want [first]: the panicking write committed", got)
	}
	waitSeed(t, "the panic line", func() bool { return strings.Contains(buf.String(), `msg="panic applying a seed"`) })
	if !strings.Contains(buf.String(), "panic=boom") {
		t.Errorf("log:\n%s", buf.String())
	}
}

// TestSeed_ErrorAndPanicLogged: a failing or panicking OnSeed is logged and
// the document goes on.
func TestSeed_ErrorAndPanicLogged(t *testing.T) {
	var buf syncBuffer
	var calls atomic.Int32
	url, _ := startTestServer(t, server.Options{
		Logger: slog.New(slog.NewTextHandler(&buf, nil)),
		OnSeed: func(_ context.Context, info server.SeedInfo) ([]server.Seed, error) {
			if calls.Add(1) == 1 {
				return nil, errors.New("receiver down")
			}
			panic("boom")
		},
	})
	// One document at a time: the line is limited to one a second.
	for i, want := range []string{"receiver down", "panicked: boom"} {
		c := dialClient(t, url, fmt.Sprint("doc", i), uint64(i+1))
		pushItem(t, c, "items", "x")
		readUntilItems(t, want, c, 1)
		c.close()
		waitSeed(t, want, func() bool { return strings.Contains(buf.String(), want) })
		time.Sleep(1100 * time.Millisecond)
	}
	if !strings.Contains(buf.String(), `msg="seed failed"`) {
		t.Errorf("log:\n%s", buf.String())
	}
}

// syncBuffer is a bytes.Buffer safe for the logger's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestDocRef_Seeded: the copy holds the seeds as the server would apply
// them (only into an empty root, a bad one left out); the document does
// not change.
func TestDocRef_Seeded(t *testing.T) {
	release := make(chan struct{})
	got := make(chan string, 1)
	url, srv := startTestServer(t, server.Options{
		OnSeed: func(_ context.Context, info server.SeedInfo) ([]server.Seed, error) {
			<-release
			copied := info.Doc.Seeded([]server.Seed{
				{Root: "items", Update: seedBy(t, 901, "items", "seeded")},
				{Root: "bad", Update: []byte{0xff}},
				{Root: "other", Update: seedBy(t, 902, "other", "seeded")},
			})
			read := func(r *server.DocRef, root string) string {
				local := doc.NewDoc()
				if err := encoding.ApplyUpdate(local, r.State()); err != nil {
					return err.Error()
				}
				return fmt.Sprint(types.NewArray(local.Branch(root)).ToSlice())
			}
			got <- strings.Join([]string{copied.Name(), read(copied, "items"), read(copied, "other"), read(info.Doc, "items"), read(info.Doc, "other")}, " ")
			return nil, nil
		},
	})
	c := dialClient(t, url, "room", 1)
	defer c.close()
	pushItem(t, c, "items", "first")
	waitSeed(t, "the client's item", func() bool { return len(serverValues(t, srv, "room", "items")) == 1 })
	close(release)
	if g, want := <-got, "room [first] [seeded] [first] []"; g != want {
		t.Errorf("copy items, copy other, document items, document other = %q, want %q", g, want)
	}
}

// flushPanicStore is a Store whose next Flush panics once armed.
type flushPanicStore struct {
	*memstore.Store
	armed atomic.Bool
}

func (s *flushPanicStore) Flush(ctx context.Context, docName string) error {
	if s.armed.CompareAndSwap(true, false) {
		panic("flush boom")
	}
	return s.Store.Flush(ctx, docName)
}

// TestSeed_ReleasePanicLogged: the seed's pin is the document's last hold
// once its only client left, so letting it go evicts the document with a
// final flush; a Store that panics there is logged, not the end of the
// process, and Close still returns.
func TestSeed_ReleasePanicLogged(t *testing.T) {
	mem, err := memstore.Open(filepath.Join(t.TempDir(), "rooms.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	store := &flushPanicStore{Store: mem}
	var buf syncBuffer
	writing := make(chan struct{})
	release := make(chan struct{})
	srv := server.New(server.Options{
		Store:  store,
		Logger: slog.New(slog.NewTextHandler(&buf, nil)),
		OnSeed: func(context.Context, server.SeedInfo) ([]server.Seed, error) {
			return []server.Seed{{Root: "items", Update: seedOf(t, "items", "seeded")}}, nil
		},
		OnServerWrite: func(_ context.Context, w server.ServerWrite) error {
			if w.Op == "seed" {
				close(writing)
				<-release
			}
			return nil
		},
	})
	httpSrv := httptest.NewServer(srv.Handler())
	defer httpSrv.Close()
	c := dialClient(t, "ws"+strings.TrimPrefix(httpSrv.URL, "http"), "room", 1)
	<-writing
	c.close()
	waitSeed(t, "the client to leave", func() bool { return srv.Stats().Connections == 0 })
	store.armed.Store(true)
	close(release)
	// The final flush's panic is recovered where it happens (flushDoc) and
	// logged as a failed flush; the seed's goroutine goes on.
	waitSeed(t, "the flush failure line", func() bool { return strings.Contains(buf.String(), "Store.Flush panicked: flush boom") })
	done := make(chan error, 1)
	go func() { done <- srv.Close(context.Background()) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return: the seed's operation was not ended")
	}
}
