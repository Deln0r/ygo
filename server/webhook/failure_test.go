package webhook

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/server"
)

// sentinel stands for a credential in the receiver's URL.
const sentinel = "s3cr3tSENTINEL"

// leakLogger writes every record both as text and as JSON into one buffer.
type leakLogger struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *leakLogger) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *leakLogger) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *leakLogger) logger() *slog.Logger {
	return slog.New(teeHandler{slog.NewTextHandler(l, nil), slog.NewJSONHandler(l, nil)})
}

type teeHandler []slog.Handler

func (h teeHandler) Enabled(ctx context.Context, lv slog.Level) bool { return h[0].Enabled(ctx, lv) }
func (h teeHandler) Handle(ctx context.Context, r slog.Record) error {
	for _, x := range h {
		if err := x.Handle(ctx, r.Clone()); err != nil {
			return err
		}
	}
	return nil
}
func (h teeHandler) WithAttrs(as []slog.Attr) slog.Handler {
	out := make(teeHandler, len(h))
	for i, x := range h {
		out[i] = x.WithAttrs(as)
	}
	return out
}
func (h teeHandler) WithGroup(g string) slog.Handler {
	out := make(teeHandler, len(h))
	for i, x := range h {
		out[i] = x.WithGroup(g)
	}
	return out
}

// chainText is the text of err and of every error its Unwrap chain holds.
func chainText(err error) string {
	var b strings.Builder
	var walk func(error)
	walk = func(e error) {
		if e == nil {
			return
		}
		b.WriteString(e.Error())
		b.WriteByte('\n')
		switch u := e.(type) {
		case interface{ Unwrap() error }:
			walk(u.Unwrap())
		case interface{ Unwrap() []error }:
			for _, x := range u.Unwrap() {
				walk(x)
			}
		}
	}
	walk(err)
	return b.String()
}

// secretURL is base with the sentinel in its userinfo, path and query.
func secretURL(base string) string {
	return strings.Replace(base, "://", "://user:"+sentinel+"@", 1) + "/hook/" + sentinel + "?token=" + sentinel
}

// closedAddr is an address nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("custom transport failed for https://x/" + sentinel)
}

// failingBody is an answer whose body fails to read with the sentinel in
// the error.
type failingBody struct{}

func (failingBody) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(sentinelReader{}), Request: r}, nil
}

type sentinelReader struct{}

func (sentinelReader) Read([]byte) (int, error) {
	return 0, errors.New("body failed at https://x/" + sentinel)
}

