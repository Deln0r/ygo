package server_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
	"github.com/Deln0r/ygo/internal/memstore"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/internal/types"
	"github.com/Deln0r/ygo/persist"
	"github.com/Deln0r/ygo/server"
	"github.com/Deln0r/ygo/server/backplane"
)

// A server sends on what an update changed in its document, not the bytes
// it received: nothing for an update the document held, the changed part of
// one it held in part, the bytes as given when all of them were new or part
// of them waits. These tests check every place an update goes: the
// document's connections, the Store, the Backplane, OnChange, OnChangeFrom
// and the HTTP ETag.

// tap reads everything a client receives and keeps the document updates
// broadcast to it. barrier waits until the server has handled every frame
// the client sent before and the client has read every broadcast queued to
// it before: the SyncStep2 answer to a SyncStep1 is made by the server's
// read loop for this client after its earlier frames, and is queued behind
// the broadcasts.
type tap struct {
	c     *wsClient
	mu    sync.Mutex
	got   [][]byte
	step2 chan struct{}
}

func newTap(c *wsClient) *tap {
	p := &tap{c: c, step2: make(chan struct{}, 64)}
	go func() {
		for {
			_, raw, err := c.conn.Read(c.ctx)
			if err != nil {
				return
			}
			f, _, err := syncpkg.DecodeEnvelope(raw)
			if err != nil || f.Type != syncpkg.MessageSync {
				continue
			}
			switch f.SyncSub {
			case syncpkg.SyncStep2:
				p.step2 <- struct{}{}
			case syncpkg.SyncUpdate:
				p.mu.Lock()
				p.got = append(p.got, append([]byte(nil), f.Payload...))
				p.mu.Unlock()
			}
		}
	}()
	return p
}

func (p *tap) barrier(t *testing.T) {
	t.Helper()
	p.c.write(t, emptyStep1())
	select {
	case <-p.step2:
	case <-time.After(10 * time.Second):
		t.Fatal("barrier: no SyncStep2 reply")
	}
}

// take returns the updates broadcast since the last take.
func (p *tap) take() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	got := p.got
	p.got = nil
	return got
}

// pubBackplane records what the server publishes and delivers what a test
// gives it.
type pubBackplane struct {
	mu       sync.Mutex
	docs     [][]byte // document updates published, without the kind byte
	handlers map[string]func([]byte)
}

func (b *pubBackplane) Publish(_ context.Context, _ string, msg []byte) error {
	if len(msg) > 0 && msg[0] == 0 {
		b.mu.Lock()
		b.docs = append(b.docs, append([]byte(nil), msg[1:]...))
		b.mu.Unlock()
	}
	return nil
}

func (b *pubBackplane) Subscribe(name string, h func([]byte)) (func(), error) {
	b.mu.Lock()
	if b.handlers == nil {
		b.handlers = map[string]func([]byte){}
	}
	b.handlers[name] = h
	b.mu.Unlock()
	return func() {}, nil
}

func (*pubBackplane) Close() error { return nil }

// deliver hands the document a foreign update, as another instance's
// publish arrives.
func (b *pubBackplane) deliver(name string, update []byte) {
	b.mu.Lock()
	h := b.handlers[name]
	b.mu.Unlock()
	h(append([]byte{0}, update...))
}

// places is every place an update goes besides the connections.
type places struct {
	store *failStore
	bp    *pubBackplane
	mu    sync.Mutex
	on    [][]byte
	from  []server.Change
	rows  int // Store rows already taken
}

func newPlaces() *places { return &places{store: newFailStore(), bp: &pubBackplane{}} }

func (p *places) options() server.Options {
	return server.Options{
		Store:         p.store,
		Backplane:     p.bp,
		OnHTTPRequest: openHTTP,
		OnChange: func(_ string, u []byte) {
			p.mu.Lock()
			p.on = append(p.on, append([]byte(nil), u...))
			p.mu.Unlock()
		},
		OnChangeFrom: func(c server.Change) {
			c.Update = append([]byte(nil), c.Update...)
			p.mu.Lock()
			p.from = append(p.from, c)
			p.mu.Unlock()
		},
	}
}

// taken is what each place got since the last take.
type taken struct {
	rows, pubs, on [][]byte
	from           []server.Change
}

func (p *places) take(t *testing.T, name string) taken {
	t.Helper()
	rows, err := p.store.GetUpdates(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bp.mu.Lock()
	defer p.bp.mu.Unlock()
	out := taken{rows: rows[p.rows:], pubs: p.bp.docs, on: p.on, from: p.from}
	p.rows, p.bp.docs, p.on, p.from = len(rows), nil, nil, nil
	return out
}

func sameUpdates(got, want [][]byte) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			return false
		}
	}
	return true
}

func hexes(us [][]byte) []string {
	out := make([]string, len(us))
	for i, u := range us {
		out[i] = hex.EncodeToString(u)
	}
	return out
}

// wantEverywhere checks that the connections (through the watcher's tap)
// and every other place got exactly want, in order, since the last check.
func wantEverywhere(t *testing.T, what string, watch *tap, p *places, name string, want ...[]byte) taken {
	t.Helper()
	return wantPlaces(t, what, watch, p, name, want, want)
}

// wantPlaces is wantEverywhere with the Store's rows given apart: a write
// made on the server's side is stored as received.
func wantPlaces(t *testing.T, what string, watch *tap, p *places, name string, rows, want [][]byte) taken {
	t.Helper()
	watch.barrier(t)
	got := p.take(t, name)
	var from [][]byte
	for _, c := range got.from {
		from = append(from, c.Update)
	}
	for place, us := range map[string][][]byte{
		"connections": watch.take(), "Backplane": got.pubs, "OnChange": got.on, "OnChangeFrom": from,
	} {
		if !sameUpdates(us, want) {
			t.Fatalf("%s: %s got %v, want %v", what, place, hexes(us), hexes(want))
		}
	}
	if !sameUpdates(got.rows, rows) {
		t.Fatalf("%s: Store got %v, want %v", what, hexes(got.rows), hexes(rows))
	}
	return got
}

// etagOf is the document's HTTP sync ETag.
func etagOf(t *testing.T, syncURL, name string) string {
	t.Helper()
	r := httpDo(t, "GET", syncURL+name, nil, nil)
	if r.status != http.StatusOK {
		t.Fatalf("GET %d", r.status)
	}
	return r.header.Get("ETag")
}

