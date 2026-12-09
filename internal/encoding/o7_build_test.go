package encoding

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/store"
	"github.com/Deln0r/ygo/internal/types"
)

// insertBuiltDeleteSet is buildDeleteSetFromStore as it was before the
// one-pass build: an IdSet.Insert per deleted cell.
func insertBuiltDeleteSet(bs *store.BlockStore, sv store.StateVector) *IdSet {
	ds := NewIdSet()
	clients := make([]uint64, 0, len(sv))
	for c := range sv {
		clients = append(clients, c)
	}
	slices.Sort(clients)
	for _, c := range clients {
		l := bs.GetClient(c)
		if l == nil {
			continue
		}
		for i := 0; i < l.Len(); i++ {
			cell, _ := l.Get(i)
			if cell.IsDeleted() {
				ds.Insert(c, cell.ClockStart(), cell.Len())
			}
		}
	}
	return ds
}

// scanAllStoreStream is storeStream as it was before it started at
// FindPivot: every client's list walked from its first cell.
func scanAllStoreStream(bs *store.BlockStore, sv store.StateVector) []Block {
	clients := make([]uint64, 0)
	for client, clock := range bs.GetStateVector() {
		if clock > sv[client] {
			clients = append(clients, client)
		}
	}
	slices.Sort(clients)
	var out []Block
	for i := len(clients) - 1; i >= 0; i-- {
		client := clients[i]
		list := bs.GetClient(client)
		from := sv[client]
		for j := 0; j < list.Len(); j++ {
			cell, ok := list.Get(j)
			if !ok {
				continue
			}
			start, end := cell.ClockStart(), cell.ClockEnd()+1
			if end <= from {
				continue
			}
			off := uint64(0)
			if start < from {
				off = from - start
			}
			switch cell.Kind {
			case store.CellKindItem:
				it := cell.Item
				if off > 0 {
					it = itemFrom(it, off)
				}
				out = append(out, Block{Kind: WireBlockItem, Item: it, read: true})
			case store.CellKindGC:
				out = append(out, Block{Kind: WireBlockGC, ID: block.ID{Client: client, Clock: start + off}, Len: end - start - off})
			}
		}
	}
	return out
}

// streamView describes a stream by what the merge reads of each block.
func streamView(bs []Block) []string {
	out := make([]string, len(bs))
	for i := range bs {
		b := &bs[i]
		switch b.Kind {
		case WireBlockItem:
			out[i] = fmt.Sprintf("item %d:%d+%d read=%v", b.Item.ID.Client, b.Item.ID.Clock, b.Item.Len, b.read)
		default:
			out[i] = fmt.Sprintf("kind%d %d:%d+%d", b.Kind, b.ID.Client, b.ID.Clock, b.Len)
		}
	}
	return out
}

// o7Doc builds a document from several writers: each writes into two
// texts by turns, so adjacent clocks of one client sit in different
// parents and their deleted cells cannot merge, then deletes ranges.
func o7Doc(t *testing.T, seed uint64, gc bool) *doc.Doc {
	t.Helper()
	r := rand.New(rand.NewPCG(seed, 7))
	target := doc.NewDocWithOptions(doc.Options{ClientID: 1000, DisableGC: !gc})
	writers := 1 + r.IntN(4)
	for w := 0; w < writers; w++ {
		d := doc.NewDocWithOptions(doc.Options{ClientID: uint64(10 + w), DisableGC: !gc})
		if err := ApplyUpdate(d, EncodeStateAsUpdate(target)); err != nil {
			t.Fatal(err)
		}
		a, b := types.NewText(d.Branch("a")), types.NewText(d.Branch("b"))
		for step := 0; step < 4+r.IntN(12); step++ {
			txn := d.WriteTxn()
			x := a
			if r.IntN(2) == 0 {
				x = b
			}
			switch n := x.Length(); {
			case n > 0 && r.IntN(3) == 0:
				at := uint64(r.IntN(int(n)))
				_ = x.Delete(txn, at, 1+uint64(r.IntN(int(n-at))))
			default:
				_ = x.Insert(txn, uint64(r.IntN(int(n)+1)), "xyz"[:1+r.IntN(3)])
			}
			txn.Commit()
		}
		if err := ApplyUpdate(target, EncodeStateAsUpdate(d)); err != nil {
			t.Fatal(err)
		}
	}
	return target
}

