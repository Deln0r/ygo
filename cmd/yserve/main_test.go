package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/client"
)

// syncBuffer is a goroutine-safe stderr.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func noEnv(string) (string, bool) { return "", false }

// restoreDefaults puts back the slog and log defaults run changes.
func restoreDefaults(t *testing.T) {
	prev, w, flags, prefix := slog.Default(), log.Writer(), log.Flags(), log.Prefix()
	t.Cleanup(func() {
		slog.SetDefault(prev)
		slog.SetLogLoggerLevel(slog.LevelInfo)
		log.SetOutput(w)
		log.SetFlags(flags)
		log.SetPrefix(prefix)
	})
}

// start runs yserve with args on a free port until the test ends.
func start(t *testing.T, env func(string) (string, bool), args ...string) (addr string, stderr *syncBuffer) {
	t.Helper()
	restoreDefaults(t)
	stderr = &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, append([]string{"-addr", "127.0.0.1:0"}, args...), stderr, env, func(a string) { ready <- a })
	}()
	select {
	case addr = <-ready:
	case code := <-done:
		cancel()
		t.Fatalf("yserve exited %d:\n%s", code, stderr)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatalf("yserve did not start:\n%s", stderr)
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("yserve did not stop")
		}
	})
	return addr, stderr
}

// store is a -store flag on a fresh database.
func store(t *testing.T) []string {
	return []string{"-store", filepath.Join(t.TempDir(), "ygo.db")}
}

func update(value string) []byte {
	d := ygo.NewDoc()
	arr := ygo.NewArray(d, "items")
	txn := d.WriteTxn()
	arr.Push(txn, value)
	txn.Commit()
	return ygo.EncodeStateAsUpdate(d)
}

