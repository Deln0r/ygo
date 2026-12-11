package gomobile_test

import (
	"bytes"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/gomobile"
)

// The int64 forms of the client-ID API are what Swift and Kotlin see
// (gobind binds no uint64).

func TestClientID64_Doc(t *testing.T) {
	d, err := gomobile.NewDocWithClientID64(42)
	if err != nil {
		t.Fatal(err)
	}
	if d.ClientID64() != 42 || d.ClientID() != 42 {
		t.Fatalf("ClientID64 = %d, ClientID = %d; want 42", d.ClientID64(), d.ClientID())
	}
	if err := d.Text("t").InsertAt(0, "x"); err != nil {
		t.Fatal(err)
	}
	// State vector: one client, ID 42, clock 1.
	if sv := d.EncodeStateVector(); !bytes.Equal(sv, []byte{1, 42, 1}) {
		t.Fatalf("state vector %x, want the edit under client 42 (01 2a 01)", sv)
	}
	top, err := gomobile.NewDocWithClientID64(int64(ygo.MaxClientID))
	if err != nil {
		t.Fatal(err)
	}
	if top.ClientID64() != int64(ygo.MaxClientID) {
		t.Fatalf("ClientID64 = %d, want %d", top.ClientID64(), ygo.MaxClientID)
	}
	one, err := gomobile.NewDocWithClientID64(1)
	if err != nil || one.ClientID64() != 1 {
		t.Fatalf("NewDocWithClientID64(1): %v, ID %v", err, one)
	}
}

func TestClientID64_DocRejectsOutOfRange(t *testing.T) {
	for _, id := range []int64{0, -1, int64(ygo.MaxClientID) + 1, math.MaxInt64, math.MinInt64} {
		d, err := gomobile.NewDocWithClientID64(id)
		if err == nil || d != nil {
			t.Errorf("NewDocWithClientID64(%d) = %v, %v; want an error and no document", id, d, err)
			continue
		}
		if !strings.Contains(err.Error(), strconv.FormatInt(id, 10)) {
			t.Errorf("error %q does not name the ID %d", err, id)
		}
	}
}

// The ID follows the document: a collision gives it a new one.
func TestClientID64_FollowsACollision(t *testing.T) {
	d, err := gomobile.NewDocWithClientID64(71)
	if err != nil {
		t.Fatal(err)
	}
	other, err := gomobile.NewDocWithClientID64(71)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Text("t").InsertAt(0, "x"); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyUpdate(other.EncodeStateAsUpdate()); err != nil {
		t.Fatal(err)
	}
	if d.ClientID() == 71 {
		t.Fatal("the document kept ID 71 after an update written under it")
	}
	if uint64(d.ClientID64()) != d.ClientID() {
		t.Fatalf("ClientID64 = %d, ClientID = %d", d.ClientID64(), d.ClientID())
	}
}

// Only the Go-only uint64 constructors make an ID above 2^63-1; the int64
// forms give -1 for it, and the largest int64 as it is.
func TestClientID64_Overflow(t *testing.T) {
	if got := gomobile.NewDocWithClientID(1 << 63).ClientID64(); got != -1 {
		t.Errorf("Doc ID 2^63: ClientID64 = %d, want -1", got)
	}
	if got := gomobile.NewDocWithClientID(math.MaxUint64).ClientID64(); got != -1 {
		t.Errorf("Doc ID 2^64-1: ClientID64 = %d, want -1", got)
	}
	if got := gomobile.NewDocWithClientID(math.MaxInt64).ClientID64(); got != math.MaxInt64 {
		t.Errorf("Doc ID 2^63-1: ClientID64 = %d", got)
	}
	if got := gomobile.NewAwareness(1 << 63).ClientID64(); got != -1 {
		t.Errorf("Awareness ID 2^63: ClientID64 = %d, want -1", got)
	}
	if got := gomobile.NewAwareness(math.MaxInt64).ClientID64(); got != math.MaxInt64 {
		t.Errorf("Awareness ID 2^63-1: ClientID64 = %d", got)
	}
	c := gomobile.NewClient("ws://127.0.0.1:1/unused", "room", gomobile.NewDocWithClientID(1<<63))
	if got := c.ClientID64(); got != -1 {
		t.Errorf("Client before Connect, document ID 2^63: ClientID64 = %d, want -1", got)
	}
}

// NewDocWithClientID64 makes its document as NewDoc does: every wrapper
// of it shares one update listener.
func TestClientID64_DocSharesListeners(t *testing.T) {
	d, err := gomobile.NewDocWithClientID64(5)
	if err != nil {
		t.Fatal(err)
	}
	first, second := &updateCount{}, &updateCount{}
	d.ObserveUpdates(first)
	d.WithOrigin("o").ObserveUpdates(second)
	if err := d.Text("t").InsertAt(0, "x"); err != nil {
		t.Fatal(err)
	}
	if first.get() != 0 || second.get() != 1 {
		t.Fatalf("updates: first listener %d, second %d; want the second to replace the first (0, 1)", first.get(), second.get())
	}
	if d.WithOrigin("o").ClientID64() != 5 {
		t.Fatal("a WithOrigin handle reports another ID")
	}
}

