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

// peer is one replica: a document, a goroutine that applies what arrives
// in its inbox, and one that forwards its own updates to the linked peers.
// The OnUpdate callback runs with the document's write lock held, so it
// only appends to the outbox: it never applies, sends on a channel or
// waits.
type peer struct {
	name  string
	doc   *ygo.Doc
	inbox chan []byte
	unsub func()

	outMu  sync.Mutex
	outbox [][]byte
	wake   chan struct{} // one slot: the outbox has something
	stop   chan struct{}
	done   sync.WaitGroup

	mu    sync.Mutex
	links map[*peer]bool
}

func newPeer(name string, clientID uint64) *peer {
	p := &peer{
		name:  name,
		doc:   ygo.NewDocWithOptions(ygo.Options{ClientID: clientID}),
		inbox: make(chan []byte, 64),
		wake:  make(chan struct{}, 1),
		stop:  make(chan struct{}),
		links: map[*peer]bool{},
	}
	p.done.Add(2)
	// The applier: updates from others, applied with an origin of ours so
	// they are not forwarded again.
	go func() {
		defer p.done.Done()
		for u := range p.inbox {
			if err := ygo.ApplyUpdateWithOrigin(p.doc, u, remote{}); err != nil {
				log.Printf("%s: apply: %v", p.name, err)
			}
		}
	}()
	// The forwarder: this peer's own updates, in commit order, to every
	// linked peer. A slow peer slows this goroutine, never a document.
	go func() {
		defer p.done.Done()
		for {
			select {
			case <-p.stop:
				return
			case <-p.wake:
			}
			p.outMu.Lock()
			batch := p.outbox
			p.outbox = nil
			p.outMu.Unlock()
			p.mu.Lock()
			links := make([]*peer, 0, len(p.links))
			for q := range p.links {
				links = append(links, q)
			}
			p.mu.Unlock()
			for _, u := range batch {
				for _, q := range links {
					select {
					case q.inbox <- u:
					case <-p.stop:
						return
					}
				}
			}
		}
	}()
	p.unsub = p.doc.OnUpdate(func(update []byte, origin any) {
		if _, fromRemote := origin.(remote); fromRemote {
			return
		}
		p.outMu.Lock()
		p.outbox = append(p.outbox, append([]byte(nil), update...))
		p.outMu.Unlock()
		select {
		case p.wake <- struct{}{}:
		default:
		}
	})
	return p
}

// shutdown cuts every link and stops the forwarders, then the appliers
// (once no forwarder can send to them).
func shutdown(peers ...*peer) {
	for _, p := range peers {
		p.mu.Lock()
		clear(p.links)
		p.mu.Unlock()
		p.unsub()
		close(p.stop)
	}
	for _, p := range peers {
		close(p.inbox)
	}
	for _, p := range peers {
		p.done.Wait()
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

	// 2. Linked for live updates first, then two steps each way bring
	// them together (in this order nothing committed meanwhile is missed).
	link(a, b, true)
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
	a.edit("A again. ")
	if text, err = converge(a, b); err != nil {
		return err
	}
	b.edit("B again. ")
	if text, err = converge(a, b); err != nil {
		return err
	}
	fmt.Fprintf(w, "live: %q\n", text)

	// 4. A late peer joins the live links, then catches up from one of
	// them: linked first, so an edit made while it catches up reaches it
	// either way (an update that arrives before what it builds on waits).
	link(a, c, true)
	link(b, c, true)
	if _, _, err := handshake(a, c); err != nil {
		return err
	}
	if text, err = converge(a, b, c); err != nil {
		return err
	}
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
	link(a, b, true)
	link(b, c, true)
	for _, pair := range [][2]*peer{{a, b}, {b, a}, {b, c}, {c, b}} {
		if _, _, err := handshake(pair[0], pair[1]); err != nil {
			return err
		}
	}
	if text, err = converge(a, b, c); err != nil {
		return err
	}
	fmt.Fprintf(w, "after B is back: %q\n", text)
	return nil
}