func do(t *testing.T, method, url string, body []byte, header map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func items(t *testing.T, update []byte) []any {
	t.Helper()
	d := ygo.NewDoc()
	if err := ygo.ApplyUpdate(d, update); err != nil {
		t.Fatal(err)
	}
	return ygo.NewArray(d, "items").ToSlice()
}

// TestOneDocumentOverBothTransports: a document written over HTTP is read
// over WebSocket and back, at the root and under -path-prefix, behind the
// token.
func TestOneDocumentOverBothTransports(t *testing.T) {
	for _, prefix := range []string{"/", "/ws/"} {
		t.Run(prefix, func(t *testing.T) {
			addr, stderr := start(t, noEnv, "-http-sync", "-max-docs", "16", "-http-sync-token", "tok-4711", "-path-prefix", prefix, "-log-level", "debug")
			base := "http://" + addr + prefix
			auth := map[string]string{"Authorization": "Bearer tok-4711"}
			if resp, _ := do(t, http.MethodPost, base+"team/doc", update("from-http"), auth); resp.StatusCode != http.StatusNoContent {
				t.Fatalf("POST %d", resp.StatusCode)
			}
			c, err := client.New(client.Options{URL: "ws://" + addr + strings.TrimSuffix(prefix, "/"), DocName: "team/doc"})
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Connect(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			arr := ygo.NewArray(c.Doc(), "items")
			deadline := time.Now().Add(5 * time.Second)
			for (!c.Synced() || !slices.Contains(arr.ToSlice(), any("from-http"))) && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if !slices.Contains(arr.ToSlice(), any("from-http")) {
				t.Fatalf("WebSocket client: %v", arr.ToSlice())
			}
			txn := c.Doc().WriteTxn()
			arr.Push(txn, "from-ws")
			txn.Commit()
			var got []any
			for time.Now().Before(deadline) {
				resp, body := do(t, http.MethodGet, base+"team/doc", nil, auth)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("GET %d", resp.StatusCode)
				}
				if got = items(t, body); len(got) == 2 {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if len(got) != 2 {
				t.Fatalf("HTTP pull: %v", got)
			}
			if strings.Contains(stderr.String(), "tok-4711") {
				t.Fatalf("the token is in the log:\n%s", stderr)
			}
		})
	}
}

func TestTokenAndReadOnly(t *testing.T) {
	addr, logs := start(t, noEnv, "-http-sync", "-http-sync-token", "right", "-log-level", "debug")
	for name, hdr := range map[string]map[string]string{
		"none":  nil,
		"wrong": {"Authorization": "Bearer wrong"},
		"basic": {"Authorization": "Basic cmlnaHQ="},
	} {
		resp, _ := do(t, http.MethodGet, "http://"+addr+"/doc", nil, hdr)
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") == "" {
			t.Fatalf("%s: %d %q", name, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}
	if resp, _ := do(t, http.MethodGet, "http://"+addr+"/doc", nil, map[string]string{"Authorization": "bearer right"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("right token: %d", resp.StatusCode)
	}
	if resp, _ := do(t, http.MethodPost, "http://"+addr+"/doc", update("x"), nil); resp.StatusCode != http.StatusUnauthorized || !resp.Close {
		t.Fatalf("POST without the token: %d, close %v", resp.StatusCode, resp.Close)
	}
	for _, want := range []string{"refused: not authorized", "takes no token", "in memory: every document written over HTTP"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no %q in the log:\n%s", want, logs)
		}
	}
	if strings.Contains(logs.String(), "HTTP sync is open") {
		t.Error("open warning with a token")
	}
	_, openLogs := start(t, noEnv, append(store(t), "-http-sync")...)
	if !strings.Contains(openLogs.String(), "HTTP sync is open") {
		t.Errorf("no open warning:\n%s", openLogs)
	}

	ro, _ := start(t, noEnv, append(store(t), "-http-sync", "-http-sync-read-only")...)
	if resp, _ := do(t, http.MethodPost, "http://"+ro+"/doc", update("x"), nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only POST %d", resp.StatusCode)
	}
	if resp, _ := do(t, http.MethodGet, "http://"+ro+"/doc", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("read-only GET %d", resp.StatusCode)
	}
}

// TestDispatch: a request with only the handshake's own headers (a proxy
// dropped Connection and Upgrade) reaches the WebSocket handler; the bare
// prefix stays Hocuspocus; without -http-sync a plain GET is not HTTP sync.
func TestDispatch(t *testing.T) {
	addr, _ := start(t, noEnv, append(store(t), "-http-sync", "-path-prefix", "/ws/")...)
	resp, _ := do(t, http.MethodGet, "http://"+addr+"/ws/doc", nil, map[string]string{"Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ==", "Sec-WebSocket-Version": "13"})
	if resp.StatusCode == http.StatusOK {
		t.Fatal("a WebSocket request without Upgrade was served as HTTP sync")
	}
	if resp, _ := do(t, http.MethodGet, "http://"+addr+"/ws", nil, nil); resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("the bare prefix: %d, want the Hocuspocus endpoint's 426", resp.StatusCode)
	}
	if resp, _ := do(t, http.MethodGet, "http://"+addr+"/ws/doc", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP sync under the prefix: %d", resp.StatusCode)
	}
	// Without -http-sync a plain GET gets the WebSocket handler's refusal,
	// not HTTP sync's.
	plain, _ := start(t, noEnv)
	if resp, body := do(t, http.MethodGet, "http://"+plain+"/doc", nil, nil); resp.StatusCode != http.StatusUpgradeRequired || strings.Contains(string(body), "HTTP sync") {
		t.Fatalf("a plain GET without -http-sync: %d %q", resp.StatusCode, body)
	}
}

func TestCORS(t *testing.T) {
	addr, _ := start(t, noEnv, "-http-sync", "-http-sync-token", "tok", "-origins", "app.example.com")
	pre := map[string]string{"Origin": "https://app.example.com", "Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": "content-type,authorization"}
	resp, _ := do(t, http.MethodOptions, "http://"+addr+"/doc", nil, pre)
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" ||
		resp.Header.Get("Access-Control-Allow-Methods") != "GET, POST" ||
		resp.Header.Get("Access-Control-Allow-Headers") != "Authorization, Content-Type, If-None-Match" {
		t.Fatalf("preflight %d %v", resp.StatusCode, resp.Header)
	}
	resp, _ = do(t, http.MethodGet, "http://"+addr+"/doc", nil, map[string]string{"Origin": "https://app.example.com", "Authorization": "Bearer tok"})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Access-Control-Expose-Headers") != "ETag, Ygo-State-Vector" || resp.Header.Get("Vary") == "" {
		t.Fatalf("GET %d %v", resp.StatusCode, resp.Header)
	}
	resp, _ = do(t, http.MethodGet, "http://"+addr+"/doc", nil, map[string]string{"Origin": "https://evil.example", "Authorization": "Bearer tok"})
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Access-Control-Allow-Origin") != "" || resp.Header.Get("Vary") == "" {
		t.Fatalf("foreign origin %d %v", resp.StatusCode, resp.Header)
	}
	// An Origin without a host (null) never matches, not even a request
	// without Host (HTTP/1.0).
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(conn, "GET /doc HTTP/1.0\r\nOrigin: null\r\nAuthorization: Bearer tok\r\n\r\n")
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	nullResp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	conn.Close()
	if err != nil || nullResp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("Origin null: %v %v", err, nullResp)
	}
	none, _ := start(t, noEnv, append(store(t), "-http-sync")...)
	resp, _ = do(t, http.MethodOptions, "http://"+none+"/doc", nil, pre)
	if resp.StatusCode == http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("CORS without -origins: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestParseConfig(t *testing.T) {
	env := func(v string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			if k == tokenEnv {
				return v, true
			}
			return "", false
		}
	}
	for _, tc := range []struct {
		name string
		args []string
		env  func(string) (string, bool)
		code int
		ok   bool
	}{
		{"help", []string{"-h"}, noEnv, 0, false},
		{"empty token flag", []string{"-http-sync", "-http-sync-token", ""}, noEnv, 2, false},
		{"empty token env", []string{"-http-sync", "-http-sync-read-only"}, env(""), 2, false},
		{"empty token env without -http-sync", []string{}, env(""), 0, true},
		{"token with a newline", []string{"-http-sync", "-http-sync-token", "tok\n"}, noEnv, 2, false},
		{"token with a space", []string{"-http-sync", "-http-sync-token", "a b"}, noEnv, 2, false},
		{"token not ASCII", []string{"-http-sync", "-http-sync-token", "pässword"}, noEnv, 2, false},
		{"token that is the next flag", []string{"-http-sync", "-http-sync-token", "-http-sync-read-only"}, noEnv, 2, false},
		{"origins empty", []string{"-origins", ""}, noEnv, 2, false},
		{"origins comma", []string{"-origins", ","}, noEnv, 2, false},
		{"origins blank", []string{"-origins", " "}, noEnv, 2, false},
		{"token without http-sync", []string{"-http-sync-token", "t"}, noEnv, 2, false},
		{"read-only without http-sync", []string{"-http-sync-read-only"}, noEnv, 2, false},
		{"http-sync in memory, writable, no token", []string{"-http-sync", "-max-docs", "1"}, noEnv, 2, false},
		{"http-sync in memory with a token", []string{"-http-sync", "-http-sync-token", "t"}, noEnv, 0, true},
		{"http-sync with a store on every interface, no token", []string{"-http-sync", "-store", "x.db"}, noEnv, 2, false},
		{"http-sync with a store on 0.0.0.0, no token", []string{"-addr", "0.0.0.0:8080", "-http-sync", "-store", "x.db"}, noEnv, 2, false},
		{"http-sync with a store on 127.0.0.1", []string{"-addr", "127.0.0.1:8080", "-http-sync", "-store", "x.db"}, noEnv, 0, true},
		{"http-sync with a store on localhost", []string{"-addr", "localhost:8080", "-http-sync", "-store", "x.db"}, noEnv, 0, true},
		{"http-sync with a store on ::1", []string{"-addr", "[::1]:8080", "-http-sync", "-store", "x.db"}, noEnv, 0, true},
		{"http-sync with a store and a token", []string{"-http-sync", "-store", "x.db", "-http-sync-token", "t"}, noEnv, 0, true},
		{"http-sync read-only on every interface", []string{"-http-sync", "-store", "x.db", "-http-sync-read-only"}, noEnv, 0, true},
		{"http-sync open on every interface", []string{"-http-sync", "-store", "x.db", "-http-sync-open"}, noEnv, 0, true},
		{"open with a token", []string{"-http-sync", "-store", "x.db", "-http-sync-open", "-http-sync-token", "t"}, noEnv, 2, false},
		{"open and read-only", []string{"-http-sync", "-store", "x.db", "-http-sync-open", "-http-sync-read-only"}, noEnv, 2, false},
		{"open without http-sync", []string{"-http-sync-open"}, noEnv, 2, false},
		{"open in memory", []string{"-http-sync", "-http-sync-open"}, noEnv, 2, false},
		{"http-sync in memory read-only", []string{"-http-sync", "-http-sync-read-only"}, noEnv, 0, true},
		{"bad log level", []string{"-log-level", "loud"}, noEnv, 2, false},
		{"bad log format", []string{"-log-format", "xml"}, noEnv, 2, false},
		{"bad origin", []string{"-origins", "[x"}, noEnv, 2, false},
		{"version without store", []string{"-version-interval", "1m"}, noEnv, 2, false},
		{"bad prefix", []string{"-path-prefix", "/a//b"}, noEnv, 2, false},
		{"extra argument", []string{"extra"}, noEnv, 2, false},
	} {
		var out bytes.Buffer
		_, code, ok := parseConfig(tc.args, &out, tc.env)
		if code != tc.code || ok != tc.ok {
			t.Errorf("%s: code %d ok %v, want %d %v\n%s", tc.name, code, ok, tc.code, tc.ok, out.String())
		}
	}
	cfg, _, _ := parseConfig([]string{"-http-sync"}, io.Discard, env("from-env"))
	if !cfg.tokenSet || cfg.token != "from-env" || cfg.docIdleTimeout != time.Minute {
		t.Errorf("env token and idle default: %+v", cfg)
	}
	cfg, _, _ = parseConfig([]string{"-http-sync", "-http-sync-token", "from-flag", "-doc-idle-timeout", "0"}, io.Discard, env("from-env"))
	if cfg.token != "from-flag" || cfg.docIdleTimeout != 0 {
		t.Errorf("the flag wins, an explicit 0 stays: %+v", cfg)
	}
}

