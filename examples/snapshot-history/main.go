// Command snapshot-history keeps a document's history readable: a
// snapshot marks a moment, and any marked version can be read back later,
// deleted text included.
//
//	go run ./examples/snapshot-history
//
// A snapshot is small (a state vector and a delete set), so an application
// can take one per save, per hour or per release, store the bytes, and
// rebuild that version on demand. It needs the document's history: the
// document must keep deleted content (GC disabled), here and on any replica
// that restores it.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"os"

	"github.com/Deln0r/ygo"
)

func main() {
	if err := run(os.Stdout); err != nil {
		log.Fatal(err)
	}
}

// version is what an application would store: a label and the snapshot's
// bytes, plus (for this demo) the text it expects back.
type version struct {
	label string
	snap  []byte
	text  string
}

func text(d *ygo.Doc) string {
	t := ygo.NewText(d, "doc")
	r := d.ReadTxn()
	defer r.Close()
	return t.String()
}

func edit(d *ygo.Doc, fn func(t *ygo.Text, txn *ygo.TransactionMut)) {
	txn := d.WriteTxn()
	fn(ygo.TextIn(txn, "doc"), txn)
	txn.Commit()
}

func run(w io.Writer) error {
	// Deleted content must stay in the document for old versions to be
	// rebuilt from it.
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 1, DisableGC: true})

	var history []version
	mark := func(label string) {
		history = append(history, version{label, ygo.EncodeSnapshot(ygo.CreateSnapshot(d)), text(d)})
	}

	edit(d, func(t *ygo.Text, txn *ygo.TransactionMut) { _ = t.Insert(txn, 0, "Draft one.") })
	mark("v1")
	edit(d, func(t *ygo.Text, txn *ygo.TransactionMut) { _ = t.Insert(txn, t.Length(), " A second sentence.") })
	mark("v2")
	edit(d, func(t *ygo.Text, txn *ygo.TransactionMut) {
		_ = t.Delete(txn, 6, 3) // "one"
		_ = t.Insert(txn, 6, "two")
	})
	mark("v3")
	edit(d, func(t *ygo.Text, txn *ygo.TransactionMut) { _ = t.Delete(txn, 10, t.Length()-10) })
	mark("v4")

	now := text(d)
	stateBefore := ygo.EncodeStateVector(d)
	fmt.Fprintf(w, "current: %q\n", now)

	// Read every version back from its stored bytes.
	for _, v := range history {
		snap, err := ygo.DecodeSnapshot(v.snap)
		if err != nil {
			return fmt.Errorf("%s: %w", v.label, err)
		}
		old, err := ygo.RestoreSnapshot(d, snap)
		if err != nil {
			return fmt.Errorf("%s: %w", v.label, err)
		}
		got := text(old)
		if got != v.text {
			return fmt.Errorf("%s restored as %q, want %q", v.label, got, v.text)
		}
		fmt.Fprintf(w, "%s (%d-byte snapshot): %q\n", v.label, len(v.snap), got)
	}

	// Reading history does not change the document.
	if text(d) != now || !bytes.Equal(ygo.EncodeStateVector(d), stateBefore) {
		return errors.New("restoring changed the live document")
	}

	// Snapshots travel: a replica holding the same history (also with GC
	// disabled) rebuilds the same versions.
	replica := ygo.NewDocWithOptions(ygo.Options{ClientID: 2, DisableGC: true})
	if err := ygo.ApplyUpdate(replica, ygo.EncodeStateAsUpdate(d)); err != nil {
		return err
	}
	snap, err := ygo.DecodeSnapshot(history[1].snap)
	if err != nil {
		return err
	}
	old, err := ygo.RestoreSnapshot(replica, snap)
	if err != nil {
		return err
	}
	if got := text(old); got != history[1].text {
		return fmt.Errorf("replica restored v2 as %q", got)
	}
	fmt.Fprintf(w, "v2 on a replica: %q\n", text(old))

	// A document that collects deleted content cannot rebuild old versions.
	collected := ygo.NewDoc()
	if err := ygo.ApplyUpdate(collected, ygo.EncodeStateAsUpdate(d)); err != nil {
		return err
	}
	if _, err := ygo.RestoreSnapshot(collected, snap); !errors.Is(err, ygo.ErrSnapshotGC) {
		return fmt.Errorf("restore from a GC document: %v, want ErrSnapshotGC", err)
	}
	fmt.Fprintln(w, "a document with GC on: ErrSnapshotGC")
	return nil
}
