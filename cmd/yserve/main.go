// Command yserve is a self-hosted Yjs sync server in one binary, with
// no Node runtime and no Redis; built with CGO_ENABLED=0 it is fully
// static.
//
// It speaks the y-websocket protocol, so y-websocket clients connect
// unchanged, and the Hocuspocus protocol, for @hocuspocus/provider. With
// -http-sync the same URLs also serve sync over plain HTTP. SQLite
// persistence and periodic document versioning are built in.
//
// Usage:
//
//	yserve [-addr :8080] [-store path/to/ygo.db] [-path-prefix /]
//	       [-version-interval 10m] [-keep-versions 10]
//	       [-read-limit BYTES] [-awareness-timeout 30s]
//	       [-max-awareness-clients 4096] [-max-conns-per-doc 4096]
//	       [-max-docs N] [-max-conns N] [-write-timeout 10s]
//	       [-max-send-queue 4096] [-max-send-queue-bytes BYTES]
//	       [-doc-idle-timeout D] [-max-idle-docs N]
//	       [-origins PATTERNS]
//	       [-http-sync] [-http-sync-token TOKEN] [-http-sync-read-only]
//	       [-http-sync-open]
//	       [-webhook-url URL] [-webhook-events change,connect,...]
//	       [-webhook-debounce 2s] [-webhook-debounce-max-wait 10s]
//	       [-webhook-timeout 10s] [-webhook-retries 3]
//	       [-webhook-request-headers] [-webhook-close-timeout 10s]
//	       [-log-format text|json] [-log-level debug|info|warn|error]
//
// Without -store the server runs purely in-memory; documents are lost
// when their last connection disconnects. With -store every applied
// update is persisted to a pure-Go SQLite database and document
// history is loaded on first connect after a restart.
//
// With -version-interval > 0 (requires -store), every document that
// changed since the previous interval is captured as a named version;
// -keep-versions bounds the history per document (0 keeps everything).
//
// Mount point: documents are addressed by the URL path, every segment
// kept. A client connecting to ws://host:8080/team-a/doc operates on
// docName "team-a/doc", as with y-websocket's reference server. Behind a
// proxy that forwards a path prefix, pass it as -path-prefix: with
// -path-prefix /ws/, ws://host/ws/team-a/doc is "team-a/doc" again, and
// Hocuspocus providers connect to ws://host/ws.
//
// With -http-sync, a request to a document's URL that is not a WebSocket
// request is sync over HTTP (docs/yserve.md): GET pulls, POST pushes. The
// WebSocket endpoint takes no token; -http-sync-token (or the
// YSERVE_HTTP_SYNC_TOKEN environment variable) guards HTTP only, with
// Authorization: Bearer <token>. Writes without a token are allowed only on
// a loopback address, or with -http-sync-open when authentication happens
// in front of yserve. -origins sets the browser origins allowed
// for WebSocket and HTTP, and answers CORS for HTTP sync.
//
// With -webhook-url, yserve sends the requests of Hocuspocus's webhook
// extension to that URL (package server/webhook): change by default, and
// connect, disconnect, create and ygo's update with -webhook-events. The
// signature key comes from the YSERVE_WEBHOOK_SECRET environment variable
// only, never a flag.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/Deln0r/ygo/persist"
	"github.com/Deln0r/ygo/persist/sqlite"
	"github.com/Deln0r/ygo/server"
	"github.com/Deln0r/ygo/server/webhook"
)

// tokenEnv names the environment variable read for the token when
// -http-sync-token is not given.
const tokenEnv = "YSERVE_HTTP_SYNC_TOKEN"

// webhookClosed is called after the webhook is closed, and changeReported,
// when set, after the webhook took a change (test hooks).
var (
	webhookClosed  = func() {}
	changeReported func()
)

// secretEnv names the environment variable the webhook's signature key is
// read from, with -webhook-url. There is no flag: a flag shows in ps.
const secretEnv = "YSERVE_WEBHOOK_SECRET"

