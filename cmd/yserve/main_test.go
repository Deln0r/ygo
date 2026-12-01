package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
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
			for !(c.Synced() && slices.Contains(arr.ToSlice(), any("from-http"))) && time.Now().Before(deadline) {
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
	addr, _ := start(t, noEnv, "-http-sync", "-max-docs", "16", "-http-sync-token", "right")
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

	ro, _ := start(t, noEnv, "-http-sync", "-http-sync-read-only")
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
	addr, _ := start(t, noEnv, "-http-sync", "-max-docs", "16", "-path-prefix", "/ws/")
	resp, _ := do(t, http.MethodGet, "http://"+addr+"/ws/doc", nil, map[string]string{"Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ==", "Sec-WebSocket-Version": "13"})
	if resp.StatusCode == http.StatusOK {
		t.Fatal("a WebSocket request without Upgrade was served as HTTP sync")
	}
	if resp, _ := do(t, http.MethodGet, "http://"+addr+"/ws", nil, nil); resp.StatusCode == http.StatusOK {
		t.Fatal("the bare prefix served a document over HTTP")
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
	addr, _ := start(t, noEnv, "-http-sync", "-max-docs", "16", "-origins", "app.example.com")
	pre := map[string]string{"Origin": "https://app.example.com", "Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": "content-type,authorization"}
	resp, _ := do(t, http.MethodOptions, "http://"+addr+"/doc", nil, pre)
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" ||
		!strings.Contains(resp.Header.Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Fatalf("preflight %d %v", resp.StatusCode, resp.Header)
	}
	resp, _ = do(t, http.MethodGet, "http://"+addr+"/doc", nil, map[string]string{"Origin": "https://app.example.com"})
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Access-Control-Expose-Headers"), "Ygo-State-Vector") {
		t.Fatalf("GET %d %v", resp.StatusCode, resp.Header)
	}
	resp, _ = do(t, http.MethodGet, "http://"+addr+"/doc", nil, map[string]string{"Origin": "https://evil.example"})
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("foreign origin %d %v", resp.StatusCode, resp.Header)
	}
	none, _ := start(t, noEnv, "-http-sync", "-max-docs", "16")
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
		{"empty token flag", []string{"-http-sync", "-max-docs", "1", "-http-sync-token", ""}, noEnv, 2, false},
		{"empty token env", []string{"-http-sync", "-max-docs", "1"}, env(""), 2, false},
		{"token without http-sync", []string{"-http-sync-token", "t"}, noEnv, 2, false},
		{"read-only without http-sync", []string{"-http-sync-read-only"}, noEnv, 2, false},
		{"http-sync in memory, writable, no cap", []string{"-http-sync"}, noEnv, 2, false},
		{"http-sync in memory with a cap", []string{"-http-sync", "-max-docs", "1"}, noEnv, 0, true},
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
	cfg, _, _ := parseConfig([]string{"-http-sync", "-max-docs", "1"}, io.Discard, env("from-env"))
	if !cfg.tokenSet || cfg.token != "from-env" || cfg.docIdleTimeout != time.Minute {
		t.Errorf("env token and idle default: %+v", cfg)
	}
	cfg, _, _ = parseConfig([]string{"-http-sync", "-max-docs", "1", "-http-sync-token", "from-flag", "-doc-idle-timeout", "0"}, io.Discard, env("from-env"))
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
