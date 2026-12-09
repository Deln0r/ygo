package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/client"
	"github.com/Deln0r/ygo/server/webhook"
)

// hookReceiver records the webhook requests yserve sends.
type hookReceiver struct {
	*httptest.Server
	mu    sync.Mutex
	got   []hookRequest
	block chan struct{} // when set, change requests wait for it
}

type hookRequest struct {
	Event   string
	Body    []byte
	Sig     string
	RawPath string
}

func newHookReceiver(t *testing.T, answer func(event string) (string, string)) *hookReceiver {
	t.Helper()
	r := &hookReceiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var env struct {
			Event string `json:"event"`
		}
		_ = json.Unmarshal(body, &env)
		r.mu.Lock()
		r.got = append(r.got, hookRequest{env.Event, body, req.Header.Get(webhook.SignatureHeader), req.URL.RequestURI()})
		block := r.block
		r.mu.Unlock()
		if env.Event == "change" && block != nil {
			select {
			case <-block:
			case <-req.Context().Done():
			}
		}
		if answer != nil {
			ctype, out := answer(env.Event)
			if ctype != "" {
				rw.Header().Set("Content-Type", ctype)
			}
			_, _ = io.WriteString(rw, out)
		}
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *hookReceiver) events(event string) []hookRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []hookRequest
	for _, g := range r.got {
		if g.Event == event {
			out = append(out, g)
		}
	}
	return out
}

func (r *hookReceiver) wait(t *testing.T, event string) hookRequest {
	t.Helper()
	return r.waitFor(t, event, "")
}