// TestHelpAndUsage: -h exits 0 without the token from the environment, and
// the package doc's usage block names every flag.
func TestHelpAndUsage(t *testing.T) {
	restoreDefaults(t)
	var out syncBuffer
	if code := run(context.Background(), []string{"-h"}, &out, func(k string) (string, bool) { return "env-secret", k == tokenEnv }, nil); code != 0 {
		t.Fatalf("-h exited %d", code)
	}
	if strings.Contains(out.String(), "env-secret") {
		t.Fatal("-h printed the token")
	}
	flags := regexp.MustCompile(`(?m)^  -([a-z-]+)`).FindAllStringSubmatch(out.String(), -1)
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(src[:bytes.Index(src, []byte("package main"))])
	for _, f := range flags {
		if !strings.Contains(doc, "[-"+f[1]) {
			t.Errorf("the usage block lacks -%s", f[1])
		}
	}
	if len(flags) < 20 {
		t.Fatalf("%d flags in -h", len(flags))
	}
}

func TestNewLogger(t *testing.T) {
	var buf bytes.Buffer
	l, err := newLogger("json", "warn", &buf)
	if err != nil {
		t.Fatal(err)
	}
	l.Info("hidden")
	l.Warn("shown", "k", "v")
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil || line["msg"] != "shown" || line["k"] != "v" {
		t.Fatalf("%v %q", err, buf.String())
	}
	for _, bad := range [][2]string{{"xml", "info"}, {"text", "loud"}} {
		if _, err := newLogger(bad[0], bad[1], io.Discard); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

// TestLogBridgeAndErrorLog: the log package and http.Server's ErrorLog
// reach the handler, at Warn and Error, under -log-level warn.
func TestLogBridgeAndErrorLog(t *testing.T) {
	_, stderr := start(t, noEnv, "-log-level", "warn")
	log.Print("bridge-check")
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(stderr.String(), "bridge-check") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(stderr.String(), "level=WARN msg=bridge-check") {
		t.Fatalf("log bridge:\n%s", stderr)
	}
	var buf syncBuffer
	l, _ := newLogger("text", "info", &buf)
	newHTTPServer(nil, l).ErrorLog.Print("http: panic serving 1.2.3.4: boom")
	if !strings.Contains(buf.String(), "level=ERROR") || !strings.Contains(buf.String(), "boom") {
		t.Fatalf("ErrorLog: %q", buf.String())
	}
}

// TestUsageErrorDoesNotEchoTheToken: a boolean flag given a separate value
// stops the parse; the rest, a token included, is not printed.
func TestUsageErrorDoesNotEchoTheToken(t *testing.T) {
	restoreDefaults(t)
	var out syncBuffer
	if code := run(context.Background(), []string{"-http-sync", "true", "-http-sync-token", "s3cr3t"}, &out, noEnv, nil); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if strings.Contains(out.String(), "s3cr3t") {
		t.Fatalf("the token was printed: %s", out.String())
	}
}

// upgrade sends a WebSocket handshake from origin and returns the status.
func upgrade(t *testing.T, url, origin string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13",
		"Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ==", "Origin": origin,
	} {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close() // a 101's body is the open WebSocket
	return resp.StatusCode
}

// TestOriginsForWebSocket: without -origins any origin upgrades, as before;
// with it a foreign one is refused.
func TestOriginsForWebSocket(t *testing.T) {
	open, _ := start(t, noEnv)
	if code := upgrade(t, "http://"+open+"/doc", "https://evil.example"); code != http.StatusSwitchingProtocols {
		t.Fatalf("default: %d, want 101", code)
	}
	closed, _ := start(t, noEnv, "-origins", "app.example.com")
	if code := upgrade(t, "http://"+closed+"/doc", "https://evil.example"); code != http.StatusForbidden {
		t.Fatalf("-origins: foreign %d, want 403", code)
	}
	if code := upgrade(t, "http://"+closed+"/doc", "https://app.example.com"); code != http.StatusSwitchingProtocols {
		t.Fatalf("-origins: allowed %d, want 101", code)
	}
}

// TestReadOnlyHTTPLeavesWebSocketWritable: -http-sync-read-only refuses
// HTTP writes only.
func TestReadOnlyHTTPLeavesWebSocketWritable(t *testing.T) {
	addr, _ := start(t, noEnv, append(store(t), "-http-sync", "-http-sync-read-only")...)
	c, err := client.New(client.Options{URL: "ws://" + addr, DocName: "doc"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	arr := ygo.NewArray(c.Doc(), "items")
	txn := c.Doc().WriteTxn()
	arr.Push(txn, "from-ws")
	txn.Commit()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, body := do(t, http.MethodGet, "http://"+addr+"/doc", nil, nil)
		if slices.Contains(items(t, body), any("from-ws")) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("a WebSocket write did not reach the document under -http-sync-read-only")
}

func TestServerOptions(t *testing.T) {
	cfg, _, ok := parseConfig([]string{"-doc-idle-timeout", "3s", "-max-idle-docs", "7"}, io.Discard, noEnv)
	if !ok {
		t.Fatal("parse")
	}
	o := serverOptions(cfg, nil, slog.Default())
	if o.DocIdleTimeout != 3*time.Second || o.MaxIdleDocs != 7 || o.OnHTTPRequest != nil || len(o.OriginPatterns) != 1 || o.OriginPatterns[0] != "*" || o.ReadOnly != nil {
		t.Fatalf("%+v", o)
	}
}

// TestStalledRequestDoesNotHoldTheStop: a client that sends a POST's
// headers and stops, authorised or not, neither holds the stop past its
// budget nor costs the store's flush.
func TestStalledRequestDoesNotHoldTheStop(t *testing.T) {
	for _, auth := range []string{"", "Authorization: Bearer tok\r\n"} {
		restoreDefaults(t)
		stderr := &syncBuffer{}
		ctx, cancel := context.WithCancel(context.Background())
		ready := make(chan string, 1)
		done := make(chan int, 1)
		args := append(store(t), "-addr", "127.0.0.1:0", "-http-sync", "-http-sync-token", "tok")
		go func() { done <- run(ctx, args, stderr, noEnv, func(a string) { ready <- a }) }()
		addr := <-ready
		// A document resident, so the stop has something to flush.
		do(t, http.MethodPost, "http://"+addr+"/doc", update("x"), map[string]string{"Authorization": "Bearer tok"})
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "POST /doc HTTP/1.1\r\nHost: x\r\n%sContent-Type: application/octet-stream\r\nContent-Length: 2100\r\n\r\nabcde", auth)
		time.Sleep(200 * time.Millisecond)
		began := time.Now()
		cancel()
		code := <-done
		conn.Close()
		if code != 0 || time.Since(began) > 8*time.Second || strings.Contains(stderr.String(), "flush failed") {
			t.Fatalf("auth %q: exit %d after %v:\n%s", auth, code, time.Since(began), stderr)
		}
	}
}

// TestSlowClientsCut: a client that stalls in its headers, or in an HTTP
// sync body, is cut at its deadline.
func TestSlowClientsCut(t *testing.T) {
	setTimeouts(t, 200*time.Millisecond, 200*time.Millisecond)
	addr, _ := start(t, noEnv, append(store(t), "-http-sync")...)
	for name, req := range map[string]string{
		"headers": "POST /doc HTTP/1.1\r\nHost: x\r\n",
		"body":    "POST /doc HTTP/1.1\r\nHost: x\r\nContent-Type: application/octet-stream\r\nContent-Length: 2100\r\n\r\nabcde",
	} {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(conn, req)
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, err = io.ReadAll(conn)
		conn.Close()
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Fatalf("%s: the stalled request was not cut", name)
		}
	}
}

// TestBodyDeadlineCoversTheBodyOnly: a response downloaded slower than the
// body's stall timeout leaves the connection usable; a body sent slowly but
// steadily goes through; one that stalls gets 408 and a line; an
// unauthenticated request with a stalled body does not hold the stop.
func TestBodyDeadlineCoversTheBodyOnly(t *testing.T) {
	setTimeouts(t, readHeaderTimeout, 200*time.Millisecond)
	addr, logs := start(t, noEnv, append(store(t), "-http-sync", "-read-limit", "-1", "-log-level", "debug")...)

	// A body sent in pieces 100 ms apart, 600 ms in all.
	body := update("steady")
	pr, pw := io.Pipe()
	go func() {
		for i := 0; i < len(body); i += (len(body) + 5) / 6 {
			end := min(i+(len(body)+5)/6, len(body))
			_, _ = pw.Write(body[i:end])
			time.Sleep(100 * time.Millisecond)
		}
		pw.Close()
	}()
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/steady", pr)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.ContentLength = int64(len(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("steady POST: %v %v", err, resp)
	}
	resp.Body.Close()

	// A body that stalls.
	c2, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	fmt.Fprint(c2, "POST /doc HTTP/1.1\r\nHost: x\r\nContent-Type: application/octet-stream\r\nContent-Length: 2100\r\n\r\nabcde")
	_ = c2.SetReadDeadline(time.Now().Add(3 * time.Second))
	stalled, err := http.ReadResponse(bufio.NewReader(c2), nil)
	if err != nil || stalled.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("stalled POST: %v %v", err, stalled)
	}
	if !strings.Contains(logs.String(), "refused: request body stalled") {
		t.Fatalf("no line for the stalled body:\n%s", logs)
	}
}