func TestBuildDeleteSetFromStore_MatchesInsertBuild(t *testing.T) {
	for seed := uint64(0); seed < 300; seed++ {
		for _, gc := range []bool{true, false} {
			d := o7Doc(t, seed, gc)
			txn := d.ReadTxn()
			bs := txn.Store()
			sv := bs.GetStateVector()
			got, want := buildDeleteSetFromStore(bs, sv), insertBuiltDeleteSet(bs, sv)
			txn.Close()
			if !reflect.DeepEqual(got.clients, want.clients) || !reflect.DeepEqual(got.order, want.order) {
				t.Fatalf("seed %d gc %v:\n got %v %v\nwant %v %v", seed, gc, got.clients, got.order, want.clients, want.order)
			}
		}
	}
}

// Two deleted cells next to each other that stayed apart (different
// parents) make one range, as Insert merged them.
func TestBuildDeleteSetFromStore_AdjacentCellsOneRange(t *testing.T) {
	d := doc.NewDocWithOptions(doc.Options{ClientID: 5, DisableGC: true})
	a, b := types.NewText(d.Branch("a")), types.NewText(d.Branch("b"))
	txn := d.WriteTxn()
	_ = a.Insert(txn, 0, "x")
	_ = b.Insert(txn, 0, "y")
	_ = a.Insert(txn, 1, "z")
	txn.Commit()
	txn = d.WriteTxn()
	_ = a.Delete(txn, 0, 2)
	_ = b.Delete(txn, 0, 1)
	txn.Commit()
	rt := d.ReadTxn()
	defer rt.Close()
	bs := rt.Store()
	if l := bs.GetClient(5); l.Len() < 2 {
		t.Fatalf("want separate cells, got %d", l.Len())
	}
	got := buildDeleteSetFromStore(bs, bs.GetStateVector())
	if want := []Range{{Start: 0, Length: 3}}; !reflect.DeepEqual(got.clients[5], want) {
		t.Fatalf("ranges %v, want %v", got.clients[5], want)
	}
	// Nothing deleted: no client recorded at all.
	e := doc.NewDocWithOptions(doc.Options{ClientID: 6})
	et := types.NewText(e.Branch("t"))
	w := e.WriteTxn()
	_ = et.Insert(w, 0, "abc")
	w.Commit()
	r := e.ReadTxn()
	defer r.Close()
	if ds := buildDeleteSetFromStore(r.Store(), r.Store().GetStateVector()); len(ds.clients) != 0 || len(ds.order) != 0 {
		t.Fatalf("empty set expected, got %v %v", ds.clients, ds.order)
	}
}

// storeStream from every clock of every client: at 0, inside a cell, at a
// cell boundary, in the last cell.
func TestStoreStream_StartsAtThePivot(t *testing.T) {
	for seed := uint64(0); seed < 60; seed++ {
		d := o7Doc(t, seed, seed%2 == 0)
		txn := d.ReadTxn()
		bs := txn.Store()
		full := bs.GetStateVector()
		for client, clock := range full {
			for at := uint64(0); at <= clock; at++ {
				sv := store.StateVector{}
				for c, k := range full {
					sv[c] = k / 2
				}
				sv[client] = at
				got, want := streamView(storeStream(bs, sv)), streamView(scanAllStoreStream(bs, sv))
				if !reflect.DeepEqual(got, want) {
					txn.Close()
					t.Fatalf("seed %d client %d at %d:\n got %v\nwant %v", seed, client, at, got, want)
				}
			}
		}
		txn.Close()
	}
}
