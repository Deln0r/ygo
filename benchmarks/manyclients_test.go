package benchmarks

import (
	"fmt"
	"testing"

	"github.com/Deln0r/ygo"
)

// BenchmarkTxnManyClients is one local transaction (a Map.Set) on a
// document that holds structs of n clients: the cost a transaction pays
// for the clients it does not touch. A long-lived server document
// collects a client ID per session, so n grows with its age.
func BenchmarkTxnManyClients(b *testing.B) {
	for _, n := range []int{1, 16, 489, 5000, 50000} {
		b.Run(fmt.Sprintf("clients=%d", n), func(b *testing.B) {
			updates := make([][]byte, 0, n)
			for i := 0; i < n; i++ {
				c := ygo.NewDocWithOptions(ygo.Options{ClientID: uint64(1000 + i)})
				cm := ygo.NewMap(c, "m")
				txn := c.WriteTxn()
				cm.Set(txn, "k"+itoa(i), int64(i))
				txn.Commit()
				updates = append(updates, ygo.EncodeStateAsUpdate(c))
			}
			merged, err := ygo.MergeUpdates(updates)
			if err != nil {
				b.Fatal(err)
			}
			d := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
			m := ygo.NewMap(d, "m")
			if err := ygo.ApplyUpdate(d, merged); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				txn := d.WriteTxn()
				m.Set(txn, "own", int64(i))
				txn.Commit()
			}
		})
	}
}