type config struct {
	addr, storePath, pathPrefix string
	versionInterval             time.Duration
	keepVersions                int
	readLimit                   int64
	awarenessTimeout            time.Duration
	maxAwarenessClients         int
	maxConnsPerDoc, maxDocs     int
	maxConns                    int
	writeTimeout                time.Duration
	maxSendQueue                int
	maxSendQueueBytes           int64
	docIdleTimeout              time.Duration
	maxIdleDocs                 int
	origins                     []string // nil: any origin for WebSocket, no CORS
	httpSync                    bool
	token                       string
	tokenSet                    bool
	readOnly                    bool
	open                        bool
	needLoopback                bool // anonymous HTTP writes: serve only on a loopback socket
	logFormat, logLevel         string
	webhook                     *webhook.Config // nil: no webhook
	webhookCloseTimeout         time.Duration
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stderr, os.LookupEnv, nil))
}

// run is yserve: it serves until ctx ends and returns the exit code (0, 1 on
// a failure to start or stop, 2 on a usage error). ready, when set, gets the
// bound address once the server accepts connections.
func run(ctx context.Context, args []string, stderr io.Writer, lookupEnv func(string) (string, bool), ready func(addr string)) int {
	cfg, code, ok := parseConfig(args, stderr, lookupEnv)
	if !ok {
		return code
	}
	logger, err := newLogger(cfg.logFormat, cfg.logLevel, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "yserve:", err)
		return 2
	}
	slog.SetDefault(logger)
	// What still goes through the log package (net/http, coder/websocket)
	// is a warning, so -log-level warn keeps it.
	slog.SetLogLoggerLevel(slog.LevelWarn)

	var store persist.Store
	if cfg.storePath != "" {
		s, err := sqlite.Open(cfg.storePath)
		if err != nil {
			logger.Error("open store", "path", cfg.storePath, "err", err.Error())
			return 1
		}
		defer s.Close()
		store = s
		logger.Info("persistence enabled (sqlite)", "path", cfg.storePath)
	} else {
		logger.Info("in-memory only (pass -store to persist)")
	}
	if cfg.versionInterval > 0 {
		logger.Info("auto-versioning", "every", cfg.versionInterval.String(), "keep", cfg.keepVersions)
	}
	if cfg.httpSync {
		logger.Warn("HTTP sync is on: the WebSocket endpoint on the same URLs takes no token, so -http-sync-token guards HTTP only")
		switch {
		case cfg.tokenSet:
		case cfg.open:
			logger.Warn("HTTP sync is open (-http-sync-open): anyone who reaches yserve can read and write documents over HTTP; authentication must happen in front of it")
		case cfg.readOnly:
			logger.Warn("HTTP sync reads are open: anyone who reaches yserve can read documents over HTTP")
		default:
			logger.Warn("HTTP sync is open on a loopback address: anyone on this host can read and write documents over HTTP")
		}
		if cfg.storePath == "" && !cfg.readOnly {
			logger.Warn("in memory: every document written over HTTP stays resident (and holds a -max-docs slot) until the server stops")
		}
	}

	opts := serverOptions(cfg, store, logger)
	var wh *webhook.Webhook
	if cfg.webhook != nil {
		wc := *cfg.webhook
		wc.Logger = logger
		var err error
		if wh, err = webhook.New(wc); err != nil {
			logger.Error("webhook", "err", err.Error())
			return 2
		}
		opts = wh.Options(opts)
		if hook := changeReported; hook != nil {
			prev := opts.OnChangeFrom
			opts.OnChangeFrom = func(c server.Change) {
				prev(c)
				hook()
			}
		}
		events := make([]string, len(wc.Events))
		for i, e := range wc.Events {
			events[i] = string(e)
		}
		// The receiver by origin only: its path and query can hold a
		// token.
		u, _ := url.Parse(wc.URL)
		logger.Info("webhook", "receiver", u.Scheme+"://"+u.Host, "events", strings.Join(events, ","), "secret_configured", wc.Secret != "", "request_headers", !wc.NoRequestHeaders)
		if wc.Secret == "" {
			logger.Warn("webhook requests are signed with an empty key (" + secretEnv + " is unset or empty): the receiver cannot tell them from anyone else's")
		}
	}
	srv := server.New(opts)
	handler := newHandler(cfg, srv, logger)
	// closeWebhook sends what the webhook still holds, after the server is
	// closed (its last changes and disconnects come through it), within
	// -webhook-close-timeout.
	closeWebhook := func() bool {
		if wh == nil {
			return true
		}
		defer webhookClosed()
		ctx, cancel := context.WithTimeout(context.Background(), cfg.webhookCloseTimeout)
		defer cancel()
		if err := wh.Close(ctx); err != nil {
			logger.Error("webhook close: requests still unsent were cancelled", "err", err.Error())
			return false
		}
		return true
	}

	ln, err := listen("tcp", cfg.addr)
	if err != nil {
		logger.Error("listen", "addr", cfg.addr, "err", err.Error())
		_ = srv.Close(context.Background())
		closeWebhook()
		return 1
	}
	// The address the name resolved to decides, not the name: a hosts file
	// can map localhost elsewhere.
	if cfg.needLoopback && !boundLoopback(ln.Addr()) {
		logger.Error("refusing to serve: -http-sync without a token bound a non-loopback address", "addr", ln.Addr().String())
		_ = ln.Close()
		_ = srv.Close(context.Background())
		closeWebhook()
		return 2
	}
	httpSrv := newHTTPServer(handler, logger)
	served := make(chan error, 1)
	go func() { served <- httpSrv.Serve(ln) }()
	logger.Info("listening on", "addr", ln.Addr().String())
	if ready != nil {
		ready(ln.Addr().String())
	}

	code = 0
	select {
	case <-ctx.Done():
	case err := <-served:
		logger.Error("serve", "err", err.Error())
		code = 1
	}
	logger.Info("shutting down")
	// Requests get their own budget; one still open after it is cut, so
	// the flush below always has its own.
	httpCtx, cancelHTTP := context.WithTimeout(context.Background(), 5*time.Second)
	if err := httpSrv.Shutdown(httpCtx); err != nil {
		logger.Warn("HTTP shutdown: closing what is still open", "err", err.Error())
		_ = httpSrv.Close()
	}
	cancelHTTP()
	// Shutdown closes the WebSockets still open (1001), runs their
	// disconnect hooks (the webhook's disconnect requests), then flushes.
	stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(stopCtx); err != nil {
		logger.Error("shutdown", "err", err.Error())
		code = 1
	}
	if !closeWebhook() {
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
		ReadHeaderTimeout: readHeaderTimeout,
	}
}

