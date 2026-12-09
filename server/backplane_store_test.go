package server_test

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
	"github.com/Deln0r/ygo/internal/memstore"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/internal/types"
	"github.com/Deln0r/ygo/server"
	"github.com/Deln0r/ygo/server/backplane"
)

// rowStore keeps a copy of every row StoreUpdate writes.
type rowStore struct {
	*memstore.Store
	mu   sync.Mutex
	rows [][]byte
}

func (s *rowStore) StoreUpdate(ctx context.Context, name string, u []byte) error {
	s.mu.Lock()
	s.rows = append(s.rows, append([]byte(nil), u...))
	s.mu.Unlock()
	return s.Store.StoreUpdate(ctx, name, u)
}

// holding counts the rows whose bytes hold text.
func (s *rowStore) holding(text string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.rows {
		if bytes.Contains(r, []byte(text)) {
			n++
		}
	}
	return n
}

func (s *rowStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rows)
}

// TestServer_Backplane_SharedStoreStoresEachEditOnce: two instances on one
// Store and one Backplane. An edit is stored by the instance its client
// sent it to, not again by the instance the Backplane relays it to
// (reearth/ygo's Server.PersistLocalOnly, here the only behaviour), and a
// server loading the document from the Store alone has every edit.
//
// An update that waits for another is stored as it came, waiting part
// included, so a relayed update that releases it stores nothing more. The
// other way round, a client's update that releases one the Backplane
// brought is stored with the released part, which its own instance had
// stored already: one row an edit, its bytes twice (docs/tech-debt.md,
// "A shared Store gets released content twice"). Pinned here.
func TestServer_Backplane_SharedStoreStoresEachEditOnce(t *testing.T) {
	hub := backplane.NewMemory()
	t.Cleanup(func() { _ = hub.Close() })
	store := &rowStore{Store: memstore.New()}
	wsA, _ := startTestServer(t, server.Options{Store: store, Backplane: hub.Conn()})
	wsB, _ := startTestServer(t, server.Options{Store: store, Backplane: hub.Conn()})
	a := dialClient(t, wsA, "doc", 100)
	defer a.close()
	a.read(t)
	b := dialClient(t, wsB, "doc", 200)
	defer b.close()
	b.read(t)

	pushEdit(t, a, "from-A")
	awaitContains(t, b, "from-A")
	pushEdit(t, b, "from-B")
	awaitContains(t, a, "from-B")
	settle := func(what string, want int) {
		t.Helper()
		time.Sleep(100 * time.Millisecond) // a second write would come by now
		if n := store.count(); n != want {
			t.Fatalf("%s: %d rows stored, want %d", what, n, want)
		}
	}
	settle("an edit on each instance", 2)

	// Client 77's second item waits for its first: B gets the second, A
	// the first.
	d := doc.NewDocWithOptions(doc.Options{ClientID: 77})
	arr := types.NewArray(d.Branch("items"))
	txn := d.WriteTxn()
	arr.Push(txn, "p0")
	txn.Commit()
	first := encoding.EncodeStateAsUpdate(d)
	sv := d.ReadTxn()
	before := sv.Store().GetStateVector()
	sv.Close()
	txn = d.WriteTxn()
	arr.Push(txn, "p1")
	txn.Commit()
	rt := d.ReadTxn()
	second := encoding.EncodeDiff(d, rt, before)
	rt.Close()
	b.write(t, syncpkg.EncodeSyncUpdate(second))
	settle("an update waiting on another, sent to B", 3)
	a.write(t, syncpkg.EncodeSyncUpdate(first))
	awaitContains(t, b, "p1")
	awaitContains(t, a, "p1")
	settle("the update it waited for, sent to A", 4)
	if n := store.holding("p1"); n != 2 {
		t.Errorf("p1 is in %d rows; pinned at 2 (B's as received, A's commit that released it)", n)
	}
	if n := store.holding("p0"); n != 1 {
		t.Errorf("p0 is in %d rows, want 1", n)
	}

	// The Store alone holds the document.
	wsC, _ := startTestServer(t, server.Options{Store: store})
	c := dialClient(t, wsC, "doc", 300)
	defer c.close()
	syncAndAwait(t, c, "p1")
	if got := types.NewArray(c.doc.Branch("items")).ToSlice(); !containsAll(got, "from-A", "from-B", "p0", "p1") || len(got) != 4 {
		t.Errorf("loaded from the Store: %v", got)
	}
}