// TestRefusedStalledRequestDoesNotHoldTheStop: an unauthenticated POST
// that stalls in its body is answered and cut at once, so the stop is
// short.
func TestRefusedStalledRequestDoesNotHoldTheStop(t *testing.T) {
	restoreDefaults(t)
	stderr := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan int, 1)
	args := append(store(t), "-addr", "127.0.0.1:0", "-http-sync", "-http-sync-token", "tok")
	go func() { done <- run(ctx, args, stderr, noEnv, func(a string) { ready <- a }) }()
	addr := <-ready
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "POST /doc HTTP/1.1\r\nHost: x\r\nContent-Type: application/octet-stream\r\nContent-Length: 2100\r\n\r\nabcde")
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("%v %v", err, resp)
	}
	began := time.Now()
	cancel()
	if code := <-done; code != 0 || time.Since(began) > 2*time.Second {
		t.Fatalf("exit %d after %v:\n%s", code, time.Since(began), stderr)
	}
}

// setTimeouts sets the deadlines for a test and restores them after its
// servers have stopped (registered before them, the cleanup runs last).
func setTimeouts(t *testing.T, header, stall time.Duration) {
	prevH, prevB := readHeaderTimeout, bodyStallTimeout
	readHeaderTimeout, bodyStallTimeout = header, stall
	t.Cleanup(func() { readHeaderTimeout, bodyStallTimeout = prevH, prevB })
}