// readHeaderTimeout bounds how long any request may take to send its
// headers, and bodyStallTimeout how long an HTTP sync request's body may
// go without sending anything, so a stalled client cannot hold a request
// (and the shutdown) open, while a slow but steady upload goes through.
// Variables so a test can shorten them.
var (
	readHeaderTimeout = 10 * time.Second
	bodyStallTimeout  = 30 * time.Second
)

// parseConfig reads the flags and the token's environment variable. When ok
// is false the command exits with code: 0 for -h, 2 for a usage error, the
// reason already written to stderr.
func parseConfig(args []string, stderr io.Writer, lookupEnv func(string) (string, bool)) (cfg config, code int, ok bool) {
	fs := flag.NewFlagSet("yserve", flag.ContinueOnError)
	// The flag package's own errors quote the bad argument, which can be
	// a token or a URL holding one: they are silenced, and parseError
	// says what was wrong without the value. -h prints the flags.
	fs.SetOutput(io.Discard)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage of yserve:")
		fs.SetOutput(stderr)
		fs.PrintDefaults()
		fs.SetOutput(io.Discard)
	}
	fs.StringVar(&cfg.addr, "addr", ":8080", "listen address")
	fs.StringVar(&cfg.storePath, "store", "", "SQLite database path for persistence (empty = in-memory)")
	fs.DurationVar(&cfg.versionInterval, "version-interval", 0, "capture a version of each changed document at this interval (0 = off; requires -store)")
	fs.IntVar(&cfg.keepVersions, "keep-versions", 10, "keep at most N versions per document when auto-versioning (0 = keep all)")
	fs.Int64Var(&cfg.readLimit, "read-limit", 0, "max WebSocket message or HTTP update size in bytes (0 = 4 MiB default; -1 = unlimited)")
	fs.StringVar(&cfg.pathPrefix, "path-prefix", "/", "URL path the documents live under; the rest of the path is the document name")
	fs.DurationVar(&cfg.awarenessTimeout, "awareness-timeout", 0, "evict a presence entry after it is silent this long (0 = 30s default)")
	fs.IntVar(&cfg.maxAwarenessClients, "max-awareness-clients", 0, "cap distinct presence clients per room (0 = 4096 default; -1 = unlimited)")
	fs.IntVar(&cfg.maxConnsPerDoc, "max-conns-per-doc", 0, "cap simultaneous WebSocket connections per document (0 = 4096 default; -1 = unlimited)")
	fs.IntVar(&cfg.maxDocs, "max-docs", 0, "cap distinct documents held in memory at once (0 = unlimited; guards against many fabricated docNames)")
	fs.IntVar(&cfg.maxConns, "max-conns", 0, "cap total simultaneous connections and HTTP requests across all documents (0 = unlimited)")
	fs.DurationVar(&cfg.writeTimeout, "write-timeout", 0, "close a client a write to it has waited this long, or whose queued message has (0 = 10s default)")
	fs.IntVar(&cfg.maxSendQueue, "max-send-queue", 0, "close a client with this many room messages queued to it (0 = 4096 default; -1 = unlimited)")
	fs.Int64Var(&cfg.maxSendQueueBytes, "max-send-queue-bytes", 0, "close a client with this many bytes of room messages queued to it (0 = 16 MiB or 4x read-limit; -1 = unlimited)")
	fs.DurationVar(&cfg.docIdleTimeout, "doc-idle-timeout", 0, "keep a document with no connection resident this long (0 = unload at once; 1m with -http-sync when not given)")
	fs.IntVar(&cfg.maxIdleDocs, "max-idle-docs", 0, "cap documents kept resident with no connection (0 = unlimited)")
	origins := fs.String("origins", "", "comma-separated browser origins allowed (host patterns such as app.example.com or *.example.com); empty = any origin for WebSocket and no CORS for HTTP sync")
	fs.BoolVar(&cfg.httpSync, "http-sync", false, "also serve sync over HTTP at the document URLs (GET pulls, POST pushes)")
	fs.StringVar(&cfg.token, "http-sync-token", "", "require Authorization: Bearer <token> for HTTP sync (or set "+tokenEnv+"); WebSocket takes no token")
	fs.BoolVar(&cfg.readOnly, "http-sync-read-only", false, "refuse HTTP sync writes (POST)")
	fs.BoolVar(&cfg.open, "http-sync-open", false, "allow HTTP sync writes without a token on a non-loopback address (authentication is done in front of yserve)")
	webhookURL := fs.String("webhook-url", "", "send Hocuspocus webhook extension requests to this http or https URL (signature key from "+secretEnv+")")
	webhookEvents := fs.String("webhook-events", "change", "comma-separated webhook events: change, connect, disconnect, create, update")
	webhookDebounce := fs.Duration("webhook-debounce", 0, "pause after a change before its webhook request (0 = 2s; negative = at every change)")
	webhookMaxWait := fs.Duration("webhook-debounce-max-wait", 0, "a change that comes this long after the first change still waiting sends their request at once (0 = 10s); a lone change waits -webhook-debounce")
	webhookTimeout := fs.Duration("webhook-timeout", 0, "time limit of each webhook request (0 = 10s)")
	webhookRetries := fs.Int("webhook-retries", 0, "times a failed change, update or disconnect request is sent again (0 = 3; -1 = sent once, as Hocuspocus does)")
	webhookHeaders := fs.Bool("webhook-request-headers", false, "send the client's request headers (cookies and Authorization included) in webhook payloads, as Hocuspocus 2 and 3 did; Hocuspocus 4 sends none")
	fs.DurationVar(&cfg.webhookCloseTimeout, "webhook-close-timeout", 10*time.Second, "at shutdown, how long the webhook may take to send what it holds")
	fs.StringVar(&cfg.logFormat, "log-format", "text", "log format: text or json")
	fs.StringVar(&cfg.logLevel, "log-level", "info", "log level: debug, info, warn or error")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cfg, 0, false
		}
		fmt.Fprintln(stderr, "yserve:", parseError(fs, err))
		return cfg, 2, false
	}
	usage := func(msg string) (config, int, bool) {
		fmt.Fprintln(stderr, "yserve:", msg)
		return cfg, 2, false
	}
	if fs.NArg() > 0 {
		// Not echoed: they can follow a token (a boolean flag stops the
		// parse: -http-sync true -http-sync-token ...).
		return usage(fmt.Sprintf("%d unexpected argument(s) after the flags (a boolean flag takes -flag=false, not -flag false)", fs.NArg()))
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	cfg.tokenSet = given["http-sync-token"]
	if !cfg.tokenSet && cfg.httpSync {
		if v, ok := lookupEnv(tokenEnv); ok {
			cfg.token, cfg.tokenSet = v, true
		}
	}
	if cfg.tokenSet && cfg.token == "" {
		return usage("the HTTP sync token is empty (-http-sync-token or " + tokenEnv + "): give a token, or none")
	}
	if cfg.tokenSet && strings.IndexFunc(cfg.token, func(r rune) bool { return r <= ' ' || r >= 0x7f }) >= 0 {
		return usage("the HTTP sync token holds a space, a control character or a non-ASCII character (a trailing newline?): use visible ASCII")
	}
	if cfg.tokenSet && strings.HasPrefix(cfg.token, "-") {
		// -http-sync-token $T with T unset takes the next flag as the token.
		return usage("the HTTP sync token begins with - (an unset variable before another flag?)")
	}
	if (given["http-sync-token"] || cfg.readOnly || cfg.open) && !cfg.httpSync {
		return usage("-http-sync-token, -http-sync-read-only and -http-sync-open need -http-sync")
	}
	if cfg.open && (cfg.tokenSet || cfg.readOnly) {
		return usage("-http-sync-open is for writes without a token: drop it, or the token (-http-sync-token or " + tokenEnv + ") and -http-sync-read-only")
	}
	if cfg.httpSync && cfg.storePath == "" && !cfg.readOnly && !cfg.tokenSet {
		return usage("-http-sync without -store keeps every document written over HTTP in memory until the server stops, so anyone could fill it: pass -store, a token (-http-sync-token or " + tokenEnv + ") or -http-sync-read-only")
	}
	// HTTP sync writes without a token only on a loopback address, or when
	// -http-sync-open says authentication happens in front. (The WebSocket
	// endpoint takes no token either way.) The address is not echoed: an
	// unset variable can put the next flag, a token, in its place.
	cfg.needLoopback = cfg.httpSync && !cfg.tokenSet && !cfg.readOnly && !cfg.open
	if cfg.needLoopback && !loopbackAddr(cfg.addr) {
		return usage("-http-sync without a token on a non-loopback -addr would take HTTP writes from anyone: set a token (-http-sync-token or " + tokenEnv + "), -http-sync-read-only, or -http-sync-open if authentication happens in front of yserve")
	}
	if cfg.versionInterval > 0 && cfg.storePath == "" {
		return usage("-version-interval requires -store")
	}
	if cfg.httpSync && !given["doc-idle-timeout"] {
		cfg.docIdleTimeout = time.Minute // polled documents keep their ETags
	}
	if given["origins"] {
		for _, o := range strings.Split(*origins, ",") {
			if o = strings.TrimSpace(o); o != "" {
				if _, err := path.Match(o, ""); err != nil {
					// Values are not echoed anywhere in a usage error: an
					// argument out of place can be a token or a URL.
					return usage("-origins names a pattern that is not valid (host patterns such as app.example.com or *.example.com)")
				}
				cfg.origins = append(cfg.origins, o)
			}
		}
		if len(cfg.origins) == 0 {
			// An unset variable in -origins "$X" must not mean any origin.
			return usage("-origins is given but names no origin")
		}
	}
	trimmed := "/" + strings.Trim(cfg.pathPrefix, "/")
	if strings.ContainsAny(cfg.pathPrefix, "{} \t") || path.Clean(trimmed) != trimmed {
		return usage("-path-prefix: give a plain path such as /ws/, without spaces, braces, // or dot segments")
	}
	if _, err := newLogger(cfg.logFormat, cfg.logLevel, io.Discard); err != nil {
		return usage(err.Error())
	}
	if *webhookURL == "" {
		for _, name := range []string{"webhook-url", "webhook-events", "webhook-debounce", "webhook-debounce-max-wait", "webhook-timeout", "webhook-retries", "webhook-request-headers", "webhook-close-timeout"} {
			if given[name] {
				return usage("-" + name + " needs -webhook-url")
			}
		}
		return cfg, 0, true
	}
	// The URL is not echoed: it can hold a token.
	if u, err := url.Parse(*webhookURL); err == nil && u.User != nil {
		return usage("-webhook-url holds a user name or password: give the receiver's credentials another way (" + secretEnv + " signs every request)")
	}
	wc := &webhook.Config{
		URL:              *webhookURL,
		Debounce:         *webhookDebounce,
		DebounceMaxWait:  *webhookMaxWait,
		Timeout:          *webhookTimeout,
		Retries:          *webhookRetries,
		NoRequestHeaders: !*webhookHeaders,
	}
	seen := map[string]bool{}
	for _, e := range strings.Split(*webhookEvents, ",") {
		e = strings.TrimSpace(e)
		switch {
		case e == "":
			return usage("-webhook-events has an empty item")
		case seen[e]:
			// Values are not echoed: an argument out of place can be a
			// URL holding a token.
			return usage("-webhook-events names an event twice")
		}
		seen[e] = true
		wc.Events = append(wc.Events, webhook.Event(e))
	}
	switch {
	case *webhookMaxWait < 0:
		return usage("-webhook-debounce-max-wait is negative")
	case *webhookTimeout < 0:
		return usage("-webhook-timeout is negative")
	case *webhookRetries < -1:
		return usage("-webhook-retries is below -1 (-1 sends once)")
	case cfg.webhookCloseTimeout <= 0:
		return usage("-webhook-close-timeout must be positive")
	}
	if v, ok := lookupEnv(secretEnv); ok {
		wc.Secret = v
	}
	for _, e := range wc.Events {
		switch e {
		case webhook.Change, webhook.Connect, webhook.Disconnect, webhook.Create, webhook.Update:
		default:
			return usage("-webhook-events names an unknown event: give change, connect, disconnect, create or update")
		}
	}
	// New checks the URL (its error does not quote it), and starts
	// nothing.
	probe, err := webhook.New(*wc)
	if err != nil {
		return usage(strings.TrimPrefix(err.Error(), "webhook: "))
	}
	_ = probe.Close(context.Background())
	cfg.webhook = wc
	return cfg, 0, true
}