// waitFor waits for a request of event whose body holds text.
func (r *hookReceiver) waitFor(t *testing.T, event, text string) hookRequest {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, g := range r.events(event) {
			if strings.Contains(string(g.Body), text) {
				return g
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no %s request holding %q", event, text)
	return hookRequest{}
}

func envOf(kv map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := kv[k]
		return v, ok
	}
}

// startCtl is start with the stop in the test's hands: stop cancels run,
// waits for it within limit, and returns its exit code (-1 when it did
// not return).
func startCtl(t *testing.T, env func(string) (string, bool), args ...string) (addr string, stderr *syncBuffer, stop func(limit time.Duration) int) {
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
	stopped := false
	stop = func(limit time.Duration) int {
		stopped = true
		cancel()
		select {
		case code := <-done:
			return code
		case <-time.After(limit):
			return -1
		}
	}
	t.Cleanup(func() {
		if !stopped {
			stop(15 * time.Second)
		}
	})
	return addr, stderr, stop
}

// writeParagraph adds a paragraph holding text to the client's "default"
// XML fragment, which a change request carries as ProseMirror JSON.
func writeParagraph(c *client.Client, text string) {
	txn := c.Doc().WriteTxn()
	f := ygo.XmlFragmentIn(txn, "default")
	p := f.InsertXmlElement(txn, f.Length(), "paragraph")
	x := p.InsertXmlText(txn, 0)
	_ = x.Insert(txn, 0, text)
	txn.Commit()
}

func connect(t *testing.T, addr, docName string) *client.Client {
	t.Helper()
	c, err := client.New(client.Options{URL: "ws://" + addr, DocName: docName})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !c.Synced() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	return c
}

// TestWebhookFlagsRefused: every misuse of the webhook flags is a usage
// error naming the flag, and no message echoes the URL or its secret.
func TestWebhookFlagsRefused(t *testing.T) {
	const tok = "tok8675309"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-webhook-events", "connect"}, "-webhook-events needs -webhook-url"},
		{[]string{"-webhook-retries", "0"}, "-webhook-retries needs -webhook-url"},
		{[]string{"-webhook-request-headers=false"}, "-webhook-request-headers needs -webhook-url"},
		{[]string{"-webhook-close-timeout", "5s"}, "-webhook-close-timeout needs -webhook-url"},
		{[]string{"-webhook-url", "ftp://h/" + tok}, "must be an http or https URL"},
		{[]string{"-webhook-url", "https://user:" + tok + "@h/"}, "holds a user name or password"},
		{[]string{"-webhook-url", "https://h/?t=" + tok, "-webhook-events", "change,,connect"}, "empty item"},
		{[]string{"-webhook-url", "https://h/?t=" + tok, "-webhook-events", "change,change"}, "names an event twice"},
		{[]string{"-webhook-url", "https://h/?t=" + tok, "-webhook-events", "https://h/" + tok}, "names an unknown event"},
		// The flag package's own errors quote the argument.
		{[]string{"---webhook-url=https://h/" + tok}, "the flags do not parse"},
		{[]string{"-webhook-timeout", "-webhook-url=https://h/" + tok}, "-webhook-timeout has an invalid value"},
		{[]string{"-webhook-request-headers=https://h/" + tok}, "-webhook-request-headers has an invalid value"},
		{[]string{"-no-such=https://h/" + tok}, "an argument is not a flag"},
		{[]string{"-" + tok}, "an argument is not a flag"},
		{[]string{"-log-level", "https://h/" + tok}, "-log-level: use debug"},
		{[]string{"-log-format", "https://h/" + tok}, "-log-format: use text or json"},
		{[]string{"-origins", "https://h/[" + tok}, "-origins names a pattern that is not valid"},
		{[]string{"-path-prefix", "/a b/" + tok}, "-path-prefix: give a plain path"},
		{[]string{"-webhook-url", "https://h/?t=" + tok, "-webhook-debounce-max-wait", "-1s"}, "-webhook-debounce-max-wait is negative"},
		{[]string{"-webhook-url", "https://h/?t=" + tok, "-webhook-timeout", "-1s"}, "-webhook-timeout is negative"},
		{[]string{"-webhook-url", "https://h/?t=" + tok, "-webhook-retries", "-2"}, "-webhook-retries is below -1"},
		{[]string{"-webhook-url", "https://h/?t=" + tok, "-webhook-close-timeout", "0s"}, "-webhook-close-timeout must be positive"},
	} {
		var out syncBuffer
		_, code, ok := parseConfig(tc.args, &out, noEnv)
		if ok || code != 2 || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%v: code %d ok %v, output %q, want %q", tc.args, code, ok, out.String(), tc.want)
		}
		if strings.Contains(out.String(), tok) {
			t.Errorf("%v: the output echoes the secret: %q", tc.args, out.String())
		}
	}
}

// TestWebhookSecretFromEnvOnly: the signature key is read from
// YSERVE_WEBHOOK_SECRET with -webhook-url, and only then (not for -h);
// request headers are off unless asked for.
func TestWebhookSecretFromEnvOnly(t *testing.T) {
	var reads []string
	env := func(k string) (string, bool) {
		reads = append(reads, k)
		return envOf(map[string]string{secretEnv: "k3y"})(k)
	}
	for _, args := range [][]string{nil, {"-h"}, {"-http-sync", "-store", "x.db"}} {
		reads = nil
		cfg, _, _ := parseConfig(args, io.Discard, env)
		if slices.Contains(reads, secretEnv) || cfg.webhook != nil {
			t.Fatalf("%v: %s read %v, webhook %+v", args, secretEnv, reads, cfg.webhook)
		}
	}
	cfg, _, ok := parseConfig([]string{"-webhook-url", "https://h/hook"}, io.Discard, env)
	if !ok || cfg.webhook == nil || cfg.webhook.Secret != "k3y" || !cfg.webhook.NoRequestHeaders || len(cfg.webhook.Events) != 1 || cfg.webhook.Events[0] != webhook.Change {
		t.Fatalf("with -webhook-url: ok %v webhook %+v", ok, cfg.webhook)
	}
	cfg, _, ok = parseConfig([]string{"-webhook-url", "https://h/hook", "-webhook-request-headers", "-webhook-retries", "-1",
		"-webhook-debounce", "3s", "-webhook-debounce-max-wait", "7s", "-webhook-timeout", "11s", "-webhook-close-timeout", "13s",
		"-webhook-events", "connect, create"}, io.Discard, noEnv)
	if !ok {
		t.Fatal("refused")
	}
	w := cfg.webhook
	if w.NoRequestHeaders || w.Secret != "" || w.Retries != -1 || w.Debounce != 3*time.Second || w.DebounceMaxWait != 7*time.Second ||
		w.Timeout != 11*time.Second || cfg.webhookCloseTimeout != 13*time.Second || len(w.Events) != 2 || w.Events[0] != webhook.Connect || w.Events[1] != webhook.Create {
		t.Fatalf("flags not mapped: %+v, close timeout %v", w, cfg.webhookCloseTimeout)
	}
}

