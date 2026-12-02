// Command peer-sync shows how ygo documents converge with no server and no
// network: peers exchange state vectors and updates over Go channels.
//
//	go run ./examples/peer-sync
//
// Two peers edit offline, then sync in two steps each way (a state vector
// out, the updates it lacks back), stay in sync by forwarding every
// committed update, take a late third peer, and catch up after one of them
// edits while cut off. Any transport that carries bytes works the same way:
// a WebSocket, a message queue, a file.
//
// This is an application-level exchange of payloads. The y-protocols
// message framing that y-websocket and Hocuspocus put around them is what
// the server and client packages speak; the core package does not expose
// it.
package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"time"

	"github.com/Deln0r/ygo"
)

func main() {
	if err := run(os.Stdout); err != nil {
		log.Fatal(err)
	}
}

// remote is the origin of updates a peer applies from others, so it does
// not forward them again.
type remote struct{ from string }

// peer is one replica: a document, and a goroutine that applies what
// arrives in its inbox. Updates are applied there, never inside the
// OnUpdate callback, which runs with the document's write lock held.
type peer struct {
	name  string
	doc   *ygo.Doc
	inbox chan []byte
	done  chan struct{}
	unsub func()

	mu    sync.Mutex
	links map[*peer]bool
}

func newPeer(name string, clientID uint64) *peer {
	p := &peer{
		name:  name,
		doc:   ygo.NewDocWithOptions(ygo.Options{ClientID: clientID}),
		inbox: make(chan []byte, 256),
		done:  make(chan struct{}),
		links: map[*peer]bool{},
	}
	go func() {
		defer close(p.done)
		for u := range p.inbox {
			if err := ygo.ApplyUpdateWithOrigin(p.doc, u, remote{}); err != nil {
				log.Printf("%s: apply: %v", p.name, err)
			}
		}
	}()
	// Forward this peer's own updates, not those it applied from others.
	// The callback only copies the bytes and queues them (the inboxes are
	// buffered: a full one would hold this document's lock until it drains).
	p.unsub = p.doc.OnUpdate(func(update []byte, origin any) {
		if _, fromRemote := origin.(remote); fromRemote {
			return
		}
		u := append([]byte(nil), update...)
		p.mu.Lock()
		for q := range p.links {
			q.inbox <- u
		}
		p.mu.Unlock()
	})
	return p
}

// shutdown cuts every link, stops forwarding, then stops the appliers.
func shutdown(peers ...*peer) {
	for _, p := range peers {
		p.mu.Lock()
		clear(p.links)
		p.mu.Unlock()
	}
	for _, p := range peers {
		p.unsub()
	}
	for _, p := range peers {
		close(p.inbox)
		<-p.done
	}
}

// edit inserts s at the end of the shared text.
func (p *peer) edit(s string) {
	txn := p.doc.WriteTxn()
	t := ygo.TextIn(txn, "notes")
	_ = t.Insert(txn, t.Length(), s)
	txn.Commit()
}

func (p *peer) text() string {
	t := ygo.NewText(p.doc, "notes")
	r := p.doc.ReadTxn()
	defer r.Close()
	return t.String()
}

// link connects two peers both ways for live updates.
func link(a, b *peer, on bool) {
	for _, pair := range [][2]*peer{{a, b}, {b, a}} {
		pair[0].mu.Lock()
		if on {
			pair[0].links[pair[1]] = true
		} else {
			delete(pair[0].links, pair[1])
		}
		pair[0].mu.Unlock()
	}
}

// handshake syncs b to a: b sends its state vector (step 1), a answers with
// the updates b lacks (step 2), applied on b's goroutine. It returns the
// payload sizes.
func handshake(a, b *peer) (sv, diff int, err error) {
	state := ygo.EncodeStateVector(b.doc)
	update, err := ygo.EncodeDiff(a.doc, state)
	if err != nil {
		return 0, 0, err
	}
	b.inbox <- update
	return len(state), len(update), nil
}

// converge waits until every peer shows the same text.
func converge(peers ...*peer) (string, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		first := peers[0].text()
		same := true
		for _, p := range peers[1:] {
			if p.text() != first {
				same = false
			}
		}
		if same {
			return first, nil
		}
		if time.Now().After(deadline) {
			var got []string
			for _, p := range peers {
				got = append(got, fmt.Sprintf("%s=%q", p.name, p.text()))
			}
			return "", fmt.Errorf("no convergence: %v", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func run(w io.Writer) error {
	a, b, c := newPeer("A", 1), newPeer("B", 2), newPeer("C", 3)
	defer shutdown(a, b, c)

	// 1. Offline: each peer edits on its own.
	a.edit("Hello from A. ")
	b.edit("Hello from B. ")
	fmt.Fprintf(w, "offline: A=%q B=%q\n", a.text(), b.text())

	// 2. Two steps each way bring them together.
	for _, pair := range [][2]*peer{{a, b}, {b, a}} {
		sv, diff, err := handshake(pair[0], pair[1])
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "%s sends its state vector (%d bytes), %s answers with what it lacks (%d bytes)\n", pair[1].name, sv, pair[0].name, diff)
	}
	text, err := converge(a, b)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "synced: %q\n", text)

	// 3. Live: every committed update is forwarded as it happens.
	link(a, b, true)
	a.edit("A again. ")
	if text, err = converge(a, b); err != nil {
		return err
	}
	b.edit("B again. ")
	if text, err = converge(a, b); err != nil {
		return err
	}
	fmt.Fprintf(w, "live: %q\n", text)

	// 4. A late peer syncs with one of them, then joins the live links.
	if _, _, err := handshake(a, c); err != nil {
		return err
	}
	if text, err = converge(a, b, c); err != nil {
		return err
	}
	link(a, c, true)
	link(b, c, true)
	c.edit("C joins. ")
	if text, err = converge(a, b, c); err != nil {
		return err
	}
	fmt.Fprintf(w, "with C: %q\n", text)

	// 5. B is cut off and edits; the others edit too. Two steps each way
	// after it is back bring everyone together again.
	link(a, b, false)
	link(b, c, false)
	b.edit("B offline. ")
	a.edit("A meanwhile. ")
	if _, err := converge(a, c); err != nil {
		return err
	}
	if a.text() == b.text() {
		return errors.New("B was not cut off")
	}
	for _, pair := range [][2]*peer{{a, b}, {b, a}, {b, c}, {c, b}} {
		if _, _, err := handshake(pair[0], pair[1]); err != nil {
			return err
		}
	}
	link(a, b, true)
	link(b, c, true)
	if text, err = converge(a, b, c); err != nil {
		return err
	}
	fmt.Fprintf(w, "after B is back: %q\n", text)
	return nil
}