// parseError is what went wrong with the flags, without the argument the
// flag package quotes: it can be a token, or a URL holding one.
func parseError(fs *flag.FlagSet, err error) string {
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "flag provided but not defined: -"):
		// Not even its name: an unknown flag is not one of ours, so it
		// can be anything (-$TOKEN).
		return "an argument is not a flag (yserve -h lists them)"
	case strings.HasPrefix(msg, "flag needs an argument: -"):
		return msg
	case strings.HasPrefix(msg, "invalid value ") || strings.HasPrefix(msg, "invalid boolean value "):
		// "invalid value %q for flag -%s: %v", "invalid boolean value %q
		// for -%s: %v": the name is after the last " for ", and only a
		// registered flag's name is shown.
		if i := strings.LastIndex(msg, " for "); i >= 0 {
			name := strings.TrimPrefix(strings.TrimPrefix(msg[i+len(" for "):], "flag "), "-")
			if j := strings.IndexByte(name, ':'); j >= 0 {
				name = name[:j]
			}
			if fs.Lookup(name) != nil {
				return "-" + name + " has an invalid value"
			}
		}
	}
	return "the flags do not parse (yserve -h lists them)"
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
		return nil, errors.New("-log-level: use debug, info, warn or error")
	}
	opts := &slog.HandlerOptions{Level: lv}
	switch format {
	case "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	}
	return nil, errors.New("-log-format: use text or json")
}

