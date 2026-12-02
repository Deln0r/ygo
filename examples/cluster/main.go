// Command cluster runs two ygo servers that share their documents through
// a backplane, as instances behind a load balancer do.
//
//	go run ./examples/cluster
//
// A client on each server edits one document and sees the other's edits
// and presence, which cross from one server to the other only through the
// backplane. Here the backplane is the in-process hub; across processes,
// the Redis (server/backplane/redis) and NATS (server/backplane/nats)
// adapters take its place (see README.md).
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/client"
	"github.com/Deln0r/ygo/server"
	"github.com/Deln0r/ygo/server/backplane"
)

func main() {
	if err := run(os.Stdout); err != nil {
		log.Fatal(err)
	}
}

// instance is one server with its HTTP listener.
type instance struct {
	srv *server.Server
	hs  *http.Server
	url string
}

func start(bp backplane.Backplane) (*instance, error) {
	srv := server.New(server.Options{Backplane: bp})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = hs.Serve(ln) }()
	return &instance{srv: srv, hs: hs, url: "ws://" + ln.Addr().String()}, nil
}

// stop closes the listener, then the server (which closes its backplane
// connection), each with its own bounded context.
func (in *instance) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = in.hs.Shutdown(ctx)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	_ = in.srv.Close(ctx2)
}

func connect(url string, clientID uint64) (*client.Client, error) {
	c, err := client.New(client.Options{
		URL: url, DocName: "plan",
		Doc: ygo.NewDocWithOptions(ygo.Options{ClientID: clientID}),
	})
	if err != nil {
		return nil, err
	}
	if err := c.Connect(context.Background()); err != nil {
		return nil, err
	}
	return c, nil
}

func items(c *client.Client) []any {
	a := ygo.NewArray(c.Doc(), "items")
	r := c.Doc().ReadTxn()
	defer r.Close()
	return a.ToSlice()
}

func push(c *client.Client, v string) {
	txn := c.Doc().WriteTxn()
	ygo.ArrayIn(txn, "items").Push(txn, v)
	txn.Commit()
}

// waitFor polls cond for up to five seconds.
func waitFor(what string, cond func() bool) error {
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

func run(w io.Writer) error {
	// One hub, one connection per server: a server does not get back what
	// it published itself.
	hub := backplane.NewMemory()
	defer hub.Close()
	one, err := start(hub.Conn())
	if err != nil {
		return err
	}
	defer one.stop()
	two, err := start(hub.Conn())
	if err != nil {
		return err
	}
	defer two.stop()

	alice, err := connect(one.url, 1)
	if err != nil {
		return err
	}
	defer alice.Close()
	bob, err := connect(two.url, 2)
	if err != nil {
		return err
	}
	defer bob.Close()
	// Both synced first, so what follows can only arrive live, through the
	// backplane (these servers have no Store to load it from).
	if err := waitFor("both clients synced", func() bool { return alice.Synced() && bob.Synced() }); err != nil {
		return err
	}
	fmt.Fprintf(w, "alice on server one, bob on server two\n")

	push(alice, "alice: draft the plan")
	if err := waitFor("alice's edit on server two", func() bool { return slices.Contains(items(bob), any("alice: draft the plan")) }); err != nil {
		return err
	}
	push(bob, "bob: review it")
	if err := waitFor("bob's edit on server one", func() bool { return slices.Contains(items(alice), any("bob: review it")) }); err != nil {
		return err
	}
	fmt.Fprintf(w, "both see: %v\n", items(alice))

	// Presence crosses too, and leaves when its client does.
	alice.SetAwarenessState([]byte(`{"name":"alice"}`))
	if err := waitFor("alice's presence on server two", func() bool {
		return string(bob.Awareness().States()[1]) == `{"name":"alice"}`
	}); err != nil {
		return err
	}
	fmt.Fprintf(w, "bob sees alice's presence: %s\n", bob.Awareness().States()[1])
	_ = alice.Close()
	if err := waitFor("alice's presence gone on server two", func() bool {
		_, ok := bob.Awareness().States()[1]
		return !ok
	}); err != nil {
		return err
	}
	fmt.Fprintln(w, "alice left: her presence is gone on server two")
	return nil
}
