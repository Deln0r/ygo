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

// A text rendered with who inserted and deleted what.
func ExampleRender() {
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 1, DisableGC: true})
	text := ygo.NewText(d, "t")
	var updates [][]byte
	d.OnUpdate(func(u []byte, _ any) { updates = append(updates, append([]byte(nil), u...)) })
	txn := d.WriteTxn()
	_ = text.Insert(txn, 0, "hello")
	txn.Commit()
	txn = d.WriteTxn()
	_ = text.Delete(txn, 0, 1)
	txn.Commit()

	// Stamp each update with its author, as a server does.
	var record attribution.ContentMap
	for i, u := range updates {
		who := []string{"alice", "bob"}[i]
		s, _ := attribution.Stamp(record, u,
			[]*attribution.Attribute{attribution.MustAttribute("insert", who)},
			[]*attribution.Attribute{attribution.MustAttribute("delete", who)})
		record = attribution.MergeContentMaps(record, s)
	}
	out, _ := attribution.Render(d, text, attribution.Twoset(record.Inserts, record.Deletes), attribution.Options{})
	b, _ := json.Marshal(out)
	fmt.Println(string(b))
	// Output: {"type":"delta","children":[{"type":"insert","insert":"h","attribution":{"delete":["bob"]}},{"type":"insert","insert":"ello","attribution":{"insert":["alice"]}}]}
}