func serverOptions(cfg config, store persist.Store, logger *slog.Logger) server.Options {
	origins := cfg.origins
	if origins == nil {
		origins = []string{"*"}
	}
	opts := server.Options{
		Store:               store,
		Logger:              logger,
		OriginPatterns:      origins,
		VersionInterval:     cfg.versionInterval,
		KeepVersions:        cfg.keepVersions,
		ReadLimit:           cfg.readLimit,
		AwarenessTimeout:    cfg.awarenessTimeout,
		MaxAwarenessClients: cfg.maxAwarenessClients,
		MaxConnsPerDoc:      cfg.maxConnsPerDoc,
		MaxDocs:             cfg.maxDocs,
		MaxConns:            cfg.maxConns,
		WriteTimeout:        cfg.writeTimeout,
		MaxSendQueue:        cfg.maxSendQueue,
		MaxSendQueueBytes:   cfg.maxSendQueueBytes,
		DocIdleTimeout:      cfg.docIdleTimeout,
		MaxIdleDocs:         cfg.maxIdleDocs,
	}
	if cfg.httpSync {
		readOnly := cfg.readOnly
		opts.OnHTTPRequest = func(_ *http.Request, _ string, write bool) error {
			if readOnly && write {
				return &server.HTTPError{Status: http.StatusForbidden, Message: "read-only"}
			}
			return nil
		}
	}
	return opts
}