// serverState is the server's copy of the document as one update, the
// pending buffer included.
func serverState(t *testing.T, s *server.Server, name string) []byte {
	t.Helper()
	d, err := s.OpenDocument(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	state, err := d.State()
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// replayState is the state of a document that applied updates in order.
func replayState(t *testing.T, updates [][]byte) []byte {
	t.Helper()
	d := doc.NewDoc()
	for _, u := range updates {
		if err := encoding.ApplyUpdate(d, u); err != nil {
			t.Fatal(err)
		}
	}
	return encoding.EncodeStateAsUpdateWithPending(d)
}

// storeState is the state a reload from the Store gives.
func storeState(t *testing.T, st interface {
	GetUpdates(context.Context, string) ([][]byte, error)
}, name string) []byte {
	t.Helper()
	rows, err := st.GetUpdates(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return replayState(t, rows)
}

// writerEdits makes n transactions on a client's "items" array and returns
// each one's update, as Doc.OnUpdate reports it, and the client's document.
func writerEdits(clientID uint64, n int) (*doc.Doc, [][]byte) {
	d := doc.NewDocWithOptions(doc.Options{ClientID: clientID})
	var out [][]byte
	d.OnUpdate(func(u []byte, _ any) { out = append(out, append([]byte(nil), u...)) })
	arr := types.NewArray(d.Branch("items"))
	for i := 0; i < n; i++ {
		txn := d.WriteTxn()
		arr.Push(txn, fmt.Sprintf("%d-%d", clientID, i))
		txn.Commit()
	}
	return d, out
}

// relayRig is a server with every place recorded, a sender and a watcher on
// one document.
type relayRig struct {
	p       *places
	syncURL string
	s       *server.Server
	send    *wsClient
	sent    *tap
	watch   *tap
}

func newRelayRig(t *testing.T) *relayRig {
	t.Helper()
	p := newPlaces()
	wsURL, syncURL, s := startHTTPServer(t, p.options())
	send, watcher := dialClient(t, wsURL, "doc", 71), dialClient(t, wsURL, "doc", 72)
	t.Cleanup(func() { send.close(); watcher.close() })
	r := &relayRig{p: p, syncURL: syncURL, s: s, send: send, sent: newTap(send), watch: newTap(watcher)}
	r.sent.barrier(t)
	r.watch.barrier(t)
	return r
}

// want sends nothing; it waits for the sender's frames to be handled and
// checks every place.
func (r *relayRig) want(t *testing.T, what string, want ...[]byte) taken {
	t.Helper()
	return r.wantStored(t, what, want, want...)
}

// wantStored is want with the Store's rows given apart.
func (r *relayRig) wantStored(t *testing.T, what string, rows [][]byte, want ...[]byte) taken {
	t.Helper()
	r.sent.barrier(t)
	if got := r.sent.take(); !sameUpdates(got, want) {
		t.Fatalf("%s: the sender got back %v, want %v", what, hexes(got), hexes(want))
	}
	return wantPlaces(t, what, r.watch, r.p, "doc", rows, want)
}

// TestRelay_HeldUpdateGoesNowhere: an update the document already holds is
// not queued to any connection, stored, published or reported, and the
// ETag stays: the same update again, the empty SyncStep2 of a connecting
// client, a SyncStep2 carrying the whole state. An update the document
// holds in part goes on as the part it did not hold.
func TestRelay_HeldUpdateGoesNowhere(t *testing.T) {
	r := newRelayRig(t)
	src, ups := writerEdits(1, 2)

	r.send.write(t, syncpkg.EncodeSyncUpdate(ups[0]))
	r.want(t, "a new update", ups[0])
	tag := etagOf(t, r.syncURL, "doc")

	r.send.write(t, syncpkg.EncodeSyncUpdate(ups[0]))
	r.send.write(t, syncpkg.EncodeSyncStep2([]byte{0, 0}))
	r.send.write(t, syncpkg.EncodeSyncStep2(replayState(t, ups[:1])))
	r.want(t, "updates the document holds")
	if got := etagOf(t, r.syncURL, "doc"); got != tag {
		t.Fatalf("ETag moved from %s to %s for updates that changed nothing", tag, got)
	}

	whole := encoding.EncodeStateAsUpdate(src)
	if bytes.Equal(whole, ups[1]) {
		t.Fatal("the whole state is the second update: nothing known in it")
	}
	r.send.write(t, syncpkg.EncodeSyncStep2(whole))
	got := r.want(t, "an update held in part", ups[1])
	if c := got.from[0]; c.Source != server.SourceConnection || c.ConnID == "" {
		t.Fatalf("the change's sender: %+v", c)
	}
	if got := etagOf(t, r.syncURL, "doc"); got == tag {
		t.Fatal("ETag did not move for an update that changed the document")
	}
}

// TestRelay_Hocuspocus: a Hocuspocus client's update that changed nothing
// still gets its SyncStatus 1 and goes nowhere else, not even back to it.
func TestRelay_Hocuspocus(t *testing.T) {
	p := newPlaces()
	wsURL, _, _ := startHTTPServer(t, p.options())
	x := hpDial(t, wsURL)
	x.auth(t, "doc", "", syncpkg.ScopeReadWrite)
	w := dialClient(t, wsURL, "doc", 72)
	defer w.close()
	watch := newTap(w)
	watch.barrier(t)

	_, ups := writerEdits(1, 1)
	x.send(t, "doc", syncpkg.EncodeSyncUpdate(ups[0]))
	x.send(t, "doc", syncpkg.EncodeSyncUpdate(ups[0]))
	x.send(t, "doc", syncpkg.EncodeSyncStep2([]byte{0, 0}))
	x.send(t, "doc", syncpkg.EncodeSyncStep1([]byte{0}))
	// In order: the first update's status and its broadcast, a status for
	// each of the two that changed nothing, then the answer to the step 1.
	var got []string
	for len(got) < 6 {
		_, f := x.read(t)
		switch {
		case f.Type == syncpkg.MessageSyncStatus:
			got = append(got, fmt.Sprintf("status %d", f.Payload[0]))
		case f.Type == syncpkg.MessageSync && f.SyncSub == syncpkg.SyncUpdate:
			got = append(got, "update "+hex.EncodeToString(f.Payload))
		case f.Type == syncpkg.MessageSync:
			got = append(got, fmt.Sprintf("sync %d", f.SyncSub))
		}
	}
	want := []string{"status 1", "update " + hex.EncodeToString(ups[0]), "status 1", "status 1", "sync 0", "sync 1"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("the sender got %v, want %v", got, want)
	}
	wantEverywhere(t, "a Hocuspocus update sent twice", watch, p, "doc", ups[0])
}

// TestRelay_ParkedThenReleased: an update that waits for content the
// server lacks goes on as given everywhere, so the Store and the other
// instances hold it too; the update that brings what it waited for goes on
// as the transaction's update, which holds both. A document fed only what
// the connections got equals the server's, and so does a reload from the
// Store.
func TestRelay_ParkedThenReleased(t *testing.T) {
	r := newRelayRig(t)
	src, ups := writerEdits(1, 2)

	r.send.write(t, syncpkg.EncodeSyncUpdate(ups[1]))
	r.want(t, "a parked update", ups[1])
	if got := stateItems(t, serverState(t, r.s, "doc")); len(got) != 0 {
		t.Fatalf("the parked update integrated: %v", got)
	}

	r.send.write(t, syncpkg.EncodeSyncUpdate(ups[0]))
	r.sent.barrier(t)
	echoed := r.sent.take()
	if len(echoed) != 1 || bytes.Equal(echoed[0], ups[0]) {
		t.Fatalf("the releasing update went on as %v, want one update holding both", hexes(echoed))
	}
	wantEverywhere(t, "the releasing update", r.watch, r.p, "doc", echoed[0])

	want := serverState(t, r.s, "doc")
	if !bytes.Equal(want, encoding.EncodeStateAsUpdate(src)) {
		t.Fatal("the server does not hold both edits")
	}
	if got := replayState(t, [][]byte{ups[1], echoed[0]}); !bytes.Equal(got, want) {
		t.Fatal("a peer fed the connections' updates differs from the server")
	}
	if got := replayState(t, [][]byte{echoed[0]}); !bytes.Equal(got, want) {
		t.Fatal("the releasing update does not hold the released content")
	}
	if got := storeState(t, r.p.store, "doc"); !bytes.Equal(got, want) {
		t.Fatal("a reload from the Store differs from the server")
	}
}

// boldTwice returns the start of a document with a text under a map key
// and the updates of two clients that bolded the same characters at once.
// A document that applies both runs a format cleanup (it knows a nested
// text as a text): a transaction of its own that deletes the second
// client's opening marker.
func boldTwice(t *testing.T) (start, boldA, boldB []byte) {
	t.Helper()
	a := doc.NewDocWithOptions(doc.Options{ClientID: 3141592653})
	b := doc.NewDocWithOptions(doc.Options{ClientID: 271828182})
	ma := types.NewMap(a.Branch("m"))
	txn := a.WriteTxn()
	ta := ma.SetText(txn, "t")
	_ = ta.Insert(txn, 0, "xy")
	txn.Commit()
	start = encoding.EncodeStateAsUpdate(a)
	if err := encoding.ApplyUpdate(b, start); err != nil {
		t.Fatal(err)
	}
	tb, _ := types.NewMap(b.Branch("m")).Get("t").(*types.Text)
	if tb == nil {
		t.Fatal("no nested text")
	}
	off := a.OnUpdate(func(u []byte, _ any) { boldA = append([]byte(nil), u...) })
	txn = a.WriteTxn()
	_ = ta.Format(txn, 0, 2, types.Attrs{"bold": true})
	txn.Commit()
	off()
	off = b.OnUpdate(func(u []byte, _ any) { boldB = append([]byte(nil), u...) })
	txn = b.WriteTxn()
	_ = tb.Format(txn, 0, 2, types.Attrs{"bold": true})
	txn.Commit()
	off()
	return start, boldA, boldB
}

// formatCleanup is the update of the cleanup boldTwice's second update
// causes (yjs 13.6.33): delete 271828182:0.
const formatCleanup = "0001d689cf8101010001"

// TestRelay_FormatCleanupGoesOn: the format cleanup that follows an
// applied update changes the server's document in a transaction of its
// own. Its update goes everywhere an update goes, reported as the
// server's own change, so the author, the Store and the other instances
// get the deletion; a receiver's own cleanup update, which the document
// then holds, goes nowhere.
func TestRelay_FormatCleanupGoesOn(t *testing.T) {
	r := newRelayRig(t)
	start, boldA, boldB := boldTwice(t)
	cleanup, _ := hex.DecodeString(formatCleanup)

	r.send.write(t, syncpkg.EncodeSyncUpdate(start))
	r.send.write(t, syncpkg.EncodeSyncUpdate(boldA))
	r.want(t, "the start and the first bold", start, boldA)

	r.send.write(t, syncpkg.EncodeSyncUpdate(boldB))
	got := r.want(t, "the second bold", boldB, cleanup)
	if c := got.from[0]; c.Source != server.SourceConnection || c.ConnID == "" {
		t.Fatalf("the update's sender: %+v", c)
	}
	if c := got.from[1]; c.Source != server.SourceServer || c.ConnID != "" || c.SocketID != "" || c.Request != nil || c.Context != nil || c.Origin != nil {
		t.Fatalf("the cleanup's sender: %+v, want the server and nothing of the connection", c)
	}

	r.send.write(t, syncpkg.EncodeSyncUpdate(cleanup))
	r.want(t, "a receiver's own cleanup")

	want := serverState(t, r.s, "doc")
	if got := storeState(t, r.p.store, "doc"); !bytes.Equal(got, want) {
		t.Fatal("a reload from the Store differs from the server: the cleanup was not stored")
	}
	if got := replayState(t, [][]byte{start, boldA, boldB, cleanup}); !bytes.Equal(got, want) {
		t.Fatal("the server's document is not start, both bolds and the cleanup")
	}
}

// TestRelay_LastingCutGoesOnAsGiven: a block the document has still cuts
// at its references, and a cut through a surrogate pair turns the pair
// into two U+FFFD for good (yjs 13.6.33, testdata/undo-wire-fixtures.json,
// "surrogates: a known block whose origin is the high surrogate"). No
// update event tells of it, so the bytes go on as given and the peers and
// the Store make the same cut; sent again, they change nothing.
func TestRelay_LastingCutGoesOnAsGiven(t *testing.T) {
	r := newRelayRig(t)
	state, _ := hex.DecodeString("01010100040101720661f09f98806200") // "a😀b", one item
	known, _ := hex.DecodeString("01010103840101016200")             // its last unit again, origin inside the pair

	r.send.write(t, syncpkg.EncodeSyncUpdate(state))
	r.want(t, "the text", state)
	r.send.write(t, syncpkg.EncodeSyncUpdate(known))
	r.want(t, "a known block that cuts the pair", known)

	want := serverState(t, r.s, "doc")
	if got := hex.EncodeToString(want); got != "01010100040101720861efbfbdefbfbd6200" {
		t.Fatalf("server state %s: the pair was not cut", got)
	}
	if got := storeState(t, r.p.store, "doc"); !bytes.Equal(got, want) {
		t.Fatal("a reload from the Store kept the pair")
	}
	r.send.write(t, syncpkg.EncodeSyncUpdate(known))
	r.want(t, "the same block again")
}

// TestRelay_ServerWritesAndHTTP: Document.ApplyUpdate and an HTTP sync
// POST send on what the update changed, as a connection's update is:
// nothing for one the document holds (the ETag stays), the new part of one
// it holds in part, with the write's own sender. Their callers are told
// whether the write was stored, so the Store is given the bytes as
// received each time: the store of the write that first brought them may
// still be running, or have failed, here or on another instance.
func TestRelay_ServerWritesAndHTTP(t *testing.T) {
	r := newRelayRig(t)
	ctx := context.Background()
	src, ups := writerEdits(1, 3)

	if err := r.s.ApplyUpdate(ctx, "doc", ups[0]); err != nil {
		t.Fatal(err)
	}
	got := r.want(t, "ApplyUpdate, new", ups[0])
	if c := got.from[0]; c.Source != server.SourceServer || c.Origin == nil {
		t.Fatalf("the write's sender: %+v", c)
	}
	tag := etagOf(t, r.syncURL, "doc")
	if err := r.s.ApplyUpdate(ctx, "doc", ups[0]); err != nil {
		t.Fatal(err)
	}
	r.wantStored(t, "ApplyUpdate, held", ups[:1])

	if res := httpDo(t, "POST", r.syncURL+"doc", ups[0], nil); res.status != http.StatusNoContent || res.header.Get("ETag") != tag {
		t.Fatalf("POST of a held update: %d, ETag %s (was %s)", res.status, res.header.Get("ETag"), tag)
	}
	r.wantStored(t, "POST, held", ups[:1])

	two := replayState(t, ups[:2])
	res := httpDo(t, "POST", r.syncURL+"doc", two, nil)
	if res.status != http.StatusNoContent || res.header.Get("ETag") == tag {
		t.Fatalf("POST of a partly held update: %d, ETag %s (was %s)", res.status, res.header.Get("ETag"), tag)
	}
	got = r.wantStored(t, "POST, held in part", [][]byte{two}, ups[1])
	if c := got.from[0]; c.Source != server.SourceHTTP || c.Request == nil {
		t.Fatalf("the POST's sender: %+v", c)
	}

	whole := encoding.EncodeStateAsUpdate(src)
	if err := r.s.ApplyUpdate(ctx, "doc", whole); err != nil {
		t.Fatal(err)
	}
	r.wantStored(t, "ApplyUpdate, held in part", [][]byte{whole}, ups[2])
	if got, want := storeState(t, r.p.store, "doc"), serverState(t, r.s, "doc"); !bytes.Equal(got, want) {
		t.Fatal("a reload from the Store differs from the server")
	}
}

// pickyStore refuses, holds back or panics on the updates a test names.
type pickyStore struct {
	*memstore.Store
	mu      sync.Mutex
	refuse  func([]byte) bool
	panicOn func([]byte) bool
	hold    func([]byte) bool
	entered chan struct{} // receives when a held update arrives
	release chan struct{} // closed to let held updates go
	calls   [][]byte
}

func newPickyStore() *pickyStore {
	return &pickyStore{Store: memstore.New(), entered: make(chan struct{}, 16), release: make(chan struct{})}
}

func (p *pickyStore) set(refuse func([]byte) bool) {
	p.mu.Lock()
	p.refuse = refuse
	p.mu.Unlock()
}

func (p *pickyStore) StoreUpdate(ctx context.Context, name string, u []byte) error {
	p.mu.Lock()
	p.calls = append(p.calls, append([]byte(nil), u...))
	refuse, panicOn, hold := p.refuse, p.panicOn, p.hold
	p.mu.Unlock()
	if hold != nil && hold(u) {
		p.entered <- struct{}{}
		<-p.release
		p.mu.Lock()
		refuse = p.refuse
		p.mu.Unlock()
	}
	if panicOn != nil && panicOn(u) {
		panic("Store panic")
	}
	if refuse != nil && refuse(u) {
		return errors.New("disk full")
	}
	return p.Store.StoreUpdate(ctx, name, u)
}

func always([]byte) bool { return true }

// TestRelay_StoreBehind: once the Store refused an update, it lacks
// something the document holds, and the same update sent again changes
// nothing in the document. The next server write then stores the whole
// document, besides its own bytes, and returns those stores' answer: the
// retry of a write that returned ErrNotStored fails again while the Store
// does, and succeeds only with the Store whole. Nothing but the Store gets
// the repeats.
func TestRelay_StoreBehind(t *testing.T) {
	r := newRelayRig(t)
	ctx := context.Background()
	_, ups := writerEdits(1, 2)
	st := r.p.store

	st.failUpdate.Store(true)
	if err := r.s.ApplyUpdate(ctx, "doc", ups[0]); !errors.Is(err, server.ErrNotStored) {
		t.Fatalf("ApplyUpdate with a failing Store: %v", err)
	}
	if err := r.s.ApplyUpdate(ctx, "doc", ups[0]); !errors.Is(err, server.ErrNotStored) {
		t.Fatalf("the retry with the Store still failing: %v, want ErrNotStored again", err)
	}
	st.failUpdate.Store(false)
	if err := r.s.ApplyUpdate(ctx, "doc", ups[0]); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	r.sent.barrier(t)
	r.watch.barrier(t)
	got := r.p.take(t, "doc")
	want := serverState(t, r.s, "doc")
	if !sameUpdates(got.rows, [][]byte{ups[0], want}) {
		t.Fatalf("the Store holds %v after the retry, want the update as received and the whole document", hexes(got.rows))
	}
	if n := len(r.watch.take()); n != 1 || len(got.on) != 1 || len(got.pubs) != 1 {
		t.Fatalf("connections %d, OnChange %d, Backplane %d: the retries went on", n, len(got.on), len(got.pubs))
	}
	r.sent.take()
	// No longer behind: a held write is stored as received, not whole.
	if err := r.s.ApplyUpdate(ctx, "doc", ups[0]); err != nil {
		t.Fatal(err)
	}
	r.wantStored(t, "a held write once the Store is whole", ups[:1])

	// HTTP: 500, then the same POST again is stored.
	st.failUpdate.Store(true)
	if res := httpDo(t, "POST", r.syncURL+"doc", ups[1], nil); res.status != http.StatusInternalServerError {
		t.Fatalf("POST with a failing Store: %d", res.status)
	}
	st.failUpdate.Store(false)
	if res := httpDo(t, "POST", r.syncURL+"doc", ups[1], nil); res.status != http.StatusNoContent {
		t.Fatalf("the POST again: %d", res.status)
	}
	want = serverState(t, r.s, "doc")
	if got := storeState(t, st, "doc"); !bytes.Equal(got, want) {
		t.Fatal("a reload from the Store differs from the server after the POST again")
	}
}

// TestRelay_StoreBehindConnections: an update of a connection that the
// Store refused is not sent again by anyone: the server holds it, so a
// reconnecting client's SyncStep2 leaves it out. The next update of the
// document stores the whole document besides itself, at most once a
// second while the Store keeps failing.
func TestRelay_StoreBehindConnections(t *testing.T) {
	p := newPlaces()
	wsURL, _, s := startHTTPServer(t, p.options())
	var now atomic.Int64
	now.Store(1)
	server.SetLogClock(s, now.Load)
	c := dialClient(t, wsURL, "doc", 71)
	defer c.close()
	sent := newTap(c)
	sent.barrier(t)
	_, ups := writerEdits(1, 5)
	st := p.store
	rows := func() [][]byte {
		t.Helper()
		sent.barrier(t)
		return p.take(t, "doc").rows
	}

	st.failUpdate.Store(true)
	c.write(t, syncpkg.EncodeSyncUpdate(ups[0])) // refused: behind
	c.write(t, syncpkg.EncodeSyncUpdate(ups[1])) // itself and the whole document, refused
	c.write(t, syncpkg.EncodeSyncUpdate(ups[2])) // within the second: itself, refused
	if got := rows(); len(got) != 0 {
		t.Fatalf("stored with a failing Store: %v", hexes(got))
	}
	st.failUpdate.Store(false)
	c.write(t, syncpkg.EncodeSyncUpdate(ups[3])) // within the second: itself
	if got := rows(); !sameUpdates(got, ups[3:4]) {
		t.Fatalf("within a second of the last try the Store got %v, want the update itself", hexes(got))
	}
	now.Add(int64(time.Second))
	c.write(t, syncpkg.EncodeSyncUpdate(ups[4]))
	got := rows()
	want := serverState(t, s, "doc")
	if !sameUpdates(got, [][]byte{want, ups[4]}) {
		t.Fatalf("a second later the Store got %v, want the whole document and the update", hexes(got))
	}
	if got := storeState(t, st, "doc"); !bytes.Equal(got, want) {
		t.Fatal("a reload from the Store differs from the server")
	}
	// Whole again: updates are stored as themselves.
	_, more := writerEdits(2, 1)
	now.Add(int64(time.Second))
	c.write(t, syncpkg.EncodeSyncUpdate(more[0]))
	if got := rows(); !sameUpdates(got, more) {
		t.Fatalf("once whole the Store got %v, want the update itself", hexes(got))
	}
}

// TestRelay_DerivedUpdateRefused: the Store takes the bytes of an update
// and refuses the update the server derived from it (the transaction's
// update holding released content; a format cleanup). No one can send
// that again. The copy is behind, so the next server write stores the
// whole document, and the write that returned ErrNotStored succeeds on
// its retry with the Store whole.
func TestRelay_DerivedUpdateRefused(t *testing.T) {
	st := newPickyStore()
	_, s := startTestServer(t, server.Options{Store: st})
	ctx := context.Background()
	d, err := s.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	_, ups := writerEdits(1, 2)
	whole := func() bool {
		return bytes.Equal(storeState(t, st, "doc"), serverState(t, s, "doc"))
	}

	if err := d.ApplyUpdate(ctx, ups[1]); err != nil { // parked, stored as given
		t.Fatal(err)
	}
	// What it waited for: all of it new, so it goes on as given; the
	// released content goes on in the transaction's update, refused.
	st.set(func(u []byte) bool { return !bytes.Equal(u, ups[0]) })
	if err := d.ApplyUpdate(ctx, ups[0]); !errors.Is(err, server.ErrNotStored) {
		t.Fatalf("ApplyUpdate whose derived update the Store refused: %v", err)
	}
	st.set(nil)
	if err := d.ApplyUpdate(ctx, ups[0]); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	if !whole() {
		t.Fatal("a reload from the Store differs from the server after a retry that returned nil")
	}

	// A format cleanup the Store refuses.
	start, boldA, boldB := boldTwice(t)
	cleanup, _ := hex.DecodeString(formatCleanup)
	for _, u := range [][]byte{start, boldA} {
		if err := d.ApplyUpdate(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	st.set(func(u []byte) bool { return bytes.Equal(u, cleanup) })
	if err := d.ApplyUpdate(ctx, boldB); !errors.Is(err, server.ErrNotStored) {
		t.Fatalf("ApplyUpdate whose cleanup the Store refused: %v", err)
	}
	st.set(nil)
	// A replay runs the cleanup again by itself, so the rows are what
	// tells: the retry stores the whole document, deletion included.
	if err := d.ApplyUpdate(ctx, boldB); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	rows, _ := st.GetUpdates(ctx, "doc")
	if last := rows[len(rows)-1]; !bytes.Equal(last, serverState(t, s, "doc")) {
		t.Fatalf("the retry stored %x last, want the whole document", last)
	}
	if !whole() {
		t.Fatal("a reload from the Store differs from the server after a retry that returned nil")
	}
}

// TestRelay_ConcurrentDuplicateWrite: two callers apply the same update at
// once. The second finds the document holding it while the first's store
// is still running; it is told its write was stored, so it stores the
// bytes itself and does not answer for the first's store, which then
// fails.
func TestRelay_ConcurrentDuplicateWrite(t *testing.T) {
	st := newPickyStore()
	_, s := startTestServer(t, server.Options{Store: st})
	ctx := context.Background()
	d, err := s.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	_, ups := writerEdits(1, 1)
	first := true
	st.hold = func([]byte) bool { // the first store only
		if first {
			first = false
			return true
		}
		return false
	}
	firstErr := make(chan error, 1)
	go func() { firstErr <- d.ApplyUpdate(ctx, ups[0]) }()
	<-st.entered // applied, its store held
	if err := d.ApplyUpdate(ctx, ups[0]); err != nil {
		t.Fatalf("the second write: %v", err)
	}
	st.set(always) // the first store fails
	close(st.release)
	if err := <-firstErr; !errors.Is(err, server.ErrNotStored) {
		t.Fatalf("the first write: %v, want ErrNotStored", err)
	}
	if got, want := storeState(t, st, "doc"), serverState(t, s, "doc"); !bytes.Equal(got, want) {
		t.Fatal("the second write returned nil and the Store lacks its update")
	}
}

// TestRelay_ExtraStorePanic: a write held in part is stored as received,
// besides what it sends on. If that store panics, what the write changed
// still reaches the connections, with the format cleanup after it, and
// the panic goes on to the caller.
func TestRelay_ExtraStorePanic(t *testing.T) {
	st := newPickyStore()
	wsURL, s := startTestServer(t, server.Options{Store: st})
	ctx := context.Background()
	d, err := s.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	start, boldA, boldB := boldTwice(t)
	cleanup, _ := hex.DecodeString(formatCleanup)
	for _, u := range [][]byte{start, boldA} {
		if err := d.ApplyUpdate(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	w := dialClient(t, wsURL, "doc", 72)
	defer w.close()
	watch := newTap(w)
	watch.barrier(t)
	// The second bold with the first: held in part.
	both, err := ygo.MergeUpdates([][]byte{boldA, boldB})
	if err != nil {
		t.Fatal(err)
	}
	st.panicOn = func(u []byte) bool { return bytes.Equal(u, both) }
	func() {
		defer func() {
			if v := recover(); v != "Store panic" {
				t.Fatalf("recovered %v, want the Store's panic", v)
			}
		}()
		_ = d.ApplyUpdate(ctx, both)
	}()
	watch.barrier(t)
	if got := watch.take(); !sameUpdates(got, [][]byte{boldB, cleanup}) {
		t.Fatalf("connections got %v, want the new bold and the cleanup", hexes(got))
	}
}

// TestRelay_ReleaseNextToParkAfterRefusedStore: the Store refused a parked
// update; a later update releases it and parks content of its own. The
// released content goes on in the transaction's update, after the bytes
// as given, so a reload from the Store holds it.
func TestRelay_ReleaseNextToParkAfterRefusedStore(t *testing.T) {
	p := newPlaces()
	wsURL, _, s := startHTTPServer(t, p.options())
	c := dialClient(t, wsURL, "doc", 71)
	defer c.close()
	sent := newTap(c)
	sent.barrier(t)
	_, one := writerEdits(1, 2)
	_, two := writerEdits(2, 2)

	p.store.failUpdate.Store(true)
	c.write(t, syncpkg.EncodeSyncUpdate(one[1])) // parked, not stored
	sent.barrier(t)
	p.store.failUpdate.Store(false)
	mixed, err := ygo.MergeUpdates([][]byte{one[0], two[1]})
	if err != nil {
		t.Fatal(err)
	}
	c.write(t, syncpkg.EncodeSyncUpdate(mixed))
	sent.barrier(t)
	got := sent.take()
	if len(got) != 3 || !bytes.Equal(got[1], mixed) || bytes.Equal(got[2], mixed) {
		t.Fatalf("went on: %v, want the parked update, then the mixed one as given and the transaction's update", hexes(got))
	}
	want := serverState(t, s, "doc")
	if got := storeState(t, p.store, "doc"); !bytes.Equal(got, want) {
		t.Fatal("a reload from the Store differs from the server: the released content was not stored")
	}
}

// TestRelay_ReleaseAfterRefusedStore: the Store refused a parked update,
// and the update it waited for then arrives, all of it new. The Store is
// behind, so it is given those bytes as given, and the transaction's
// update as well, which alone holds the released content.
func TestRelay_ReleaseAfterRefusedStore(t *testing.T) {
	p := newPlaces()
	wsURL, _, s := startHTTPServer(t, p.options())
	c := dialClient(t, wsURL, "doc", 71)
	defer c.close()
	sent := newTap(c)
	sent.barrier(t)
	src, ups := writerEdits(1, 2)

	p.store.failUpdate.Store(true)
	c.write(t, syncpkg.EncodeSyncUpdate(ups[1])) // parked, not stored
	sent.barrier(t)
	p.store.failUpdate.Store(false)
	c.write(t, syncpkg.EncodeSyncUpdate(ups[0]))
	sent.barrier(t)
	want := serverState(t, s, "doc")
	if !bytes.Equal(want, encoding.EncodeStateAsUpdate(src)) {
		t.Fatal("the server does not hold both edits")
	}
	if got := storeState(t, p.store, "doc"); !bytes.Equal(got, want) {
		t.Fatal("a reload from the Store differs from the server: the released content was not stored")
	}
}

// TestRelay_BackplaneDeliveredTwice: a Backplane message this instance
// already applied (an at-least-once backplane delivers again) is not
// queued to its connections a second time; one it holds in part goes on
// as the new part. Neither is stored, published or reported here.
func TestRelay_BackplaneDeliveredTwice(t *testing.T) {
	r := newRelayRig(t)
	src, ups := writerEdits(1, 2)
	tag := etagOf(t, r.syncURL, "doc")

	r.p.bp.deliver("doc", ups[0])
	r.p.bp.deliver("doc", ups[0])
	r.p.bp.deliver("doc", encoding.EncodeStateAsUpdate(src))
	r.sent.barrier(t)
	r.watch.barrier(t)
	if got := r.watch.take(); !sameUpdates(got, ups) {
		t.Fatalf("connections got %v, want each edit once", hexes(got))
	}
	got := r.p.take(t, "doc")
	if len(got.rows)+len(got.pubs)+len(got.on)+len(got.from) != 0 {
		t.Fatalf("a foreign update was stored, published or reported: %+v", got)
	}
	if etagOf(t, r.syncURL, "doc") == tag {
		t.Fatal("ETag did not move")
	}
}

// TestRelay_ClusterParkAndRelease: two instances share a document over
// the Backplane only. One parks an update; the other receives what it
// waited for from its own client. Both end with both edits: the parked
// bytes were published as given, and the releasing instance published the
// transaction's update.
func TestRelay_ClusterParkAndRelease(t *testing.T) {
	hub := backplane.NewMemory()
	t.Cleanup(func() { _ = hub.Close() })
	wsA, sA := startTestServer(t, server.Options{Backplane: hub.Conn()})
	wsB, sB := startTestServer(t, server.Options{Backplane: hub.Conn()})
	a, b := dialClient(t, wsA, "doc", 71), dialClient(t, wsB, "doc", 72)
	defer a.close()
	defer b.close()
	ta, tb := newTap(a), newTap(b)
	ta.barrier(t)
	tb.barrier(t)
	src, ups := writerEdits(1, 2)
	want := encoding.EncodeStateAsUpdate(src)

	a.write(t, syncpkg.EncodeSyncUpdate(ups[1]))
	ta.barrier(t)
	b.write(t, syncpkg.EncodeSyncUpdate(ups[0]))
	tb.barrier(t)
	for name, s := range map[string]*server.Server{"the parking instance": sA, "the releasing instance": sB} {
		waitFor(t, 5*time.Second, func() bool { return bytes.Equal(serverState(t, s, "doc"), want) })
		if got := serverState(t, s, "doc"); !bytes.Equal(got, want) {
			t.Fatalf("%s holds %v", name, stateItems(t, got))
		}
	}
}

// TestRelay_ClusterCleanupOfTheReceiver: a format cleanup runs only in a
// copy that knows the text as a text. Here the instance the client writes
// to never names the root text and runs none; the other instance does. Its
// cleanup is its own change: stored, published back and queued to its
// connections, although the update that caused it came over the
// Backplane. No client echoes anything.
func TestRelay_ClusterCleanupOfTheReceiver(t *testing.T) {
	hub := backplane.NewMemory()
	t.Cleanup(func() { _ = hub.Close() })
	store := memstore.New()
	var mu sync.Mutex
	var reported []server.Change
	wsA, sA := startTestServer(t, server.Options{Backplane: hub.Conn(), Store: store})
	_, sB := startTestServer(t, server.Options{Backplane: hub.Conn(), Store: store, OnChangeFrom: func(c server.Change) {
		c.Update = append([]byte(nil), c.Update...)
		mu.Lock()
		reported = append(reported, c)
		mu.Unlock()
	}})
	ctx := context.Background()
	// The receiver holds the document open and knows "t" as a text.
	dB, err := sB.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	defer dB.Close()
	if _, err := dB.Apply(ctx, func(txn *ygo.TransactionMut) error { ygo.TextIn(txn, "t"); return nil }); err != nil {
		t.Fatal(err)
	}

	// Two clients bolded the same characters of the root text at once.
	x := doc.NewDocWithOptions(doc.Options{ClientID: 3141592653})
	y := doc.NewDocWithOptions(doc.Options{ClientID: 271828182})
	tx, ty := types.NewText(x.Branch("t")), types.NewText(y.Branch("t"))
	txn := x.WriteTxn()
	_ = tx.Insert(txn, 0, "xy")
	txn.Commit()
	start := encoding.EncodeStateAsUpdate(x)
	if err := encoding.ApplyUpdate(y, start); err != nil {
		t.Fatal(err)
	}
	var boldX, boldY []byte
	off := x.OnUpdate(func(u []byte, _ any) { boldX = append([]byte(nil), u...) })
	txn = x.WriteTxn()
	_ = tx.Format(txn, 0, 2, types.Attrs{"bold": true})
	txn.Commit()
	off()
	off = y.OnUpdate(func(u []byte, _ any) { boldY = append([]byte(nil), u...) })
	txn = y.WriteTxn()
	_ = ty.Format(txn, 0, 2, types.Attrs{"bold": true})
	txn.Commit()
	off()
	cleanup, _ := hex.DecodeString(formatCleanup)

	c := dialClient(t, wsA, "doc", 71)
	defer c.close()
	sent := newTap(c)
	sent.barrier(t)
	for _, u := range [][]byte{start, boldX, boldY} {
		c.write(t, syncpkg.EncodeSyncUpdate(u))
	}
	want := replayState(t, [][]byte{start, boldX, boldY, cleanup})
	for name, s := range map[string]*server.Server{"the origin": sA, "the receiver": sB} {
		waitFor(t, 5*time.Second, func() bool { return bytes.Equal(serverState(t, s, "doc"), want) })
		if got := serverState(t, s, "doc"); !bytes.Equal(got, want) {
			t.Fatalf("%s does not hold the cleanup's deletion", name)
		}
	}
	// The origin's client got it, from the receiver through the Backplane.
	sent.barrier(t)
	if got := sent.take(); !sameUpdates(got, [][]byte{start, boldX, boldY, cleanup}) {
		t.Fatalf("the origin's client got %v, want the three updates and the cleanup", hexes(got))
	}
	if got := storeState(t, store, "doc"); !bytes.Equal(got, want) {
		t.Fatal("a reload from the Store lacks the cleanup's deletion")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reported) != 1 || !bytes.Equal(reported[0].Update, cleanup) || reported[0].Source != server.SourceServer || reported[0].Origin != nil {
		t.Fatalf("the receiver reported %+v, want its cleanup alone, as the server's own change", reported)
	}
}

// panicOnce makes OnChange panic on the first update it is given.
type panicOnce struct {
	mu   sync.Mutex
	done bool
	seen [][]byte
}

func (p *panicOnce) onChange(_ string, u []byte) {
	p.mu.Lock()
	first := !p.done
	p.done = true
	p.seen = append(p.seen, append([]byte(nil), u...))
	p.mu.Unlock()
	if first {
		panic("OnChange panic")
	}
}

// TestRelay_PanicDoesNotKeepLaterUpdatesBack: an update that goes on as
// two (the bytes and the format cleanup) and a hook that panics on the
// first: the cleanup still reaches the connections, the Store and the
// hook, and the panic goes on after it, over a connection, an HTTP POST
// and Document.ApplyUpdate.
func TestRelay_PanicDoesNotKeepLaterUpdatesBack(t *testing.T) {
	start, boldA, boldB := boldTwice(t)
	cleanup, _ := hex.DecodeString(formatCleanup)
	for _, path := range []string{"connection", "HTTP", "ApplyUpdate"} {
		t.Run(path, func(t *testing.T) {
			store := memstore.New()
			hook := &panicOnce{done: true}
			wsURL, syncURL, s := startHTTPServer(t, server.Options{Store: store, OnChange: hook.onChange, OnHTTPRequest: openHTTP})
			ctx := context.Background()
			// Held open, so the Store keeps a row per update (a document
			// let go is compacted).
			held, err := s.OpenDocument(ctx, "doc")
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			for _, u := range [][]byte{start, boldA} {
				if err := held.ApplyUpdate(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			w := dialClient(t, wsURL, "doc", 72)
			defer w.close()
			watch := newTap(w)
			watch.barrier(t)
			hook.mu.Lock()
			hook.done, hook.seen = false, nil
			hook.mu.Unlock()

			switch path {
			case "connection":
				c := dialClient(t, wsURL, "doc", 71)
				defer c.close()
				syncClient(t, c)
				c.write(t, syncpkg.EncodeSyncUpdate(boldB))
				for { // the panic tears the connection down
					if _, _, err := c.conn.Read(c.ctx); err != nil {
						break
					}
				}
			case "HTTP":
				req, _ := http.NewRequest("POST", syncURL+"doc", bytes.NewReader(boldB))
				req.Header.Set("Content-Type", "application/octet-stream")
				if resp, err := http.DefaultClient.Do(req); err == nil {
					resp.Body.Close()
					t.Fatalf("POST answered %d, want the panic to cut it", resp.StatusCode)
				}
			case "ApplyUpdate":
				func() {
					defer func() {
						if v := recover(); v != "OnChange panic" {
							t.Fatalf("recovered %v, want the hook's panic", v)
						}
					}()
					_ = held.ApplyUpdate(ctx, boldB)
				}()
			}
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if rows, _ := store.GetUpdates(ctx, "doc"); len(rows) >= 4 {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			watch.barrier(t)
			if got := watch.take(); !sameUpdates(got, [][]byte{boldB, cleanup}) {
				t.Fatalf("connections got %v, want the update and the cleanup", hexes(got))
			}
			rows, _ := store.GetUpdates(ctx, "doc")
			if !sameUpdates(rows, [][]byte{start, boldA, boldB, cleanup}) {
				t.Fatalf("the Store holds %v", hexes(rows))
			}
			hook.mu.Lock()
			defer hook.mu.Unlock()
			if !sameUpdates(hook.seen, [][]byte{boldB, cleanup}) {
				t.Fatalf("OnChange saw %v, want both", hexes(hook.seen))
			}
		})
	}
}

// TestRelay_ConcurrentWritersConverge: connections send their edits at
// once, each also again and as its whole state, so the server holds some
// of what arrives and lacks the rest. Every connection, fed only what the
// server sent on, ends equal to the server, and so does a reload from the
// Store; each got every update that went on, once, and none of the
// repeats. Run with -race.
func TestRelay_ConcurrentWritersConverge(t *testing.T) {
	store := memstore.New()
	wsURL, s := startTestServer(t, server.Options{Store: store})
	const writers, edits = 6, 25
	var wg sync.WaitGroup
	taps := make([]*tap, writers)
	clients := make([]*wsClient, writers)
	for i := range clients {
		clients[i] = dialClient(t, wsURL, "doc", uint64(100+i))
		defer clients[i].close()
		taps[i] = newTap(clients[i])
		taps[i].barrier(t)
	}
	want := doc.NewDoc()
	var wantMu sync.Mutex
	for i, c := range clients {
		wg.Add(1)
		go func(i int, c *wsClient) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(i)))
			src, ups := writerEdits(uint64(1000+i), edits)
			for _, u := range ups {
				frames := [][]byte{syncpkg.EncodeSyncUpdate(u)}
				switch rng.Intn(4) {
				case 0:
					frames = append(frames, syncpkg.EncodeSyncUpdate(u))
				case 1:
					frames = append(frames, syncpkg.EncodeSyncStep2(encoding.EncodeStateAsUpdate(src)))
				}
				for _, f := range frames {
					if err := c.conn.Write(c.ctx, 2, f); err != nil {
						t.Errorf("write: %v", err)
						return
					}
				}
			}
			wantMu.Lock()
			_ = encoding.ApplyUpdate(want, encoding.EncodeStateAsUpdate(src))
			wantMu.Unlock()
		}(i, c)
	}
	wg.Wait()
	// Once every connection's frames are handled, everything is queued;
	// a second round then has each connection read all of it.
	for range 2 {
		for _, p := range taps {
			p.barrier(t)
		}
	}
	state := serverState(t, s, "doc")
	if got := stateItems(t, state); len(got) != writers*edits {
		t.Fatalf("the server holds %d items, want %d", len(got), writers*edits)
	}
	sv := func(state []byte) string {
		d := doc.NewDoc()
		if err := encoding.ApplyUpdate(d, state); err != nil {
			t.Fatal(err)
		}
		r := d.ReadTxn()
		defer r.Close()
		return fmt.Sprint(r.Store().GetStateVector())
	}
	rows, _ := store.GetUpdates(context.Background(), "doc")
	// A whole state can bring several edits in one update, so fewer
	// updates than edits go on, and never one per frame: about a quarter
	// of the edits were sent twice and another quarter with the state.
	if len(rows) == 0 || len(rows) > writers*edits {
		t.Fatalf("the Store holds %d rows for %d edits", len(rows), writers*edits)
	}
	for i, p := range taps {
		got := p.take()
		if len(got) != len(rows) {
			t.Fatalf("connection %d got %d updates, the Store %d: each update that goes on goes to both", i, len(got), len(rows))
		}
		if sv(replayState(t, got)) != sv(state) {
			t.Fatalf("connection %d, fed what the server sent on, differs from the server", i)
		}
	}
	if sv(replayState(t, rows)) != sv(state) {
		t.Fatal("a reload from the Store differs from the server")
	}
}

// heldStore holds back the StoreUpdate of one update until release is
// closed, signalling entered when it arrives.
type heldStore struct {
	*memstore.Store
	hold    []byte
	entered chan struct{}
	release chan struct{}
}

func (h *heldStore) StoreUpdate(ctx context.Context, name string, u []byte) error {
	if bytes.Equal(u, h.hold) {
		close(h.entered)
		<-h.release
	}
	return h.Store.StoreUpdate(ctx, name, u)
}

// TestRelay_StoreOrderWindow: an update is queued to the connections
// before it is stored, so another connection's update that builds on it
// can reach the Store first, now as the transaction's update, which does
// not repeat what it builds on. A Flush in that window answers
// ErrIncompleteLog and keeps the log; once the first update is stored the
// log compacts and a reload equals the server.
func TestRelay_StoreOrderWindow(t *testing.T) {
	src, ups := writerEdits(1, 3)
	st := &heldStore{Store: memstore.New(), hold: ups[0], entered: make(chan struct{}), release: make(chan struct{})}
	wsURL, s := startTestServer(t, server.Options{Store: st})
	a, b := dialClient(t, wsURL, "doc", 71), dialClient(t, wsURL, "doc", 72)
	defer a.close()
	defer b.close()
	drain(a)
	tb := newTap(b)
	tb.barrier(t)
	ctx := context.Background()

	a.write(t, syncpkg.EncodeSyncUpdate(ups[0]))
	<-st.entered // applied and queued, its StoreUpdate held
	// The other connection sends the state twice as it grows: the first
	// update is known each time, so only what is new is stored.
	b.write(t, syncpkg.EncodeSyncStep2(replayState(t, ups[:2])))
	b.write(t, syncpkg.EncodeSyncStep2(encoding.EncodeStateAsUpdate(src)))
	tb.barrier(t)
	rows, _ := st.GetUpdates(ctx, "doc")
	if !sameUpdates(rows, ups[1:]) {
		t.Fatalf("the Store holds %v, want the two later edits alone", hexes(rows))
	}
	if err := s.Flush(ctx, "doc"); !errors.Is(err, persist.ErrIncompleteLog) {
		t.Fatalf("Flush before the first update is stored: %v, want ErrIncompleteLog", err)
	}
	if rows, _ := st.GetUpdates(ctx, "doc"); !sameUpdates(rows, ups[1:]) {
		t.Fatalf("the refused Flush changed the log: %v", hexes(rows))
	}
	close(st.release)
	waitFor(t, 5*time.Second, func() bool {
		rows, _ := st.GetUpdates(ctx, "doc")
		return len(rows) == 3
	})
	if err := s.Flush(ctx, "doc"); err != nil {
		t.Fatalf("Flush once the first update is stored: %v", err)
	}
	if got, want := storeState(t, st, "doc"), serverState(t, s, "doc"); !bytes.Equal(got, want) {
		t.Fatal("a reload from the Store differs from the server")
	}
}

// TestRelay_ApplyFollowUp: Document.Apply sends on the updates of the
// follow-up transactions its commit ran, after its own. Here the
// transaction applies an update as one made elsewhere, so a format
// cleanup follows it.
func TestRelay_ApplyFollowUp(t *testing.T) {
	r := newRelayRig(t)
	ctx := context.Background()
	start, boldA, boldB := boldTwice(t)
	cleanup, _ := hex.DecodeString(formatCleanup)
	for _, u := range [][]byte{start, boldA} {
		if err := r.s.ApplyUpdate(ctx, "doc", u); err != nil {
			t.Fatal(err)
		}
	}
	r.want(t, "the start and the first bold", start, boldA)

	own, err := r.s.Apply(ctx, "doc", func(txn *ygo.TransactionMut) error {
		u, _, err := encoding.DecodeUpdate(boldB)
		if err != nil {
			return err
		}
		txn.Local = false
		return u.Apply(txn)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(own, boldB) {
		t.Fatalf("Apply returned %x, want its transaction's update", own)
	}
	got := r.want(t, "Apply and its follow-up", boldB, cleanup)
	if c := got.from[0]; c.Source != server.SourceServer || c.Origin == nil {
		t.Fatalf("the write's sender: %+v", c)
	}
	if c := got.from[1]; c.Source != server.SourceServer || c.Origin != nil {
		t.Fatalf("the follow-up's sender: %+v, want the server with no origin", c)
	}
}

// blockedPub is a Backplane whose publishes of document updates wait
// until unblock is closed, and that delivers what a test gives it.
type blockedPub struct {
	pubBackplane
	unblock chan struct{}
}

func (b *blockedPub) Publish(ctx context.Context, name string, msg []byte) error {
	if len(msg) > 0 && msg[0] == 0 {
		<-b.unblock
	}
	return b.pubBackplane.Publish(ctx, name, msg)
}

// TestRelay_OwnChangeNotOnTheDeliveryGoroutine: the format cleanup a
// receiver runs after a Backplane message is its own change, published
// back. Publishing it from the Backplane's delivery goroutine could wait
// for ever on a queue that another instance, publishing to this one,
// waits to drain: the delivery returns while the publish is still held
// up, and the publish, the store and the hook happen once it can go.
func TestRelay_OwnChangeNotOnTheDeliveryGoroutine(t *testing.T) {
	bp := &blockedPub{unblock: make(chan struct{})}
	store := memstore.New()
	var mu sync.Mutex
	var reported [][]byte
	wsURL, _ := startTestServer(t, server.Options{Backplane: bp, Store: store, OnChange: func(_ string, u []byte) {
		mu.Lock()
		reported = append(reported, append([]byte(nil), u...))
		mu.Unlock()
	}})
	c := dialClient(t, wsURL, "doc", 71)
	defer c.close()
	watch := newTap(c)
	watch.barrier(t)
	start, boldA, boldB := boldTwice(t)
	cleanup, _ := hex.DecodeString(formatCleanup)

	delivered := make(chan struct{})
	go func() {
		for _, u := range [][]byte{start, boldA, boldB} {
			bp.deliver("doc", u)
		}
		close(delivered)
	}()
	select {
	case <-delivered:
	case <-time.After(5 * time.Second):
		t.Fatal("the Backplane's delivery waits for the publish of the receiver's own change")
	}
	watch.barrier(t)
	if got := watch.take(); !sameUpdates(got, [][]byte{start, boldA, boldB, cleanup}) {
		t.Fatalf("connections got %v, want the three updates and the cleanup", hexes(got))
	}
	close(bp.unblock)
	waitFor(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(reported) == 1
	})
	bp.mu.Lock()
	pubs := bp.docs
	bp.mu.Unlock()
	rows, _ := store.GetUpdates(context.Background(), "doc")
	mu.Lock()
	defer mu.Unlock()
	for place, us := range map[string][][]byte{"Store": rows, "Backplane": pubs, "OnChange": reported} {
		if !sameUpdates(us, [][]byte{cleanup}) {
			t.Fatalf("%s got %v, want the cleanup alone", place, hexes(us))
		}
	}
}

// TestRelay_OwnChangeDuringLoad: Backplane messages that arrive while a
// document loads are applied under the server's registry lock. A cleanup
// they cause is stored, published and reported after it is released: a
// hook that calls the server (Stats takes that lock) returns.
func TestRelay_OwnChangeDuringLoad(t *testing.T) {
	bp := &pubBackplane{}
	gate := newGateStore()
	reported := make(chan []byte, 4)
	var s *server.Server
	wsURL, s := startTestServer(t, server.Options{Backplane: bp, Store: gate, OnChange: func(_ string, u []byte) {
		_ = s.Stats()
		reported <- append([]byte(nil), u...)
	}})
	start, boldA, boldB := boldTwice(t)
	cleanup, _ := hex.DecodeString(formatCleanup)

	dialed := make(chan *wsClient, 1)
	go func() { dialed <- dialClient(t, wsURL, "doc", 71) }()
	<-gate.entered // loading; the subscription buffers
	for _, u := range [][]byte{start, boldA, boldB} {
		bp.deliver("doc", u)
	}
	close(gate.release)
	c := <-dialed
	defer c.close()
	select {
	case u := <-reported:
		if !bytes.Equal(u, cleanup) {
			t.Fatalf("reported %x, want the cleanup", u)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cleanup of a message applied during the load was not reported: its hook waits for the registry lock")
	}
}

// boldTwiceIn is boldTwice for the text under key, by clients a and b.
func boldTwiceIn(t *testing.T, key string, a, b uint64) (start, boldA, boldB []byte) {
	t.Helper()
	da := doc.NewDocWithOptions(doc.Options{ClientID: a})
	db := doc.NewDocWithOptions(doc.Options{ClientID: b})
	ma := types.NewMap(da.Branch("m")) // before the transaction: Branch takes the document's lock
	txn := da.WriteTxn()
	ta := ma.SetText(txn, key)
	_ = ta.Insert(txn, 0, "xy")
	txn.Commit()
	start = encoding.EncodeStateAsUpdate(da)
	if err := encoding.ApplyUpdate(db, start); err != nil {
		t.Fatal(err)
	}
	tb, _ := types.NewMap(db.Branch("m")).Get(key).(*types.Text)
	if tb == nil {
		t.Fatal("no nested text")
	}
	for _, x := range []struct {
		d   *doc.Doc
		txt *types.Text
		out *[]byte
	}{{da, ta, &boldA}, {db, tb, &boldB}} {
		off := x.d.OnUpdate(func(u []byte, _ any) { *x.out = append([]byte(nil), u...) })
		txn := x.d.WriteTxn()
		_ = x.txt.Format(txn, 0, 2, types.Attrs{"bold": true})
		txn.Commit()
		off()
	}
	return start, boldA, boldB
}

// TestRelay_OwnChangeHookPanic: a hook that panics on a receiver's own
// change has no connection to end and no caller to reach. The panic is
// logged and the next own change still goes its way.
func TestRelay_OwnChangeHookPanic(t *testing.T) {
	bp := &pubBackplane{}
	store := memstore.New()
	h := &captureHandler{}
	var calls atomic.Int32
	wsURL, s := startTestServer(t, server.Options{Backplane: bp, Store: store, Logger: slog.New(h), OnChange: func(string, []byte) {
		if calls.Add(1) == 1 {
			panic("hook panic")
		}
	}})
	h.srv.Store(s)
	c := dialClient(t, wsURL, "doc", 71)
	defer c.close()
	drain(c)
	hpAwaitStats(t, s, 1, 1)

	start, boldA, boldB := boldTwice(t)
	for _, u := range [][]byte{start, boldA, boldB} {
		bp.deliver("doc", u)
	}
	r := h.wait(t, "panic sending on an own change", map[string]string{"doc": "doc", "panic": "hook panic"})
	wantLevel(t, r, slog.LevelError)
	// Stored and published before the hook ran.
	rows, _ := store.GetUpdates(context.Background(), "doc")
	if len(rows) != 1 {
		t.Fatalf("the Store holds %d rows, want the cleanup", len(rows))
	}
	start, boldA, boldB = boldTwiceIn(t, "second", 3141592654, 271828183)
	for _, u := range [][]byte{start, boldA, boldB} {
		bp.deliver("doc", u)
	}
	waitFor(t, 5*time.Second, func() bool { return calls.Load() == 2 })
	if rows, _ := store.GetUpdates(context.Background(), "doc"); len(rows) != 2 {
		t.Fatalf("the Store holds %d rows, want both cleanups", len(rows))
	}
}

// TestRelay_LastingCutAfterRefusedStore: the Store holds a text, and
// refuses the update whose known block cuts a surrogate pair in it. The
// whole document, stored on the retry, does not bring a replay that cut:
// the replay holds the item under the same IDs, uncut, and takes the
// document's copy for known. The retry's own bytes do, and are stored
// with it: a reload equals the server.
func TestRelay_LastingCutAfterRefusedStore(t *testing.T) {
	st := newPickyStore()
	_, s := startTestServer(t, server.Options{Store: st})
	ctx := context.Background()
	d, err := s.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	state, _ := hex.DecodeString("01010100040101720661f09f98806200") // "a😀b", one item
	known, _ := hex.DecodeString("01010103840101016200")             // its last unit again, origin inside the pair
	if err := d.ApplyUpdate(ctx, state); err != nil {
		t.Fatal(err)
	}
	st.set(always)
	if err := d.ApplyUpdate(ctx, known); !errors.Is(err, server.ErrNotStored) {
		t.Fatalf("the cutting update with a failing Store: %v", err)
	}
	st.set(nil)
	if err := d.ApplyUpdate(ctx, known); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	want := serverState(t, s, "doc")
	if got := hex.EncodeToString(want); got != "01010100040101720861efbfbdefbfbd6200" {
		t.Fatalf("server state %s: the pair was not cut", got)
	}
	if got := storeState(t, st, "doc"); !bytes.Equal(got, want) {
		t.Fatalf("the retry returned nil and a reload from the Store kept the pair: %x", got)
	}
}

// TestRelay_OwnChangeReachesAReloadedCopy: a receiver's cleanup waits in
// its outbox for the Store while the copy that made it is let go and
// another is loaded in its place, from a Store that does not hold the
// cleanup yet. An instance's own publish does not come back to it, so the
// outbox applies the change to the copy that is resident by then.
func TestRelay_OwnChangeReachesAReloadedCopy(t *testing.T) {
	hub := backplane.NewMemory()
	t.Cleanup(func() { _ = hub.Close() })
	shared := memstore.New()
	cleanup, _ := hex.DecodeString(formatCleanup)
	stB := newPickyStore()
	stB.Store = shared
	stB.hold = func(u []byte) bool { return bytes.Equal(u, cleanup) }
	wsA, _ := startTestServer(t, server.Options{Backplane: hub.Conn(), Store: shared})
	_, sB := startTestServer(t, server.Options{Backplane: hub.Conn(), Store: stB})
	ctx := context.Background()
	dB, err := sB.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dB.Apply(ctx, func(txn *ygo.TransactionMut) error { ygo.TextIn(txn, "t"); return nil }); err != nil {
		t.Fatal(err)
	}
	start, boldX, boldY := rootBoldTwice(t)
	c := dialClient(t, wsA, "doc", 71)
	defer c.close()
	sent := newTap(c)
	sent.barrier(t)
	for _, u := range [][]byte{start, boldX, boldY} {
		c.write(t, syncpkg.EncodeSyncUpdate(u))
	}
	select {
	case <-stB.entered: // the receiver's cleanup, held at its Store
	case <-time.After(5 * time.Second):
		t.Fatal("the receiver made no cleanup")
	}
	dB.Close()
	waitFor(t, 5*time.Second, func() bool { return sB.Stats().Documents == 0 })
	again, err := sB.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	want := replayState(t, [][]byte{start, boldX, boldY, cleanup})
	if got, _ := again.State(); bytes.Equal(got, want) {
		t.Fatal("the reloaded copy holds the cleanup already: the test proves nothing")
	}
	close(stB.release)
	waitFor(t, 5*time.Second, func() bool {
		got, _ := again.State()
		return bytes.Equal(got, want)
	})
	if got, _ := again.State(); !bytes.Equal(got, want) {
		t.Fatal("the copy loaded while the cleanup waited never got it")
	}
}

// TestRelay_RefusedOwnChangeOfAReloadedCopy: as above, and the Store
// refuses the cleanup when the outbox gets to it. The copy loaded since
// is given the change and now holds something the Store lacks: it is
// behind, and its next server write stores the whole document.
func TestRelay_RefusedOwnChangeOfAReloadedCopy(t *testing.T) {
	hub := backplane.NewMemory()
	t.Cleanup(func() { _ = hub.Close() })
	shared := memstore.New()
	cleanup, _ := hex.DecodeString(formatCleanup)
	stB := newPickyStore()
	stB.Store = shared
	stB.hold = func(u []byte) bool { return bytes.Equal(u, cleanup) }
	wsA, _ := startTestServer(t, server.Options{Backplane: hub.Conn(), Store: shared})
	_, sB := startTestServer(t, server.Options{Backplane: hub.Conn(), Store: stB})
	ctx := context.Background()
	dB, err := sB.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dB.Apply(ctx, func(txn *ygo.TransactionMut) error { ygo.TextIn(txn, "t"); return nil }); err != nil {
		t.Fatal(err)
	}
	start, boldX, boldY := rootBoldTwice(t)
	c := dialClient(t, wsA, "doc", 71)
	defer c.close()
	sent := newTap(c)
	sent.barrier(t)
	for _, u := range [][]byte{start, boldX, boldY} {
		c.write(t, syncpkg.EncodeSyncUpdate(u))
	}
	select {
	case <-stB.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the receiver made no cleanup")
	}
	dB.Close()
	waitFor(t, 5*time.Second, func() bool { return sB.Stats().Documents == 0 })
	again, err := sB.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	want := replayState(t, [][]byte{start, boldX, boldY, cleanup})
	stB.set(func(u []byte) bool { return bytes.Equal(u, cleanup) })
	close(stB.release)
	waitFor(t, 5*time.Second, func() bool {
		got, _ := again.State()
		return bytes.Equal(got, want)
	})
	if got := storeState(t, shared, "doc"); bytes.Equal(got, want) {
		t.Fatal("the Store holds the cleanup it refused: the test proves nothing")
	}
	stB.set(nil)
	// Any server write: this one changes nothing in the document.
	if err := again.ApplyUpdate(ctx, start); err != nil {
		t.Fatal(err)
	}
	if got := storeState(t, shared, "doc"); !bytes.Equal(got, want) {
		t.Fatal("the copy that was given a change the Store refused did not store the whole document at its next write")
	}
}

// rootBoldTwice is boldTwice for a root text "t": a server's document runs
// the cleanup for it only once the application named it as a text.
func rootBoldTwice(t *testing.T) (start, boldX, boldY []byte) {
	t.Helper()
	x := doc.NewDocWithOptions(doc.Options{ClientID: 3141592653})
	y := doc.NewDocWithOptions(doc.Options{ClientID: 271828182})
	tx, ty := types.NewText(x.Branch("t")), types.NewText(y.Branch("t"))
	txn := x.WriteTxn()
	_ = tx.Insert(txn, 0, "xy")
	txn.Commit()
	start = encoding.EncodeStateAsUpdate(x)
	if err := encoding.ApplyUpdate(y, start); err != nil {
		t.Fatal(err)
	}
	for _, w := range []struct {
		d   *doc.Doc
		txt *types.Text
		out *[]byte
	}{{x, tx, &boldX}, {y, ty, &boldY}} {
		off := w.d.OnUpdate(func(u []byte, _ any) { *w.out = append([]byte(nil), u...) })
		txn := w.d.WriteTxn()
		_ = w.txt.Format(txn, 0, 2, types.Attrs{"bold": true})
		txn.Commit()
		off()
	}
	return start, boldX, boldY
}

// orderedBackplane records its publishes and its Close in order.
type orderedBackplane struct {
	pubBackplane
	events []string
}

func (b *orderedBackplane) Publish(ctx context.Context, name string, msg []byte) error {
	if len(msg) > 0 && msg[0] == 0 {
		b.mu.Lock()
		b.events = append(b.events, "publish "+hex.EncodeToString(msg[1:]))
		b.mu.Unlock()
	}
	return b.pubBackplane.Publish(ctx, name, msg)
}

func (b *orderedBackplane) Close() error {
	b.mu.Lock()
	b.events = append(b.events, "close")
	b.mu.Unlock()
	return nil
}

// TestRelay_CloseWaitsForOwnChanges: Close waits for the changes the
// documents made themselves to be stored and published before it closes
// the Backplane, and gives up with its context.
func TestRelay_CloseWaitsForOwnChanges(t *testing.T) {
	cleanup, _ := hex.DecodeString(formatCleanup)
	start, boldA, boldB := boldTwice(t)
	setup := func(t *testing.T) (*server.Server, *orderedBackplane, *pickyStore) {
		bp := &orderedBackplane{}
		st := newPickyStore()
		st.hold = func(u []byte) bool { return bytes.Equal(u, cleanup) }
		wsURL, s := startTestServer(t, server.Options{Backplane: bp, Store: st})
		c := dialClient(t, wsURL, "doc", 71)
		t.Cleanup(c.close)
		drain(c)
		hpAwaitStats(t, s, 1, 1)
		for _, u := range [][]byte{start, boldA, boldB} {
			bp.deliver("doc", u)
		}
		select {
		case <-st.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("no cleanup reached the Store")
		}
		return s, bp, st
	}
	t.Run("waits", func(t *testing.T) {
		s, bp, st := setup(t)
		closed := make(chan error, 1)
		go func() { closed <- s.Close(context.Background()) }()
		select {
		case err := <-closed:
			t.Fatalf("Close returned (%v) while an own change waited for the Store", err)
		case <-time.After(200 * time.Millisecond):
		}
		close(st.release)
		if err := <-closed; err != nil {
			t.Fatalf("Close: %v", err)
		}
		bp.mu.Lock()
		defer bp.mu.Unlock()
		want := []string{"publish " + formatCleanup, "close"}
		if fmt.Sprint(bp.events) != fmt.Sprint(want) {
			t.Fatalf("events %v, want %v", bp.events, want)
		}
	})
	t.Run("gives up with its context", func(t *testing.T) {
		s, _, st := setup(t)
		defer close(st.release)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		err := s.Close(ctx)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "own changes") {
			t.Fatalf("Close with an own change stuck: %v, want its context's error for the own changes", err)
		}
	})
}

// TestRelay_WholeNotStoredLine: the whole-document store that follows a
// refused update logs its own failure, apart from the update's line.
func TestRelay_WholeNotStoredLine(t *testing.T) {
	h := &captureHandler{}
	st := newFailStore()
	_, s := startTestServer(t, server.Options{Store: st, Logger: slog.New(h)})
	h.srv.Store(s)
	ctx := context.Background()
	// Held open: a document let go between the writes is loaded afresh,
	// and the copy that was behind is gone.
	d, err := s.OpenDocument(ctx, "doc")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	_, ups := writerEdits(1, 1)
	st.failUpdate.Store(true)
	for range 2 {
		if err := d.ApplyUpdate(ctx, ups[0]); !errors.Is(err, server.ErrNotStored) {
			t.Fatalf("ApplyUpdate with a failing Store: %v", err)
		}
	}
	wantLevel(t, h.wait(t, "update not stored", map[string]string{"doc": "doc", "err": "disk full"}), slog.LevelError)
	wantLevel(t, h.wait(t, "document not stored whole", map[string]string{"doc": "doc", "err": "disk full"}), slog.LevelError)
}
