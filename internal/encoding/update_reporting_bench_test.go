package encoding

import (
	"fmt"
	"testing"

	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/types"
)

// BenchmarkApplyUpdateReporting compares ApplyUpdateReporting, which a
// server applies every client's update with, to ApplyUpdateHolding for the
// usual update (one character typed elsewhere, all of it new), on
// documents with few and many clients and on a formatted nested text,
// whose every remote update is followed by a format cleanup transaction.
func BenchmarkApplyUpdateReporting(b *testing.B) {
	for _, clients := range []int{1, 100, 5000} {
		for _, formatted := range []bool{false, true} {
			for _, reporting := range []bool{false, true} {
				name := fmt.Sprintf("clients=%d/formatted=%v/reporting=%v", clients, formatted, reporting)
				b.Run(name, func(b *testing.B) { benchReporting(b, clients, formatted, reporting) })
			}
		}
	}
}

func benchReporting(b *testing.B, clients int, formatted, reporting bool) {
	d := doc.NewDoc()
	for i := 0; i < clients; i++ {
		c := doc.NewDocWithOptions(doc.Options{ClientID: uint64(1000 + i)})
		m := types.NewMap(c.Branch("m"))
		txn := c.WriteTxn()
		m.Set(txn, fmt.Sprintf("k%d", i), int64(i))
		txn.Commit()
		if err := ApplyUpdate(d, EncodeStateAsUpdate(c)); err != nil {
			b.Fatal(err)
		}
	}
	w := doc.NewDocWithOptions(doc.Options{ClientID: 7})
	wm := types.NewMap(w.Branch("texts"))
	txn := w.WriteTxn()
	tw := wm.SetText(txn, "t")
	if formatted {
		_ = tw.InsertWithAttributes(txn, 0, "seed", types.Attrs{"bold": true})
	} else {
		_ = tw.Insert(txn, 0, "seed")
	}
	txn.Commit()
	if err := ApplyUpdate(d, EncodeStateAsUpdate(w)); err != nil {
		b.Fatal(err)
	}
	updates := make([][]byte, 0, b.N)
	w.OnUpdate(func(u []byte, _ any) { updates = append(updates, append([]byte(nil), u...)) })
	for i := 0; i < b.N; i++ {
		txn := w.WriteTxn()
		_ = tw.Insert(txn, uint64(2+i), "x") // inside the formatted run
		txn.Commit()
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if reporting {
			a, rethrow, err := ApplyUpdateReporting(d, updates[i], nil)
			if err != nil || !a.AsGiven || a.Update != nil {
				b.Fatalf("%+v %v", a, err)
			}
			rethrow()
		} else {
			rethrow, err := ApplyUpdateHolding(d, updates[i], nil)
			if err != nil {
				b.Fatal(err)
			}
			rethrow()
		}
	}
}