// TestSlowResponseKeepsTheConnection: a response downloaded slower than the
// body's stall timeout, after a body was read, leaves the connection
// usable for the next request.
func TestSlowResponseKeepsTheConnection(t *testing.T) {
	setTimeouts(t, readHeaderTimeout, 20*time.Millisecond)
	addr, _ := start(t, noEnv, append(store(t), "-http-sync", "-read-limit", "-1")...)
	big := ygo.NewDoc()
	text := ygo.NewText(big, "t")
	txn := big.WriteTxn()
	text.Insert(txn, 0, strings.Repeat("x", 8<<20))
	txn.Commit()
	if resp, _ := do(t, http.MethodPost, "http://"+addr+"/big", ygo.EncodeStateAsUpdate(big), nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST big: %d", resp.StatusCode)
	}
	raw, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// The default buffers: 8 MB does not fit them, so the server is still
	// writing when the 20 ms stall timeout passes. (A small SO_RCVBUF makes
	// Linux stall the transfer on zero-window probes.)
	br := bufio.NewReaderSize(raw, 16<<10)
	small := update("more")
	// A GET (no body) and a push that pulls the whole document, both read
	// slowly; then the same connection serves a GET.
	for i, req := range []string{
		"GET /big HTTP/1.1\r\nHost: x\r\n\r\n",
		fmt.Sprintf("POST /big?sv= HTTP/1.1\r\nHost: x\r\nContent-Type: application/octet-stream\r\nContent-Length: %d\r\n\r\n%s", len(small), small),
		"GET /big HTTP/1.1\r\nHost: x\r\n\r\n",
	} {
		fmt.Fprint(raw, req)
		_ = raw.SetReadDeadline(time.Now().Add(20 * time.Second))
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d on one connection: %v %v", i, err, resp)
		}
		// Slow for the first 300 ms (well past the 20 ms stall timeout,
		// with the server blocked on the full buffers), then at full speed,
		// so the test stays short on any system.
		buf := make([]byte, 16<<10)
		began := time.Now()
		for {
			if _, err := resp.Body.Read(buf); err != nil {
				if err != io.EOF {
					t.Fatalf("request %d: the response ended with %v after %v", i, err, time.Since(began))
				}
				break
			}
			if i < 2 && time.Since(began) < 300*time.Millisecond {
				time.Sleep(time.Millisecond)
			}
		}
		resp.Body.Close()
		if i < 2 && time.Since(began) < 200*time.Millisecond {
			t.Fatalf("the download took %v, not past the timeout", time.Since(began))
		}
	}
}

func TestLoopbackAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		":8080": false, "0.0.0.0:8080": false, "[::]:8080": false, "192.168.1.2:8080": false, "example.com:80": false,
		"localhost.example.com:80": false, "notlocalhost:80": false, "[fe80::1]:80": false, "[fe80::1%lo0]:80": false,
		"127.0.0.1:8080": true, "127.1.2.3:0": true, "localhost:8080": true, "LOCALHOST:1": true, "[::1]:8080": true,
		"[::ffff:127.0.0.1]:80": true,
		"nonsense":              false,
	} {
		if got := loopbackAddr(addr); got != want {
			t.Errorf("%s: %v, want %v", addr, got, want)
		}
	}
}

func TestBoundLoopback(t *testing.T) {
	for addr, want := range map[net.Addr]bool{
		&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1}:  true,
		&net.TCPAddr{IP: net.ParseIP("::1"), Port: 1}:        true,
		&net.TCPAddr{IP: net.ParseIP("172.17.0.3"), Port: 1}: false,
		&net.TCPAddr{IP: net.IPv6zero, Port: 1}:              false,
		&net.UnixAddr{Name: "/tmp/x", Net: "unix"}:           false,
	} {
		if got := boundLoopback(addr); got != want {
			t.Errorf("%v: %v, want %v", addr, got, want)
		}
	}
}

