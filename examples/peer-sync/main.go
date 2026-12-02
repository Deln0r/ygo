// Command peer-sync shows how ygo documents converge with no server and no
// network: peers exchange y-protocols messages over Go channels.
//
//	go run ./examples/peer-sync
//
// Two peers edit offline, then sync in two steps each way (a step 1 with a
// state vector out, a step 2 with the updates it lacks back), stay in sync
// by forwarding every committed update, take a late third peer, and catch
// up after one of them edits while cut off. The messages are the ones
// y-websocket and Hocuspocus clients send (package protocol), so any
// transport that carries messages works the same way: a WebRTC data
// channel, a message queue, a socket with protocol.WriteRecord.
package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/protocol"
)

func main() {
	if err := run(os.Stdout); err != nil {
		log.Fatal(err)
	}
}

// remote is the origin of updates a peer applies from others, so it does
// not forward them again.
type remote struct{}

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

	outMu   sync.Mutex
	outbox  [][]byte
	pending atomic.Int64  // staged and not yet forwarded
	wake    chan struct{} // one slot: the outbox has something
	stop    chan struct{}
	fwdDone chan struct{}
	appDone chan struct{}

	mu    sync.Mutex
	links map[*peer]bool
}

func newPeer(name string, clientID uint64) *peer {
	p := &peer{
		name:    name,
		doc:     ygo.NewDocWithOptions(ygo.Options{ClientID: clientID}),
		inbox:   make(chan []byte, 64),
		wake:    make(chan struct{}, 1),
		stop:    make(chan struct{}),
		fwdDone: make(chan struct{}),
		appDone: make(chan struct{}),
		links:   map[*peer]bool{},
	}
	// The applier: messages from others, applied with an origin of ours
	// so they are not forwarded again.
	go func() {
		defer close(p.appDone)
		for msg := range p.inbox {
			m, _, err := protocol.Read(msg)
			if err == nil && m.Type == protocol.MessageSync {
				_, err = protocol.HandleSync(p.doc, m.Sync, remote{})
			}
			if err != nil {
				log.Printf("%s: %v", p.name, err)
			}
		}
	}()
	// The forwarder: this peer's own updates, in commit order, to every
	// linked peer. A slow peer slows this goroutine, never a document.
	go func() {
		defer close(p.fwdDone)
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
				p.pending.Add(-1)
			}
		}
	}()
	p.unsub = p.doc.OnUpdate(func(update []byte, origin any) {
		if _, fromRemote := origin.(remote); fromRemote {
			return
		}
		p.outMu.Lock()
		p.outbox = append(p.outbox, protocol.EncodeSyncMessage(protocol.EncodeUpdate(update)))
		p.pending.Add(1)
		p.outMu.Unlock()
		select {
		case p.wake <- struct{}{}:
		default:
		}
	})
	return p
}

// shutdown cuts every link and stops every forwarder, waits for them all,
// and only then closes the inboxes and waits for the appliers: an inbox is
// never closed while a forwarder might still send to it.
func shutdown(peers ...*peer) {
	for _, p := range peers {
		p.mu.Lock()
		clear(p.links)
		p.mu.Unlock()
		p.unsub()
		close(p.stop)
	}
	for _, p := range peers {
		<-p.fwdDone
	}
	for _, p := range peers {
		close(p.inbox)
	}
	for _, p := range peers {
		<-p.appDone
	}
}

// settle waits until every update the peers staged has gone through their
// forwarders (to the peers linked at the time, or to none).
func settle(peers ...*peer) error {
	return waitUntil("the forwarders to drain", func() bool {
		for _, p := range peers {
			if p.pending.Load() != 0 {
				return false
			}
		}
		return true
	})
}

func waitUntil(what string, cond func() bool) error {
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
	return nil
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

// handshake syncs b to a: b sends a step 1 with its state vector, a answers
// with a step 2 holding the updates b lacks, applied on b's goroutine. It
// returns the message sizes.
func handshake(a, b *peer) (step1, step2 int, err error) {
	hello := protocol.EncodeSyncMessage(protocol.StartSync(b.doc))
	m, _, err := protocol.Read(hello)
	if err != nil {
		return 0, 0, err
	}
	reply, err := protocol.HandleSync(a.doc, m.Sync, remote{})
	if err != nil {
		return 0, 0, err
	}
	answer := protocol.EncodeSyncMessage(reply)
	b.inbox <- answer
	return len(hello), len(answer), nil
}

// join brings p into the group: it links p with each of the others for
// live updates first, then syncs both ways with each of them. Linked first,
// so an edit committed while the catch-up runs reaches p either way (an
// update that arrives before what it builds on waits). Synced with each of
// them, because a peer may hold an update that its forwarder sent, before
// the new link, only to the others, and they do not forward what they
// receive.
func join(p *peer, others ...*peer) error {
	for _, q := range others {
		link(p, q, true)
	}
	for _, q := range others {
		if _, _, err := handshake(q, p); err != nil {
			return err
		}
		if _, _, err := handshake(p, q); err != nil {
			return err
		}
	}
	return nil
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
	// The offline edits went through the forwarders before the link, to
	// no one, so the catch-up carries them.
	if err := settle(a, b); err != nil {
		return err
	}
	link(a, b, true)
	for _, pair := range [][2]*peer{{a, b}, {b, a}} {
		step1, step2, err := handshake(pair[0], pair[1])
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "%s sends a step 1 with its state vector (%d bytes), %s answers with a step 2 holding what it lacks (%d bytes)\n", pair[1].name, step1, pair[0].name, step2)
	}
	text, err := converge(a, b)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "synced: %q\n", text)

	// 3. Live: every committed update is forwarded as it happens.
	a.edit("A again. ")
	if _, err = converge(a, b); err != nil {
		return err
	}
	b.edit("B again. ")
	if text, err = converge(a, b); err != nil {
		return err
	}
	fmt.Fprintf(w, "live: %q\n", text)

	// 4. A late peer joins: linked to both, then synced with both.
	if err := join(c, a, b); err != nil {
		return err
	}
	if _, err = converge(a, b, c); err != nil {
		return err
	}
	c.edit("C joins. ")
	if text, err = converge(a, b, c); err != nil {
		return err
	}
	fmt.Fprintf(w, "with C: %q\n", text)

	// 5. B is cut off and edits; the others edit too. B joins again the
	// same way a new peer does.
	link(a, b, false)
	link(b, c, false)
	b.edit("B offline. ")
	a.edit("A meanwhile. ")
	if _, err := converge(a, c); err != nil {
		return err
	}
	if a.text() == b.text() {
		return errors.New("peer B was not cut off")
	}
	if err := join(b, a, c); err != nil {
		return err
	}
	if text, err = converge(a, b, c); err != nil {
		return err
	}
	fmt.Fprintf(w, "after B is back: %q\n", text)
	return nil
}