// newHandler mounts the server: at the root the handler serves every path
// (the whole path is the document name); under a prefix a ServeMux strips
// it, serves Hocuspocus at the bare prefix, and redirects paths with "//"
// or dot segments. With -http-sync, a document URL's non-WebSocket
// requests go to HTTP sync.
func newHandler(cfg config, srv *server.Server, logger *slog.Logger) http.Handler {
	docs := srv.Handler()
	if cfg.httpSync {
		docs = &dispatch{ws: srv.Handler(), http: srv.HTTPSyncHandler(), cfg: cfg, digest: tokenDigest(cfg), logger: logger}
	}
	trimmed := "/" + strings.Trim(cfg.pathPrefix, "/")
	if trimmed == "/" {
		return docs
	}
	mux := http.NewServeMux()
	mux.Handle(trimmed, srv.HocuspocusHandler())
	mux.Handle(trimmed+"/", docs)
	return mux
}

func tokenDigest(cfg config) [sha256.Size]byte {
	if !cfg.tokenSet {
		return [sha256.Size]byte{}
	}
	return sha256.Sum256([]byte(cfg.token))
}

// dispatch sends WebSocket requests to the WebSocket handler and the rest
// to HTTP sync, which it guards with the token and answers CORS for.
type dispatch struct {
	ws, http http.Handler
	cfg      config
	digest   [sha256.Size]byte
	logger   *slog.Logger
}