// TestRefusalReasons: each refusal names its own reason, and none prints
// the -addr value (it can be a token shifted in by an unset variable).
func TestRefusalReasons(t *testing.T) {
	envTok := func(k string) (string, bool) { return "env-tok", k == tokenEnv }
	for _, tc := range []struct {
		name string
		args []string
		env  func(string) (string, bool)
		want string
	}{
		{"in memory on loopback", []string{"-addr", "127.0.0.1:8080", "-http-sync"}, noEnv, "without -store"},
		{"in memory with -http-sync-open", []string{"-http-sync", "-http-sync-open"}, noEnv, "without -store"},
		{"public, no token", []string{"-http-sync", "-store", "x.db"}, noEnv, "non-loopback -addr"},
		{"open with the environment's token", []string{"-http-sync", "-store", "x.db", "-http-sync-open"}, envTok, "-http-sync-open is for writes without a token"},
		{"addr holding a token", []string{"-addr", "-http-sync-token=s3cr3t", "-http-sync", "-store", "x.db"}, noEnv, "non-loopback -addr"},
	} {
		var out bytes.Buffer
		_, code, ok := parseConfig(tc.args, &out, tc.env)
		if ok || code != 2 || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s: code %d ok %v, want a refusal naming %q:\n%s", tc.name, code, ok, tc.want, out.String())
		}
		if strings.Contains(out.String(), "s3cr3t") {
			t.Errorf("%s: printed the -addr value", tc.name)
		}
	}
	// localhost binds the loopback interface here and starts.
	addr, logs := start(t, noEnv, append(store(t), "-http-sync")...)
	_ = addr
	if !strings.Contains(logs.String(), "open on a loopback address") {
		t.Errorf("no loopback warning:\n%s", logs)
	}
	_, openLogs := start(t, noEnv, append(store(t), "-http-sync", "-http-sync-open")...)
	if !strings.Contains(openLogs.String(), "-http-sync-open") || strings.Contains(openLogs.String(), "set -http-sync-token") {
		t.Errorf("open warning:\n%s", openLogs)
	}
	_, roLogs := start(t, noEnv, append(store(t), "-http-sync", "-http-sync-read-only")...)
	if !strings.Contains(roLogs.String(), "reads are open") || strings.Contains(roLogs.String(), "read and write") {
		t.Errorf("read-only warning:\n%s", roLogs)
	}
}

// elsewhere is a loopback listener that reports another address, as one
// bound through a hosts file mapping localhost elsewhere would.
type elsewhere struct{ net.Listener }

func (elsewhere) Addr() net.Addr { return &net.TCPAddr{IP: net.ParseIP("172.17.0.3"), Port: 8080} }

// TestBoundAddressDecides: a name that passes as loopback but binds another
// address is refused before serving.
func TestBoundAddressDecides(t *testing.T) {
	restoreDefaults(t)
	prev := listen
	listen = func(network, addr string) (net.Listener, error) {
		ln, err := net.Listen(network, "127.0.0.1:0")
		return elsewhere{ln}, err
	}
	t.Cleanup(func() { listen = prev })
	var out syncBuffer
	// Bounded: a server that does not refuse serves until the context ends.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	code := run(ctx, append(store(t), "-addr", "localhost:8080", "-http-sync"), &out, noEnv, nil)
	if code != 2 || !strings.Contains(out.String(), "refusing to serve") {
		t.Fatalf("exit %d:\n%s", code, out.String())
	}
}