// A subdocument takes its parent's ID once inserted, as in yjs; every
// handle of it reports that.
func TestClientID64_SubdocTakesTheParentsID(t *testing.T) {
	parent, err := gomobile.NewDocWithClientID64(300)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := gomobile.NewDocWithClientID64(400)
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Map("files").SetSubdoc("notes", sub); err != nil {
		t.Fatal(err)
	}
	got := parent.Map("files").GetSubdoc("notes")
	for name, h := range map[string]*gomobile.Doc{"original": sub, "WithOrigin": sub.WithOrigin("o"), "GetSubdoc": got} {
		if h.ClientID64() != 300 {
			t.Errorf("%s handle: ClientID64 = %d, want the parent's 300", name, h.ClientID64())
		}
	}
	// The handle GetSubdoc gives shares the update listener of the one
	// NewDocWithClientID64 made: setting one there replaces the first.
	first, second := &updateCount{}, &updateCount{}
	sub.ObserveUpdates(first)
	got.ObserveUpdates(second)
	if err := sub.Text("t").InsertAt(0, "x"); err != nil {
		t.Fatal(err)
	}
	if first.get() != 0 || second.get() != 1 {
		t.Fatalf("updates: first listener %d, second %d; want the GetSubdoc handle's to replace the first (0, 1)", first.get(), second.get())
	}
}

func TestClientID64_Awareness(t *testing.T) {
	for _, id := range []int64{0, 7, int64(ygo.MaxClientID)} {
		a, err := gomobile.NewAwarenessWithClientID64(id)
		if err != nil {
			t.Fatalf("NewAwarenessWithClientID64(%d): %v", id, err)
		}
		if a.ClientID64() != id || a.ClientID() != uint64(id) {
			t.Fatalf("NewAwarenessWithClientID64(%d): ClientID64 = %d, ClientID = %d", id, a.ClientID64(), a.ClientID())
		}
		a.SetLocalState([]byte(`{"name":"m"}`))
		peer := ygo.NewAwareness(1)
		if _, err := peer.Apply(a.EncodeAll(), nil); err != nil {
			t.Fatal(err)
		}
		if _, ok := peer.States()[uint64(id)]; !ok {
			t.Fatalf("NewAwarenessWithClientID64(%d): a peer does not see the state under that ID (%v)", id, peer.States())
		}
	}
	for _, id := range []int64{-1, int64(ygo.MaxClientID) + 1, math.MaxInt64, math.MinInt64} {
		a, err := gomobile.NewAwarenessWithClientID64(id)
		if err == nil || a != nil {
			t.Errorf("NewAwarenessWithClientID64(%d) = %v, %v; want an error and no Awareness", id, a, err)
			continue
		}
		if !strings.Contains(err.Error(), strconv.FormatInt(id, 10)) {
			t.Errorf("error %q does not name the ID %d", err, id)
		}
	}
}

// A connected client whose document has an ID above 2^63-1 (Go-only
// constructor) gives -1 too, as before Connect.
func TestClientID64_ConnectedClientOverflow(t *testing.T) {
	url := startServer(t)
	c := gomobile.NewClient(url, "room", gomobile.NewDocWithClientID(1<<63))
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if c.ClientID() != 1<<63 {
		t.Fatalf("connected: ClientID = %d, want 2^63", c.ClientID())
	}
	if got := c.ClientID64(); got != -1 {
		t.Fatalf("connected: ClientID64 = %d, want -1", got)
	}
}

// Client.ClientID64 is the key of the client's own presence entry: it
// keeps the ID the presence was made with after the document takes a new
// one, and follows the document's current ID after a reconnect.
func TestClientID64_ClientIsThePresenceKey(t *testing.T) {
	url := startServer(t)
	da, err := gomobile.NewDocWithClientID64(71)
	if err != nil {
		t.Fatal(err)
	}
	ca := gomobile.NewClient(url, "room", da)
	if got := ca.ClientID64(); got != 71 {
		t.Fatalf("before Connect: ClientID64 = %d, want the document's 71", got)
	}
	if err := ca.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ca.Close() })
	waitFor(t, "a synced", ca.Synced)
	ca.SetAwarenessState([]byte(`{"name":"a"}`))
	waitFor(t, "own presence", func() bool {
		return strings.Contains(string(ca.PresenceStates()), `"`+strconv.FormatInt(ca.ClientID64(), 10)+`":`)
	})

	other, err := gomobile.NewDocWithClientID64(71)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Text("note").InsertAt(0, "x"); err != nil {
		t.Fatal(err)
	}
	if err := da.ApplyUpdate(other.EncodeStateAsUpdate()); err != nil {
		t.Fatal(err)
	}
	if da.ClientID64() == 71 {
		t.Fatal("the document kept ID 71 after an update written under it")
	}
	if got := ca.ClientID64(); got != 71 {
		t.Fatalf("connected: ClientID64 = %d, want the presence key 71 (document now %d)", got, da.ClientID64())
	}

	if err := ca.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ca.Connect(); err != nil {
		t.Fatal(err)
	}
	if got, want := ca.ClientID64(), da.ClientID64(); got != want || got == 71 {
		t.Fatalf("after reconnect: ClientID64 = %d, want the document's current %d", got, want)
	}
}

type updateCount struct {
	mu sync.Mutex
	n  int
}

func (u *updateCount) OnUpdate([]byte, string) {
	u.mu.Lock()
	u.n++
	u.mu.Unlock()
}

func (u *updateCount) get() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.n
}