func (d *dispatch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if isWebSocket(r) {
		d.ws.ServeHTTP(w, r)
		return
	}
	// A response that closes the connection (a refusal before the body is
	// read) must not wait for the body: net/http reads what is left of it
	// when the handler returns, which a stalled client holds until the
	// deadline. An expired deadline cuts that read.
	defer func() {
		if w.Header().Get("Connection") == "close" {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
		}
	}()
	var stall *stallBody
	if r.Body != nil && r.Body != http.NoBody {
		stall = &stallBody{ReadCloser: r.Body, rc: http.NewResponseController(w)}
		r.Body = stall
		w = &stallStatus{ResponseWriter: w, body: stall, logger: d.logger}
	}
	if d.cfg.origins != nil {
		w.Header().Add("Vary", "Origin") // the CORS headers depend on it
	}
	if origin := r.Header.Get("Origin"); origin != "" && d.cfg.origins != nil && originAllowed(r, origin, d.cfg.origins) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Expose-Headers", "ETag, Ygo-State-Vector")
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			h.Set("Access-Control-Allow-Methods", "GET, POST")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, If-None-Match")
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if d.cfg.tokenSet && !d.authorized(r) {
		if d.logger != nil {
			d.logger.Debug("refused: not authorized", "transport", "http", "cause", "token")
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="yserve"`)
		// Refused before its body is read: close, so net/http does not read
		// the body to keep the connection.
		w.Header().Set("Connection", "close")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	d.http.ServeHTTP(w, r)
}

// authorized compares the bearer token's digest with the configured one in
// constant time (a digest, so the time does not depend on the length).
func (d *dispatch) authorized(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(auth) < len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return false
	}
	got := sha256.Sum256([]byte(auth[len(prefix):]))
	return subtle.ConstantTimeCompare(got[:], d.digest[:]) == 1
}

// isWebSocket reports whether r is a WebSocket request: one with the
// handshake's own headers, which a proxy that drops the hop-by-hop
// Connection and Upgrade still forwards, so it reaches the WebSocket
// handler (and its 426) rather than HTTP sync.
func isWebSocket(r *http.Request) bool {
	if r.Header.Get("Sec-WebSocket-Key") != "" || r.Header.Get("Sec-WebSocket-Version") != "" {
		return true
	}
	return headerHasToken(r.Header, "Connection", "upgrade") && headerHasToken(r.Header, "Upgrade", "websocket")
}

func headerHasToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// originAllowed matches origin as the server's own Origin check does: the
// request's host, or a pattern for the host (or scheme://host when the
// pattern has a scheme).
func originAllowed(r *http.Request, origin string, patterns []string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Host == "" {
		return false
	}
	if strings.EqualFold(r.Host, u.Host) {
		return true
	}
	for _, p := range patterns {
		target := u.Host
		if strings.Contains(p, "://") {
			target = u.Scheme + "://" + u.Host
		}
		if ok, err := path.Match(strings.ToLower(p), strings.ToLower(target)); err == nil && ok {
			return true
		}
	}
	return false
}

// stallBody is a request body whose reads each get bodyStallTimeout: the
// deadline moves with progress and is never set once the body has ended.
// net/http clears it at the end of the body, when it starts reading the
// connection in the background; a deadline set while that read runs would
// cancel the connection for its later requests when a slow client's
// download outlasts it. (That is also why no deadline is set for a request
// without a body.)
type stallBody struct {
	io.ReadCloser
	rc      *http.ResponseController
	stalled bool
	ended   bool
}

func (b *stallBody) Read(p []byte) (int, error) {
	if !b.ended {
		_ = b.rc.SetReadDeadline(time.Now().Add(bodyStallTimeout))
	}
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.ended = true
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			b.stalled = true
		}
	}
	return n, err
}

// stallStatus answers a stalled body with 408 rather than the handler's
// 400, and logs it.
type stallStatus struct {
	http.ResponseWriter
	body   *stallBody
	logger *slog.Logger
}

func (w *stallStatus) WriteHeader(code int) {
	if w.body.stalled && code == http.StatusBadRequest {
		code = http.StatusRequestTimeout
		w.Header().Set("Connection", "close")
		if w.logger != nil {
			w.logger.Debug("refused: request body stalled", "transport", "http", "after", bodyStallTimeout.String())
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *stallStatus) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// loopbackAddr reports whether a listen address binds only the loopback
// interface: localhost or a loopback IP. An empty host binds every
// interface.
func loopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// listen is net.Listen; a test replaces it to bind where a name would.
var listen = net.Listen

// boundLoopback reports whether a listener's address is a loopback IP.
func boundLoopback(a net.Addr) bool {
	tcp, ok := a.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}
