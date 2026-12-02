package protocol_test

import (
	"errors"
	"fmt"
	"log"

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

	// receive is what a peer does with each message from another: the loop
	// in the package documentation. It returns the reply to send back.
	receive := func(d *ygo.Doc, from string, msg []byte) ([]byte, error) {
		m, _, err := protocol.Read(msg)
		if err != nil {
			return nil, err // not a message: drop the connection
		}
		if m.Type != protocol.MessageSync {
			return nil, nil // awareness and the rest: not shown here
		}
		reply, err := protocol.HandleSync(d, m.Sync, from)
		if errors.Is(err, protocol.ErrApply) {
			log.Print(err) // y-protocols logs these and goes on
		} else if err != nil {
			return nil, err
		}
		if reply == nil {
			return nil, nil
		}
		return protocol.EncodeSyncMessage(reply), nil
	}
	// a's step 1 goes to b, b's step 2 comes back to a; then the other way.
	for _, p := range [][2]*ygo.Doc{{a, b}, {b, a}} {
		step2, err := receive(p[1], "peer", protocol.EncodeSyncMessage(protocol.StartSync(p[0])))
		if err != nil {
			log.Fatal(err)
		}
		if _, err := receive(p[0], "peer", step2); err != nil {
			log.Fatal(err)
		}
	}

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
