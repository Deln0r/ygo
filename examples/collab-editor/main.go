// Command collab-editor serves a collaborative text editor: a ygo server
// and one web page that edits a shared document with the stock Yjs stack
// (yjs, y-websocket, y-codemirror.next, loaded from esm.sh: no npm, no
// build step).
//
//	go run ./examples/collab-editor
//
// Open http://127.0.0.1:8080/#notes in two windows and type in either: the
// text, and each user's cursor, show up in the other. Any name after # is
// a document.
//
// The server needs no JavaScript runtime: ygo is a Go port of Yjs, so the
// browser and the server read and write the same updates. The page
// connects to /ws/<document>; the server serves it with Handler.
package main

import (
	"context"
	_ "embed"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/server"
)

//go:embed index.html
var page []byte

// textName is the shared text the page binds its editor to.
const textName = "codemirror"

func main() {
	// Loopback by default: this example has no authentication.
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := newServer()
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	hs := &http.Server{Handler: newHandler(srv), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = hs.Serve(ln) }()
	log.Printf("open http://%s/#notes in two windows (ctrl-c to stop)", ln.Addr())
	<-ctx.Done()
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = hs.Shutdown(stopCtx)
	_ = srv.Close(stopCtx)
}

// newServer is the ygo server. Documents live in memory (pass a
// persist.Store, such as persist/sqlite, to keep them); a new document
// starts with a welcome line.
func newServer() *server.Server {
	return server.New(server.Options{
		OnLoadDocument: func(docName string) ([]byte, error) {
			seed := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
			txn := seed.WriteTxn()
			t := ygo.TextIn(txn, textName)
			_ = t.Insert(txn, 0, "Welcome to "+docName+". Open this page in another window and type in both.\n")
			txn.Commit()
			return ygo.EncodeStateAsUpdate(seed), nil
		},
	})
}

// newHandler serves the page at / and the documents at /ws/<name>.
func newHandler(srv *server.Server) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/ws/", srv.Handler())
	mux.HandleFunc("/{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(page)
	})
	return mux
}
