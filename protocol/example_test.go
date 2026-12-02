package protocol_test

import (
	"fmt"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/protocol"
)

// Two documents sync with y-protocols messages: each sends a step 1, each
// answers the other's with a step 2. Here the "transport" is a function
// call; it can be anything that carries a message.
func Example() {
	a, b := ygo.NewDocWithOptions(ygo.Options{ClientID: 1}), ygo.NewDocWithOptions(ygo.Options{ClientID: 2})
	write := func(d *ygo.Doc, s string) {
		t := ygo.NewText(d, "notes")
		txn := d.WriteTxn()
		_ = t.Insert(txn, t.Length(), s)
		txn.Commit()
	}
	write(a, "from a. ")
	write(b, "from b. ")

	// deliver hands a message to its receiver and returns the reply, if any.
	deliver := func(to *ygo.Doc, msg []byte) []byte {
		m, _, err := protocol.Read(msg)
		if err != nil || m.Type != protocol.MessageSync {
			return nil
		}
		reply, err := protocol.HandleSync(to, m.Sync, "peer")
		if err != nil || reply == nil {
			return nil
		}
		return protocol.EncodeSyncMessage(reply)
	}
	// a's step 1 goes to b, b's step 2 comes back to a; then the other way.
	deliver(a, deliver(b, protocol.EncodeSyncMessage(protocol.StartSync(a))))
	deliver(b, deliver(a, protocol.EncodeSyncMessage(protocol.StartSync(b))))

	read := func(d *ygo.Doc) string {
		t := ygo.NewText(d, "notes") // before the read transaction: it takes the lock
		r := d.ReadTxn()
		defer r.Close()
		return t.String()
	}
	fmt.Println(read(a) == read(b), len(read(a)))
	// Output: true 16
}

// A message of a type the application defines rides in the same envelope:
// Read returns its type and the bytes after it.
func ExampleRead() {
	m, rest, err := protocol.Read([]byte{100, 'h', 'i'})
	fmt.Println(m.Type, string(m.Payload), rest == nil, err)
	// Output: 100 hi true <nil>
}
