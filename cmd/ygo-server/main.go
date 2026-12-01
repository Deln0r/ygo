// Command ygo-server is the legacy name of the stand-alone WebSocket
// sync server for ygo documents.
//
// Deprecated: use cmd/yserve instead — same server, plus
// auto-versioning, HTTP sync and the other flags; new server features
// land there. ygo-server remains a working alias for existing deployments
// (it takes the log flags too) and will be removed in a future major
// release.
//
// Usage:
//
//	ygo-server [-addr :8080] [-store path/to/ygo.db]
//	           [-log-format text|json] [-log-level debug|info|warn|error]
//
// Without -store the server runs purely in-memory; documents are
// lost when their last connection disconnects. With -store the
// server persists every applied update to a SQLite database and
// loads the document history on first connect of a fresh server
// process.
//
// Mount point: documents are addressed by the URL path. A client
// connecting to ws://host:8080/my-doc operates on docName
// "my-doc". The leading slash is stripped; query strings are
// ignored (matching y-websocket's convention).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Deln0r/ygo/persist"
	"github.com/Deln0r/ygo/persist/sqlite"
	"github.com/Deln0r/ygo/server"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stderr, nil))
}

// run serves until ctx ends and returns the exit code (0, 1 on a failure
// to start or stop, 2 on a usage error). ready, when set, gets the bound
// address once the server accepts connections.
func run(ctx context.Context, args []string, stderr io.Writer, ready func(addr string)) int {
	fs := flag.NewFlagSet("ygo-server", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", ":8080", "listen address")
	storePath := fs.String("store", "", "SQLite database path for persistence (empty = in-memory)")
	logFormat := fs.String("log-format", "text", "log format: text or json")
	logLevel := fs.String("log-level", "info", "log level: debug, info, warn or error")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "ygo-server: unexpected arguments %q\n", fs.Args())
		return 2
	}
	logger, err := newLogger(*logFormat, *logLevel, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "ygo-server:", err)
		return 2
	}
	slog.SetDefault(logger)
	// What still goes through the log package is a warning, so
	// -log-level warn keeps it.
	slog.SetLogLoggerLevel(slog.LevelWarn)

	var store persist.Store
	if *storePath != "" {
		s, err := sqlite.Open(*storePath)
		if err != nil {
			logger.Error("open store", "path", *storePath, "err", err.Error())
			return 1
		}
		defer s.Close()
		store = s
		logger.Info("persistence enabled (sqlite)", "path", *storePath)
	} else {
		logger.Info("in-memory only (pass -store to persist)")
	}

	srv := server.New(server.Options{
		Store:          store,
		Logger:         logger,
		OriginPatterns: []string{"*"}, // dev-friendly; tighten in prod
	})
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		logger.Error("listen", "addr", *addr, "err", err.Error())
		_ = srv.Close(context.Background())
		return 1
	}
	httpSrv := newHTTPServer(srv.Handler(), logger)
	served := make(chan error, 1)
	go func() { served <- httpSrv.Serve(ln) }()
	logger.Info("listening on", "addr", ln.Addr().String())
	if ready != nil {
		ready(ln.Addr().String())
	}

	code := 0
	select {
	case <-ctx.Done():
	case err := <-served:
		logger.Error("serve", "err", err.Error())
		code = 1
	}
	logger.Info("shutting down")
	stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(stopCtx); err != nil {
		logger.Warn("HTTP shutdown", "err", err.Error())
	}
	if err := srv.Close(stopCtx); err != nil {
		logger.Error("store flush", "err", err.Error())
		code = 1
	}
	logger.Info("stopped")
	return code
}

// newHTTPServer serves handler; what net/http logs (a recovered handler
// panic with its stack, say) goes to logger at Error.
func newHTTPServer(handler http.Handler, logger *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           handler,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ReadHeaderTimeout: 10 * time.Second,
	}
}

// newLogger builds the logger the server and the command write to.
func newLogger(format, level string, w io.Writer) (*slog.Logger, error) {
	var lv slog.Level
	switch level {
	case "debug":
		lv = slog.LevelDebug
	case "info":
		lv = slog.LevelInfo
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		return nil, fmt.Errorf("-log-level %q: use debug, info, warn or error", level)
	}
	opts := &slog.HandlerOptions{Level: lv}
	switch format {
	case "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	}
	return nil, fmt.Errorf("-log-format %q: use text or json", format)
}
