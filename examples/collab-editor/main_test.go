package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/client"
)

// TestPage: the page is served at /, with every esm.sh import pinned to a
// version and yjs pinned to one version everywhere it appears.
func TestPage(t *testing.T) {
	srv := newServer()
	defer srv.Close(context.Background())
	ts := httptest.NewServer(newHandler(srv))
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("%d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	html := string(body)
	urls := regexp.MustCompile(`https://esm\.sh/[^"]+`).FindAllString(html, -1)
	if len(urls) != 5 {
		t.Fatalf("%d esm.sh imports: %v", len(urls), urls)
	}
	for _, u := range urls {
		if !regexp.MustCompile(`^https://esm\.sh/(@[^/]+/)?[^@/]+@\d+\.\d+\.\d+\?`).MatchString(u) {
			t.Errorf("not pinned: %s", u)
		}
		if strings.Contains(u, "yjs@") && !strings.Contains(u, "yjs@13.6.33") {
			t.Errorf("another yjs: %s", u)
		}
	}
	for _, mod := range []string{"y-websocket", "y-codemirror.next"} {
		if !regexp.MustCompile(`"` + regexp.QuoteMeta(mod) + `": "[^"]*deps=yjs@13\.6\.33`).MatchString(html) {
			t.Errorf("%s does not pin its yjs", mod)
		}
	}
	if !strings.Contains(html, "disableBc: true") {
		t.Error("BroadcastChannel not disabled")
	}
	// Names are restricted before they reach the WebSocket URL, and another
	// hash reloads the page for its document.
	if !strings.Contains(html, "/^[A-Za-z0-9_-]{1,64}$/.test(raw) ? raw : 'welcome'") {
		t.Error("document names not restricted")
	}
	if !strings.Contains(html, "addEventListener('hashchange', () => location.reload())") {
		t.Error("no reload on another hash")
	}
	if resp, err := http.Get(ts.URL + "/nope"); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Errorf("/nope: %v %v", err, resp)
	}
}

func text(c *client.Client) string {
	t := ygo.NewText(c.Doc(), textName)
	r := c.Doc().ReadTxn()
	defer r.Close()
	return t.String()
}

// TestDocuments: clients of /ws/<name> get the welcome line and each
// other's edits, as the page's y-websocket provider does.
func TestDocuments(t *testing.T) {
	srv := newServer()
	defer srv.Close(context.Background())
	ts := httptest.NewServer(newHandler(srv))
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	var cs []*client.Client
	for i := 0; i < 2; i++ {
		c, err := client.New(client.Options{URL: ws, DocName: "notes"})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Connect(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		cs = append(cs, c)
	}
	welcome := "Welcome to notes. Open this page in another window and type in both.\n"
	wait := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s (%q, %q)", what, text(cs[0]), text(cs[1]))
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait("the welcome line", func() bool { return text(cs[0]) == welcome && text(cs[1]) == welcome })
	txn := cs[0].Doc().WriteTxn()
	tx := ygo.TextIn(txn, textName)
	_ = tx.Insert(txn, tx.Length(), "typed in window one 😀")
	txn.Commit()
	wait("the edit in window two", func() bool { return text(cs[1]) == welcome+"typed in window one 😀" })
}
