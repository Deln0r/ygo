package benchmarks

import (
	"testing"

	"github.com/Deln0r/ygo"
)

// BenchmarkPending_EncodeDiff times EncodeDiff / EncodeDiffV2 from a
// non-empty state vector on a document whose queue holds an update that
// waits: the path that merges the store's structs with the queue
// (storeStream), with many structs per client before the remote's clock.
func BenchmarkPending_EncodeDiff(b *testing.B) {
	writer := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
	text := ygo.NewText(writer, "t")
	var updates [][]byte
	stop := writer.OnUpdate(func(u []byte, _ any) { updates = append(updates, append([]byte(nil), u...)) })
	for i := 0; i < N; i++ {
		txn := writer.WriteTxn()
		// Insert at the start: each struct stays its own cell.
		_ = text.Insert(txn, 0, "x")
		if i%3 == 0 {
			_ = text.Delete(txn, 1, 1)
		}
		txn.Commit()
	}
	stop()
	reader := ygo.NewDocWithOptions(ygo.Options{ClientID: 2})
	half := ygo.NewDocWithOptions(ygo.Options{ClientID: 3})
	for i, u := range updates {
		if err := ygo.ApplyUpdate(reader, u); err != nil {
			b.Fatal(err)
		}
		if i < len(updates)/2 {
			if err := ygo.ApplyUpdate(half, u); err != nil {
				b.Fatal(err)
			}
		}
	}
	// A second writer's two edits; the reader gets only the second, which
	// waits for the first.
	other := ygo.NewDocWithOptions(ygo.Options{ClientID: 5})
	if err := ygo.ApplyUpdate(other, ygo.EncodeStateAsUpdate(writer)); err != nil {
		b.Fatal(err)
	}
	ot := ygo.NewText(other, "t")
	var tail [][]byte
	stop = other.OnUpdate(func(u []byte, _ any) { tail = append(tail, append([]byte(nil), u...)) })
	for _, s := range []string{"a", "b"} {
		txn := other.WriteTxn()
		_ = ot.Insert(txn, ot.Length(), s)
		txn.Commit()
	}
	stop()
	if err := ygo.ApplyUpdate(reader, tail[1]); err != nil {
		b.Fatal(err)
	}
	if !ygo.HasPending(reader) {
		b.Fatal("the reader holds nothing pending")
	}
	// A remote with half of the first writer's edits: the walk skips the
	// half it has; one at the reader's own clocks: it skips everything.
	svs := map[string][]byte{"half": ygo.EncodeStateVector(half), "all": ygo.EncodeStateVector(reader)}
	for _, name := range []string{"half", "all"} {
		sv := svs[name]
		b.Run(name+"_v1", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := ygo.EncodeDiff(reader, sv); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(name+"_v2", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := ygo.EncodeDiffV2(reader, sv); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
