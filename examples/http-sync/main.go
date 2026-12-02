// Command http-sync syncs documents over plain HTTP requests: no
// WebSocket, for scripts, cron jobs and serverless functions.
//
//	go run ./examples/http-sync
//
// It starts a ygo server with HTTPSyncHandler on a loopback port, guarded by
// a bearer token, and two Go peers (client.HTTPSync) that edit offline and
// converge, while requests without the token are refused. With
// -serve it keeps the server running for curl (see README.md), and
// -print-update TEXT writes a V1 update that appends TEXT, for curl's
// --data-binary.
//
// yserve -http-sync serves the same without writing code.
package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/client"
	"github.com/Deln0r/ygo/server"
)

// demoToken is this example's token; read yours from the environment.
const demoToken = "example-token"

func main() {
	addr := flag.String("addr", "127.0.0.1:8090", "listen address for -serve (loopback)")
	serve := flag.Bool("serve", false, "keep the server running for curl")
	printUpdate := flag.String("print-update", "", "write a V1 update appending this text to stdout and exit")
	flag.Parse()
	if *printUpdate != "" {
		if err := writeUpdate(os.Stdout, *printUpdate); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *serve {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := serveUntil(ctx, *addr, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := run(os.Stdout); err != nil {
		log.Fatal(err)
	}
}

// newServer is the ygo server with HTTP sync behind a bearer token. Without
// OnHTTPRequest every HTTP request is refused.
func newServer() *server.Server {
	return server.New(server.Options{
		OnHTTPRequest: func(r *http.Request, docName string, write bool) error {
			if !bearerIs(r.Header.Get("Authorization"), demoToken) {
				return &server.HTTPError{Status: http.StatusUnauthorized, Message: "bad token"}
			}
			return nil
		},
		// Keeps a polled document resident, so an unchanged one costs a 304.
		DocIdleTimeout: time.Minute,
	})
}

// bearerIs reports whether an Authorization header carries token with the
// Bearer scheme (the scheme is case-insensitive), compared in constant
// time.
func bearerIs(header, token string) bool {
	scheme, value, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(value)), []byte(token)) == 1
}

// listen serves srv's HTTP sync at /sync/<doc> on a loopback address and
// returns the base URL and a stop function.
func listen(srv *server.Server, addr string) (string, func(), error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/sync/", srv.HTTPSyncHandler())
	hs := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = hs.Serve(ln) }()
	stop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(ctx)
		_ = srv.Close(ctx)
	}
	return "http://" + ln.Addr().String() + "/sync/", stop, nil
}

// writeUpdate writes a V1 update that appends s to the shared text: what
// -print-update prints for curl --data-binary.
func writeUpdate(w io.Writer, s string) error {
	d := ygo.NewDoc()
	appendText(d, s)
	_, err := w.Write(ygo.EncodeStateAsUpdate(d))
	return err
}

func appendText(d *ygo.Doc, s string) {
	txn := d.WriteTxn()
	t := ygo.TextIn(txn, "notes")
	_ = t.Insert(txn, t.Length(), s)
	txn.Commit()
}

func text(d *ygo.Doc) string {
	t := ygo.NewText(d, "notes")
	r := d.ReadTxn()
	defer r.Close()
	return t.String()
}

// get fetches the document's update as the server has it, with header.
func get(url string, header http.Header) (int, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header = header
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, body, err
}

func post(url string, header http.Header, update []byte) (int, error) {
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(string(update)))
	if err != nil {
		return 0, err
	}
	req.Header = header.Clone()
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// serverText reads the document as the server holds it, over HTTP.
func serverText(url string, header http.Header) (string, error) {
	status, body, err := get(url, header)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("GET %d", status)
	}
	d := ygo.NewDoc()
	if err := ygo.ApplyUpdate(d, body); err != nil {
		return "", err
	}
	return text(d), nil
}

func run(w io.Writer) error {
	srv := newServer()
	base, stop, err := listen(srv, "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer stop()
	url := base + "notes"
	auth := http.Header{"Authorization": {"Bearer " + demoToken}}
	ctx := context.Background()

	// Two peers edit offline.
	// Fixed client IDs keep this transcript the same on every run: two
	// inserts at one position are ordered by client ID.
	a := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
	b := ygo.NewDocWithOptions(ygo.Options{ClientID: 2})
	appendText(a, "Alice's line. ")
	appendText(b, "Bob's line. ")
	syncA := &client.HTTPSync{URL: url, Header: auth}
	syncB := &client.HTTPSync{URL: url, Header: auth}
	defer syncA.Close()
	defer syncB.Close()

	// Each Sync pulls then pushes: A pushes its line; B pulls it and pushes
	// its own; A pulls B's. Three syncs for two offline peers.
	for _, step := range []struct {
		name string
		s    *client.HTTPSync
		d    *ygo.Doc
	}{{"A", syncA, a}, {"B", syncB, b}, {"A", syncA, a}} {
		changed, err := step.s.Sync(ctx, step.d)
		if err != nil {
			return fmt.Errorf("sync %s: %w", step.name, err)
		}
		fmt.Fprintf(w, "sync %s: pulled changes %v, now %q\n", step.name, changed, text(step.d))
	}
	onServer, err := serverText(url, auth)
	if err != nil {
		return err
	}
	if text(a) != text(b) || text(a) != onServer {
		return fmt.Errorf("no convergence: A=%q B=%q server=%q", text(a), text(b), onServer)
	}
	fmt.Fprintf(w, "converged: %q\n", onServer)

	// An unchanged document answers a poll with 304: nothing pulled.
	changed, err := syncB.Sync(ctx, b)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "poll with nothing new: pulled changes %v\n", changed)

	// Without the token, or with a wrong one, reads and writes are refused
	// and the document is untouched.
	stranger := ygo.NewDoc()
	appendText(stranger, "Mallory's line. ")
	update := ygo.EncodeStateAsUpdate(stranger)
	for _, h := range []http.Header{{}, {"Authorization": {"Bearer wrong"}}} {
		getStatus, _, err := get(url, h)
		if err != nil {
			return err
		}
		postStatus, err := post(url, h, update)
		if err != nil {
			return err
		}
		if getStatus != http.StatusUnauthorized || postStatus != http.StatusUnauthorized {
			return fmt.Errorf("without the token: GET %d, POST %d", getStatus, postStatus)
		}
	}
	after, err := serverText(url, auth)
	if err != nil {
		return err
	}
	if after != onServer {
		return errors.New("a refused request changed the document")
	}
	fmt.Fprintln(w, "without the token: GET 401, POST 401, document unchanged")
	return nil
}

// serveUntil keeps the server running on addr until ctx ends.
func serveUntil(ctx context.Context, addr string, w io.Writer) error {
	base, stop, err := listen(newServer(), addr)
	if err != nil {
		return err
	}
	defer stop()
	fmt.Fprintf(w, "HTTP sync at %s<doc>, token %q (ctrl-c to stop)\n", base, demoToken)
	<-ctx.Done()
	return nil
}