// TestWebhookRequestHeaders: a client's Cookie and Authorization stay out
// of the payloads by default, and are sent with -webhook-request-headers.
func TestWebhookRequestHeaders(t *testing.T) {
	for _, on := range []bool{false, true} {
		rcv := newHookReceiver(t, nil)
		args := []string{"-webhook-url", rcv.URL, "-webhook-events", "connect"}
		if on {
			args = append(args, "-webhook-request-headers")
		}
		addr, _, _ := startCtl(t, noEnv, args...)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		ws, _, err := websocket.Dial(ctx, "ws://"+addr+"/room", &websocket.DialOptions{HTTPHeader: http.Header{
			"Cookie":        {"session=cookie8675309"},
			"Authorization": {"Bearer auth8675309"},
		}})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		con := rcv.wait(t, "connect")
		ws.CloseNow()
		cancel()
		var body struct {
			Payload struct {
				RequestHeaders map[string]any `json:"requestHeaders"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(con.Body, &body); err != nil {
			t.Fatal(err)
		}
		h := body.Payload.RequestHeaders
		cookie, _ := h["cookie"].(string)
		auth, _ := h["authorization"].(string)
		switch {
		case !on && (len(h) != 0 || strings.Contains(string(con.Body), "8675309")):
			t.Errorf("headers off: the payload carries %v", h)
		case on && (cookie != "session=cookie8675309" || auth != "Bearer auth8675309"):
			t.Errorf("headers on: cookie %q authorization %q in %v", cookie, auth, h)
		}
	}
}

// TestWebhookLive: a client's visit reaches the receiver as connect,
// create (whose answer seeds a root the client then holds), change and
// disconnect requests, signed with the env secret; the log names the
// receiver by origin only.
func TestWebhookLive(t *testing.T) {
	for _, headers := range []bool{false, true} {
		name := "no request headers"
		if headers {
			name = "request headers"
		}
		t.Run(name, func(t *testing.T) {
			rcv := newHookReceiver(t, func(event string) (string, string) {
				if event == "create" {
					return "application/json", `{"title":{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"seeded"}]}]}}`
				}
				return "", ""
			})
			args := []string{"-webhook-url", rcv.URL + "/hook?token=tok8675309", "-webhook-events", "change,connect,disconnect,create", "-webhook-debounce", "-1ns", "-webhook-retries", "-1"}
			if headers {
				args = append(args, "-webhook-request-headers")
			}
			addr, stderr, stop := startCtl(t, envOf(map[string]string{secretEnv: "s3cr3t"}), args...)
			c := connect(t, addr, "room")
			con := rcv.wait(t, "connect")
			rcv.wait(t, "create")
			deadline := time.Now().Add(5 * time.Second)
			for !strings.Contains(string(ygo.EncodeStateAsUpdate(c.Doc())), "seeded") && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if !strings.Contains(string(ygo.EncodeStateAsUpdate(c.Doc())), "seeded") {
				t.Error("the create answer did not seed the client's document")
			}
			// The seed itself was reported as a change; then the client's.
			writeParagraph(c, "hello")
			ch := rcv.waitFor(t, "change", "hello")
			c.Close()
			dis := rcv.wait(t, "disconnect")
			for _, r := range []hookRequest{con, ch, dis} {
				if !webhook.VerifySignature(r.Body, "s3cr3t", r.Sig) {
					t.Errorf("%s request not signed with the env secret", r.Event)
				}
				if r.RawPath != "/hook?token=tok8675309" {
					t.Errorf("%s request to %q", r.Event, r.RawPath)
				}
			}
			if code := stop(15 * time.Second); code != 0 {
				t.Errorf("exit code %d", code)
			}
			out := stderr.String()
			if strings.Contains(out, "tok8675309") || strings.Contains(out, "s3cr3t") {
				t.Errorf("the log holds the URL's token or the secret:\n%s", out)
			}
			if !strings.Contains(out, "receiver="+rcv.URL+" ") || !strings.Contains(out, "secret_configured=true") {
				t.Errorf("no webhook start line:\n%s", out)
			}
		})
	}
}

// TestWebhookEmptySecret: without the env secret requests are signed with
// an empty key, and the start says the receiver cannot authenticate them.
func TestWebhookEmptySecret(t *testing.T) {
	rcv := newHookReceiver(t, nil)
	addr, stderr, _ := startCtl(t, noEnv, "-webhook-url", rcv.URL, "-webhook-debounce", "-1ns")
	c := connect(t, addr, "room")
	defer c.Close()
	writeParagraph(c, "x")
	ch := rcv.wait(t, "change")
	if !webhook.VerifySignature(ch.Body, "", ch.Sig) {
		t.Error("not signed with the empty key")
	}
	if !strings.Contains(stderr.String(), "signed with an empty key") || !strings.Contains(stderr.String(), "secret_configured=false") {
		t.Errorf("log:\n%s", stderr)
	}
}

// TestWebhookShutdownSendsDebounced: a change still waiting for its
// debounce at shutdown is sent before run returns, with exit code 0.
func TestWebhookShutdownSendsDebounced(t *testing.T) {
	reported := make(chan struct{}, 16)
	changeReported = func() { reported <- struct{}{} }
	t.Cleanup(func() { changeReported = nil })
	rcv := newHookReceiver(t, nil)
	addr, _, stop := startCtl(t, noEnv, "-webhook-url", rcv.URL, "-webhook-debounce", "1h", "-webhook-debounce-max-wait", "1h")
	c := connect(t, addr, "room")
	defer c.Close()
	writeParagraph(c, "late")
	select {
	case <-reported: // the webhook took the change: it waits in the debounce
	case <-time.After(5 * time.Second):
		t.Fatal("the change was never reported to the webhook")
	}
	if n := len(rcv.events("change")); n != 0 {
		t.Fatalf("%d change requests before the debounce ended", n)
	}
	if code := stop(15 * time.Second); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if got := rcv.events("change"); len(got) != 1 || !strings.Contains(string(got[0].Body), "late") {
		t.Fatalf("change requests at shutdown: %d", len(got))
	}
}

// TestWebhookCloseTimeout: a request in flight to a receiver that does not
// answer holds the shutdown for -webhook-close-timeout and no longer (two
// values, so no fixed wait passes both); the exit code is 1 and the log
// says what was cut.
func TestWebhookCloseTimeout(t *testing.T) {
	for _, limit := range []time.Duration{300 * time.Millisecond, 1500 * time.Millisecond} {
		rcv := newHookReceiver(t, nil)
		rcv.block = make(chan struct{})
		addr, stderr, stop := startCtl(t, noEnv, "-webhook-url", rcv.URL, "-webhook-debounce", "-1ns", "-webhook-timeout", "1h", "-webhook-close-timeout", limit.String())
		c := connect(t, addr, "room")
		writeParagraph(c, "stuck")
		rcv.waitFor(t, "change", "stuck") // in flight, and held
		start := time.Now()
		code := stop(10 * time.Second)
		took := time.Since(start)
		c.Close()
		close(rcv.block)
		if code != 1 {
			t.Fatalf("-webhook-close-timeout %v: exit code %d, want 1", limit, code)
		}
		if took < limit-50*time.Millisecond || took > limit+600*time.Millisecond {
			t.Errorf("-webhook-close-timeout %v: shutdown took %v", limit, took)
		}
		if !strings.Contains(stderr.String(), "webhook close") {
			t.Errorf("log:\n%s", stderr)
		}
	}
}

// TestWebhookEarlyExit: a listen failure with a webhook configured exits 1
// promptly, and the webhook is closed.
func TestWebhookEarlyExit(t *testing.T) {
	restoreDefaults(t)
	var closed atomic.Int32
	prev := webhookClosed
	webhookClosed = func() { closed.Add(1) }
	t.Cleanup(func() { webhookClosed = prev })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var stderr syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- run(context.Background(), []string{"-addr", ln.Addr().String(), "-webhook-url", "http://127.0.0.1:1/hook"}, &stderr, noEnv, nil)
	}()
	select {
	case code := <-done:
		if code != 1 {
			t.Fatalf("exit code %d:\n%s", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after the listen failure")
	}
	if closed.Load() != 1 {
		t.Errorf("the webhook was closed %d times", closed.Load())
	}
}

// fakeAddrListener reports a non-loopback address, as when localhost
// resolves elsewhere.
type fakeAddrListener struct{ net.Listener }

func (l fakeAddrListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 8080}
}

// TestWebhookLoopbackRefusal: the refusal of writable HTTP sync without a
// token on a socket that is not loopback exits 2 and closes the webhook.
func TestWebhookLoopbackRefusal(t *testing.T) {
	restoreDefaults(t)
	var closed atomic.Int32
	prevClosed, prevListen := webhookClosed, listen
	webhookClosed = func() { closed.Add(1) }
	listen = func(network, addr string) (net.Listener, error) {
		ln, err := prevListen(network, addr)
		if err != nil {
			return nil, err
		}
		return fakeAddrListener{ln}, nil
	}
	t.Cleanup(func() { webhookClosed, listen = prevClosed, prevListen })
	var stderr syncBuffer
	code := run(context.Background(), []string{"-addr", "127.0.0.1:0", "-http-sync", "-store", filepath.Join(t.TempDir(), "y.db"), "-webhook-url", "http://127.0.0.1:1/hook"}, &stderr, noEnv, nil)
	if code != 2 || !strings.Contains(stderr.String(), "refusing to serve") {
		t.Fatalf("exit code %d:\n%s", code, stderr.String())
	}
	if closed.Load() != 1 {
		t.Errorf("the webhook was closed %d times", closed.Load())
	}
}

// TestWebhookShutdownSendsDisconnects: a client still connected at
// shutdown is closed with 1001 and its disconnect request reaches the
// receiver before yserve returns, with exit code 0.
func TestWebhookShutdownSendsDisconnects(t *testing.T) {
	rcv := newHookReceiver(t, nil)
	addr, _, stop := startCtl(t, noEnv, "-webhook-url", rcv.URL, "-webhook-events", "connect,disconnect")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+addr+"/room", nil)
	if err != nil {
		t.Fatal(err)
	}
	rcv.wait(t, "connect")
	closed := make(chan websocket.StatusCode, 1)
	go func() {
		for {
			if _, _, err := ws.Read(ctx); err != nil {
				closed <- websocket.CloseStatus(err)
				return
			}
		}
	}()
	if code := stop(15 * time.Second); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if n := len(rcv.events("disconnect")); n != 1 {
		t.Errorf("%d disconnect requests at shutdown, want 1", n)
	}
	if c := <-closed; c != websocket.StatusGoingAway {
		t.Errorf("the client was closed with %v, want 1001", c)
	}
}
