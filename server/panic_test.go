package server_test

import (
	"context"
	"io"
	"log"
	"testing"
	"time"

	"github.com/Deln0r/ygo"
	ygodoc "github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/memstore"
	"github.com/Deln0r/ygo/internal/types"
	"github.com/Deln0r/ygo/server"
)

// TestServer_PanickingObserverStillForwards: an application registered an
// observer on the server's copy of a document that panics on every change.
// A client's update still reaches the other client and the Store, and the
// next update goes through as well: the panic neither keeps the applied
// update from them nor leaves the document locked (Б21, Б22).
func TestServer_PanickingObserverStillForwards(t *testing.T) {
	prev := log.Writer()
	log.SetOutput(io.Discard) // net/http logs the recovered handler panic
	t.Cleanup(func() { log.SetOutput(prev) })
	store := memstore.New()
	wsURL, s := startTestServer(t, server.Options{Store: store})
	ctx := context.Background()
	d, err := s.OpenDocument(ctx, "room")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Apply(ctx, func(txn *ygodoc.TransactionMut) error {
		ygo.ArrayIn(txn, "items").Observe(func(*types.ArrayEvent) { panic("server observer") })
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	sender := dialClient(t, wsURL, "room", 1)
	defer sender.close()
	syncClient(t, sender)
	receiver := dialClient(t, wsURL, "room", 2)
	defer receiver.close()
	syncClient(t, receiver)

	sender.write(t, pushEnvelope(sender, "first"))
	readUntilItems(t, "receiver", receiver, 1)

	// The sender's connection ended with the panic; another client's update
	// still goes through the same document.
	again := dialClient(t, wsURL, "room", 3)
	defer again.close()
	syncClient(t, again)
	again.write(t, pushEnvelope(again, "second"))
	readUntilItems(t, "receiver", receiver, 2)

	// A client's update is broadcast before it is stored.
	if n := waitStored(t, store, "room", 2); n < 2 {
		t.Fatalf("the Store holds %d updates, want both", n)
	}
}

// waitStored waits up to five seconds for the Store to hold at least want
// updates of doc (a client's update is broadcast before it is stored) and
// returns how many it holds.
func waitStored(t *testing.T, store *memstore.Store, doc string, want int) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		updates, err := store.GetUpdates(context.Background(), doc)
		if err != nil {
			t.Fatal(err)
		}
		if len(updates) >= want || time.Now().After(deadline) {
			return len(updates)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestServer_ServerWritesForwardDespiteAPanic: Document.Apply and
// Document.ApplyUpdate on a document whose observer panics re-raise the
// panic after the update reached the connections and the Store.
func TestServer_ServerWritesForwardDespiteAPanic(t *testing.T) {
	store := memstore.New()
	wsURL, s := startTestServer(t, server.Options{Store: store})
	ctx := context.Background()
	d, err := s.OpenDocument(ctx, "room")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Apply(ctx, func(txn *ygodoc.TransactionMut) error {
		ygo.ArrayIn(txn, "items").Observe(func(*types.ArrayEvent) { panic("server observer") })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	receiver := dialClient(t, wsURL, "room", 2)
	defer receiver.close()
	syncClient(t, receiver)

	catch := func(f func()) (v any) {
		defer func() { v = recover() }()
		f()
		return nil
	}
	if got := catch(func() {
		_, _ = d.Apply(ctx, func(txn *ygodoc.TransactionMut) error {
			ygo.ArrayIn(txn, "items").Push(txn, "from Apply")
			return nil
		})
	}); got != "server observer" {
		t.Fatalf("Apply: recovered %v", got)
	}
	readUntilItems(t, "receiver", receiver, 1)

	src := ygo.NewDocWithOptions(ygo.Options{ClientID: 9})
	items := ygo.NewArray(src, "items") // before the transaction: it takes the lock
	txn := src.WriteTxn()
	items.Push(txn, "from ApplyUpdate")
	txn.Commit()
	if got := catch(func() { _ = d.ApplyUpdate(ctx, ygo.EncodeStateAsUpdate(src)) }); got != "server observer" {
		t.Fatalf("ApplyUpdate: recovered %v", got)
	}
	readUntilItems(t, "receiver", receiver, 2)

	updates, err := store.GetUpdates(ctx, "room")
	if err != nil {
		t.Fatal(err)
	}
	if len(updates) < 2 {
		t.Fatalf("the Store holds %d updates, want both", len(updates))
	}
}

// TestServer_AcquisitionPanicForwardsNothing: when the server's document
// cannot even open a transaction for a client's update (queued work panics
// there), the update was not taken, and it reaches neither the other
// client nor the Store.
func TestServer_AcquisitionPanicForwardsNothing(t *testing.T) {
	prev := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(prev) })
	store := memstore.New()
	wsURL, s := startTestServer(t, server.Options{Store: store})
	ctx := context.Background()
	d, err := s.OpenDocument(ctx, "room")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var serverDoc *ygodoc.Doc
	if _, err := d.Apply(ctx, func(txn *ygodoc.TransactionMut) error {
		serverDoc = txn.Doc()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sender := dialClient(t, wsURL, "room", 1)
	defer sender.close()
	syncClient(t, sender)
	receiver := dialClient(t, wsURL, "room", 2)
	defer receiver.close()
	syncClient(t, receiver)

	ygodoc.QueueUnderLock(serverDoc, func(*ygodoc.TransactionMut) { panic("queued") })
	sender.write(t, pushEnvelope(sender, "lost"))
	readUntilClosed(t, sender) // the panic ended the sender's connection

	// Nothing reached the receiver or the Store; the document still takes
	// the next client's update.
	again := dialClient(t, wsURL, "room", 3)
	defer again.close()
	syncClient(t, again)
	again.write(t, pushEnvelope(again, "next"))
	readUntilItems(t, "receiver", receiver, 1)
	if got := types.NewArray(receiver.doc.Branch("items")).ToSlice(); len(got) != 1 || got[0] != "next" {
		t.Fatalf("receiver holds %v, want only the next update", got)
	}
	// The next update is stored after it is broadcast; wait for it, then a
	// moment more, and require it alone.
	waitStored(t, store, "room", 1)
	time.Sleep(50 * time.Millisecond)
	if n := waitStored(t, store, "room", 1); n != 1 {
		t.Fatalf("the Store holds %d updates, want only the next one", n)
	}
}