// TestRequestErrors_NoURL: a receiver URL holding a credential (userinfo,
// path, query) shows in no error the webhook returns, at any depth of its
// chain, and in no log line, text or JSON, whatever way the request fails.
func TestRequestErrors_NoURL(t *testing.T) {
	if _, err := New(Config{URL: "ftp://user:" + sentinel + "@x/" + sentinel + "?t=" + sentinel}); err == nil || strings.Contains(chainText(err), sentinel) {
		t.Fatalf("New's error %q", chainText(err))
	}
	slow := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slow.Close()
	status500 := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { rw.WriteHeader(500) }))
	defer status500.Close()
	dead := closedAddr(t)
	redirect := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Location", dead+"/"+sentinel+"?token="+sentinel)
		rw.WriteHeader(http.StatusFound)
	}))
	defer redirect.Close()
	badLocation := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Location", "http://[::1%"+sentinel)
		rw.WriteHeader(http.StatusFound)
	}))
	defer badLocation.Close()
	loop := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, r.URL.String(), http.StatusFound)
	}))
	defer loop.Close()
	shortBody := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Length", "100")
		rw.WriteHeader(200)
		_, _ = rw.Write([]byte("{"))
		if hj, ok := rw.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				conn.Close()
			}
		}
	}))
	defer shortBody.Close()
	untrusted := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {}))
	defer untrusted.Close()
	tls13 := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {}))
	tls13.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	tls13.StartTLS()
	defer tls13.Close()
	tls12Only := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MaxVersion: tls.VersionTLS12, InsecureSkipVerify: true}}}
	cases := []struct {
		name, base string
		client     *http.Client
		answer     bool
		timeout    time.Duration
		kind       string
	}{
		{name: "refused", base: dead, kind: failRefused},
		{name: "timeout", base: slow.URL, timeout: 50 * time.Millisecond, kind: failTimeout},
		{name: "redirect to a URL with the credential", base: redirect.URL, kind: failRefused},
		{name: "malformed Location", base: badLocation.URL, kind: failRequest},
		{name: "redirect loop", base: loop.URL, kind: failRedirects},
		{name: "custom client", base: "https://example.invalid", client: &http.Client{Transport: failingTransport{}}, kind: failRequest},
		{name: "answer cut short", base: shortBody.URL, answer: true, kind: failAnswerRead},
		{name: "certificate not trusted", base: untrusted.URL, kind: failTLS},
		{name: "TLS version refused by the receiver", base: tls13.URL, client: tls12Only, kind: failTLS},
		{name: "answer read error quoting the credential", base: "https://example.invalid", client: &http.Client{Transport: failingBody{}}, answer: true, kind: failAnswerRead},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var logs leakLogger
			w, err := New(Config{URL: secretURL(c.base), Client: c.client, Timeout: c.timeout, Logger: logs.logger(), Events: []Event{Connect, Create}})
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close(context.Background())
			_, _, _, err = w.post(context.Background(), []byte("{}"), "", c.answer)
			if err == nil {
				t.Fatal("no error")
			}
			if txt := chainText(err); strings.Contains(txt, sentinel) || txt != "webhook: "+c.kind+"\n" {
				t.Errorf("post's error chain %q, want only %q", txt, "webhook: "+c.kind)
			}
			if c.kind == failTimeout && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("a timed-out request's error is not context.DeadlineExceeded to errors.Is")
			}
			// The connect refusal returned to the server, and its log line.
			_, err = w.connect(server.ConnectInfo{DocName: "doc"})
			if !errors.Is(err, ErrForbidden) || strings.Contains(chainText(err), sentinel) {
				t.Errorf("connect's error chain %q", chainText(err))
			}
			// create's log line.
			if seeds := w.create(context.Background(), server.SeedInfo{DocName: "doc"}); seeds != nil {
				t.Errorf("create seeded %v", seeds)
			}
			out := logs.String()
			if !strings.Contains(out, "webhook refused a connection") || !strings.Contains(out, "webhook request failed") {
				t.Fatalf("missing log lines:\n%s", out)
			}
			if strings.Contains(out, sentinel) {
				t.Errorf("the credential is in the log:\n%s", out)
			}
		})
	}
	// A number too large for float64: the decoder's error quotes it.
	const numSentinel = "86753098675309"
	for _, a := range []struct {
		name, ctype, body, secret string
		status                    int
	}{
		{"status 500", "", "", sentinel, 500},
		{"connect answer not JSON, quoting a secret", "application/json", "1e" + numSentinel, numSentinel, 200},
		{"create answer not JSON", "application/json", `{"` + sentinel, sentinel, 200},
	} {
		t.Run(a.name, func(t *testing.T) {
			hs := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				if a.ctype != "" {
					rw.Header().Set("Content-Type", a.ctype)
				}
				rw.WriteHeader(a.status)
				_, _ = io.WriteString(rw, a.body)
			}))
			defer hs.Close()
			var logs leakLogger
			w, _ := New(Config{URL: secretURL(hs.URL), Logger: logs.logger(), Events: []Event{Connect, Create}})
			defer w.Close(context.Background())
			_, err := w.connect(server.ConnectInfo{DocName: "doc"})
			if !errors.Is(err, ErrForbidden) || strings.Contains(chainText(err), sentinel) || strings.Contains(chainText(err), a.secret) {
				t.Errorf("connect's error chain %q", chainText(err))
			}
			_ = w.create(context.Background(), server.SeedInfo{DocName: "doc"})
			out := logs.String()
			if !strings.Contains(out, "webhook refused a connection") || strings.Contains(out, sentinel) || strings.Contains(out, a.secret) {
				t.Errorf("log:\n%s", out)
			}
			if a.name == "create answer not JSON" && !strings.Contains(out, "the create answer is not JSON") {
				t.Errorf("no create failure line:\n%s", out)
			}
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		w, _ := New(Config{URL: secretURL(slow.URL)})
		defer w.Close(context.Background())
		_, _, _, err := w.post(ctx, []byte("{}"), "", false)
		if !errors.Is(err, context.Canceled) || chainText(err) != "webhook: "+failCancelled+"\n" {
			t.Errorf("cancelled post: %q", chainText(err))
		}
	})
}

// TestRequestErrors_DeliveryAndShutdownLogs: a change request that fails,
// and one cancelled when Close gives up, log their failure without the
// credential, text and JSON.
func TestRequestErrors_DeliveryAndShutdownLogs(t *testing.T) {
	for _, c := range []struct {
		name      string
		slow      bool
		status500 bool
	}{{"refused", false, false}, {"cancelled by Close", true, false}, {"answered 500", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			base := closedAddr(t)
			started := make(chan struct{}, 1)
			if c.slow {
				hs := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
					// Read first: net/http notices a client that went away
					// (and ends r.Context()) only once the body is read.
					_, _ = io.Copy(io.Discard, r.Body)
					select {
					case started <- struct{}{}:
					default:
					}
					<-r.Context().Done()
				}))
				defer hs.Close()
				base = hs.URL
			}
			if c.status500 {
				hs := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					rw.WriteHeader(500)
				}))
				defer hs.Close()
				base = hs.URL
			}
			var logs leakLogger
			w, err := New(Config{URL: secretURL(base), Logger: logs.logger(), Debounce: -1, Retries: -1})
			if err != nil {
				t.Fatal(err)
			}
			s := server.New(w.Options(server.Options{}))
			hs := httptest.NewServer(s.Handler())
			defer hs.Close()
			cl := dial(t, "ws://"+strings.TrimPrefix(hs.URL, "http://")+"/doc")
			cl.send(t, syncpkg.EncodeSyncUpdate(newEditor(1).paragraph("x")))
			if c.slow {
				<-started
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				err := w.Close(ctx)
				cancel()
				if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(chainText(err), sentinel) {
					t.Errorf("Close's error chain %q", chainText(err))
				}
			}
			deadline := time.Now().Add(5 * time.Second)
			for !strings.Contains(logs.String(), "webhook request failed") && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			cl.ws.CloseNow()
			_ = s.Close(context.Background())
			_ = w.Close(context.Background())
			out := logs.String()
			if !strings.Contains(out, "webhook request failed") || strings.Contains(out, sentinel) {
				t.Errorf("log:\n%s", out)
			}
			if c.status500 && !strings.Contains(out, "status=500") {
				t.Errorf("no status in the log:\n%s", out)
			}
		})
	}
}
