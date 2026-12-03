package attribution_test

import (
	"encoding/json"
	"fmt"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/attribution"
)

// A server stamps each change with its sender and reads back who wrote a
// range.
func Example() {
	alice := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
	text := ygo.NewText(alice, "t")
	var update []byte
	alice.OnUpdate(func(u []byte, _ any) { update = u })
	txn := alice.WriteTxn()
	text.Insert(txn, 0, "hi")
	txn.Commit()

	// On the server, in OnChangeFrom: stamp what the record has not seen.
	var record attribution.ContentMap
	by := []*attribution.Attribute{attribution.MustAttribute("insert", "alice")}
	stamp, err := attribution.Stamp(record, update, by, nil)
	if err != nil {
		panic(err)
	}
	record = attribution.MergeContentMaps(record, stamp)

	// Store attribution.EncodeContentMap(record); later, read a range.
	saved, _ := attribution.DecodeContentMap(attribution.EncodeContentMap(record))
	for _, r := range saved.Inserts.Slice(1, 0, 2) {
		out, _ := json.Marshal(attribution.Attribution(r.Attrs, false))
		fmt.Printf("clocks [%d,%d): %s\n", r.Clock, r.Clock+r.Len, out)
	}
	// Output: clocks [0,2): {"insert":["alice"]}
}
