package webhook

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ygo "github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/lib0"
	"github.com/Deln0r/ygo/server"
)

// parseAnswer is a create answer as the webhook reads JSON.
func parseAnswer(t *testing.T, text string) (any, string, error) {
	t.Helper()
	v, err := anyval.ParseJSON([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return v, text, nil
}

// clientOf is the first client a V1 update writes structs for.
func clientOf(t *testing.T, u []byte) uint64 {
	t.Helper()
	_, n, err := lib0.ReadVarUint(u) // number of clients
	if err != nil {
		t.Fatal(err)
	}
	_, m, err := lib0.ReadVarUint(u[n:]) // structs of the first
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := lib0.ReadVarUint(u[n+m:])
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// seededJSON is the server's copy of docName as ProseMirrorJSON writes it,
// once cond holds for it (or the deadline passes).
func seededJSON(t *testing.T, s *server.Server, docName string, cond func(string) bool) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		d, err := s.OpenDocument(context.Background(), docName)
		if err != nil {
			t.Fatal(err)
		}
		state, err := d.State()
		d.Close()
		if err != nil {
			t.Fatal(err)
		}
		local := ygo.NewDoc()
		if err := ygo.ApplyUpdate(local, state); err != nil {
			t.Fatal(err)
		}
		out, err := ProseMirrorJSON(local)
		if err != nil {
			t.Fatal(err)
		}
		if cond(string(out)) || time.Now().After(deadline) {
			return string(out)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// titleOnly is the test document holding only its "title" root.
const titleOnly = `{"title":{"type":"doc","content":[{"type":"paragraph"}]}}`

const pmHello = `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Hello","marks":[{"type":"bold"}]}]}]}`

// TestCreate_SeedsEmptyRoots: the create request carries the document name,
// the request's headers and parameters, signed; each empty root the answer
// names is seeded with its ProseMirror JSON, a root already holding content
// is not.
func TestCreate_SeedsEmptyRoots(t *testing.T) {
	rcv := newReceiver(t)
	rcv.answer = func(event string, _ int) (int, string, string) {
		if event == "create" {
			return 200, "application/json", `{"default":` + pmHello + `,"title":` + pmHello + `}`
		}
		return 200, "", ""
	}
	w, err := New(Config{URL: rcv.URL, Secret: "s", Events: []Event{Create}})
	if err != nil {
		t.Fatal(err)
	}
	url, s := startServer(t, w, server.Options{})
	// "title" holds content before the first connection.
	d, err := s.OpenDocument(context.Background(), "doc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Apply(context.Background(), func(txn *doc.TransactionMut) error {
		f := ygo.XmlFragmentIn(txn, "title")
		f.InsertXmlElement(txn, 0, "paragraph")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := dial(t, url+"/doc?token=abc")
	defer c.ws.CloseNow()
	got := rcv.wait(t, "create", 1)
	if !VerifySignature(got[0].body, "s", got[0].signature) {
		t.Error("create request not signed")
	}
	p := payload(t, got[0].body)
	if p["documentName"] != "doc" || p["requestParameters"].(map[string]any)["token"] != "abc" {
		t.Errorf("payload %v", p)
	}
	if _, ok := p["requestHeaders"].(map[string]any)["host"]; !ok {
		t.Errorf("requestHeaders %v", p["requestHeaders"])
	}
	out := seededJSON(t, s, "doc", func(s string) bool { return strings.Contains(s, "Hello") })
	d.Close()
	want := `{"default":{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Hello","marks":[{"type":"bold","attrs":{}}]}]}]},"title":{"type":"doc","content":[{"type":"paragraph"}]}}`
	if out != want {
		t.Errorf("document\n got %s\nwant %s", out, want)
	}
}

// TestCreate_AnswerForms: an array answer seeds root "0"; a text answer, an
// empty one, a refusal and a body that is not JSON seed nothing; a field
// that does not convert stops the ones after it.
func TestCreate_AnswerForms(t *testing.T) {
	cases := []struct {
		name, ctype, body, status string
		want                      func(string) bool
	}{
		{"array", "application/json", `[` + pmHello + `]`, "200", func(s string) bool { return strings.HasPrefix(s, `{"0":`) && strings.Contains(s, "Hello") }},
		{"text", "text/plain", pmHello, "200", func(s string) bool { return s == titleOnly }},
		{"empty", "application/json", ``, "200", func(s string) bool { return s == titleOnly }},
		{"refused", "application/json", `{"default":` + pmHello + `}`, "403", func(s string) bool { return s == titleOnly }},
		{"not JSON", "application/json", `{`, "200", func(s string) bool { return s == titleOnly }},
		{"a bad field of a full root is skipped", "application/json", `{"title":{"type":"nope"},"default":` + pmHello + `}`, "200", func(s string) bool {
			return strings.Contains(s, `"default":{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Hello"`)
		}},
		{"a bad field stops the rest", "application/json", `{"a":` + pmHello + `,"b":{"type":"nope"},"c":` + pmHello + `}`, "200", func(s string) bool {
			return strings.HasPrefix(s, `{"a":`) && !strings.Contains(s, `"c":`)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rcv := newReceiver(t)
			rcv.answer = func(event string, _ int) (int, string, string) {
				if event == "create" {
					status := 200
					if tc.status == "403" {
						status = 403
					}
					return status, tc.ctype, tc.body
				}
				return 200, "", ""
			}
			w, _ := New(Config{URL: rcv.URL, Events: []Event{Create}})
			url, s := startServer(t, w, server.Options{})
			// "title" holds content, so its field is not converted.
			d, err := s.OpenDocument(context.Background(), "doc")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.Apply(context.Background(), func(txn *doc.TransactionMut) error {
				ygo.XmlFragmentIn(txn, "title").InsertXmlElement(txn, 0, "paragraph")
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			c := dial(t, url+"/doc")
			defer c.ws.CloseNow()
			rcv.wait(t, "create", 1)
			time.Sleep(50 * time.Millisecond)
			if out := seededJSON(t, s, "doc", tc.want); !tc.want(out) {
				t.Errorf("document %s", out)
			}
		})
	}
}

// TestCreate_SameAnswerSameItems: the same answer converts to the same
// bytes (the client ID comes from them), so two servers seeding one
// document from it hold one copy.
func TestCreate_SameAnswerSameItems(t *testing.T) {
	w, _ := New(Config{URL: "http://127.0.0.1:1/hook", Events: []Event{Create}})
	v, _, _ := parseAnswer(t, pmHello)
	a, err := w.toYdoc("doc", "default", v)
	if err != nil {
		t.Fatal(err)
	}
	b, err := w.toYdoc("doc", "default", v)
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatal("two conversions of one answer differ")
	}
	other, _ := w.toYdoc("other-doc", "default", v)
	if string(other) == string(a) {
		t.Error("another document's seed has the same client ID")
	}
	d := ygo.NewDoc()
	for _, u := range [][]byte{a, b} {
		if err := ygo.ApplyUpdate(d, u); err != nil {
			t.Fatal(err)
		}
	}
	out, _ := ProseMirrorJSON(d)
	if strings.Count(string(out), "Hello") != 1 {
		t.Errorf("both seeds applied: %s", out)
	}
	id := clientOf(t, a)
	if id < 1<<52 || id >= 1<<53 {
		t.Errorf("seed client ID %d outside [2^52, 2^53)", id)
	}
}

// TestCreate_ToYdocAndApplicationSeed: ToYdoc replaces the conversion; the
// application's OnSeed runs after the webhook's and its seeds land after
// them, into roots still empty.
func TestCreate_ToYdocAndApplicationSeed(t *testing.T) {
	rcv := newReceiver(t)
	rcv.answer = func(event string, _ int) (int, string, string) {
		if event == "create" {
			return 200, "application/json", `{"default":{"any":"thing"}}`
		}
		return 200, "", ""
	}
	var gotField atomic.Value
	w, _ := New(Config{URL: rcv.URL, Events: []Event{Create}, ToYdoc: func(field string, value json.RawMessage) ([]byte, error) {
		gotField.Store(field + "=" + string(value))
		return ProseMirrorToYdoc(nil, field, []byte(pmHello), 77)
	}})
	var appSaw atomic.Value
	url, s := startServer(t, w, server.Options{
		OnSeed: func(_ context.Context, info server.SeedInfo) ([]server.Seed, error) {
			// The application's hook sees the webhook's seed in the
			// document.
			roots, err := stateRoots(info.Doc.State())
			appSaw.Store(fmt.Sprint(roots, err))
			u, err := ProseMirrorToYdoc(nil, "default", []byte(`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"app"}]}]}`), 78)
			if err != nil {
				return nil, err
			}
			v, err := ProseMirrorToYdoc(nil, "notes", []byte(`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"app"}]}]}`), 78)
			return []server.Seed{{Root: "default", Update: u}, {Root: "notes", Update: v}}, err
		},
	})
	c := dial(t, url+"/doc")
	defer c.ws.CloseNow()
	out := seededJSON(t, s, "doc", func(s string) bool { return strings.Contains(s, `"notes"`) })
	if !strings.Contains(out, "Hello") || strings.Contains(out, `"default":{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"app"`) {
		t.Errorf("document %s: the webhook's seed of default first, the application's skipped there", out)
	}
	if !strings.Contains(out, `"notes":{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"app"}]}]}`) {
		t.Errorf("document %s: the application's seed of notes", out)
	}
	if f, _ := gotField.Load().(string); f != `default={"any":"thing"}` {
		t.Errorf("ToYdoc got %q", f)
	}
	if saw, _ := appSaw.Load().(string); !strings.Contains(saw, "Hello") {
		t.Errorf("the application's OnSeed read %q, want the webhook's seed in it", saw)
	}
}

// TestLive_Create: for each answer a receiver gave a real Hocuspocus 4
// server's create event (gen-webhook.mjs liveCreate: createDocument with
// extension-webhook), ygo's server seeds the same roots with the same
// ProseMirror JSON. A root Hocuspocus's empty check created without
// filling it (an answer that failed to convert) holds nothing on the wire,
// and is left out of the comparison.
func TestLive_Create(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/webhook-fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		LiveCreate []struct {
			Name   string `json:"name"`
			Answer struct {
				Status      int    `json:"status"`
				ContentType string `json:"contentType"`
				Body        string `json:"body"`
			} `json:"answer"`
			Roots map[string]string `json:"roots"`
		} `json:"liveCreate"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.LiveCreate) < 6 {
		t.Fatalf("%d live create scenarios", len(f.LiveCreate))
	}
	for _, sc := range f.LiveCreate {
		t.Run(sc.Name, func(t *testing.T) {
			want := map[string]string{}
			for root, js := range sc.Roots {
				if js != `{"type":"doc","content":[]}` {
					want[root] = js
				}
			}
			rcv := newReceiver(t)
			rcv.answer = func(event string, _ int) (int, string, string) {
				return sc.Answer.Status, sc.Answer.ContentType, sc.Answer.Body
			}
			w, _ := New(Config{URL: rcv.URL, Events: []Event{Create}})
			url, s := startServer(t, w, server.Options{})
			c := dial(t, url+"/"+sc.Name)
			defer c.ws.CloseNow()
			rcv.wait(t, "create", 1)
			got := map[string]string{}
			deadline := time.Now().Add(3 * time.Second)
			for {
				got = rootsJSON(t, s, sc.Name)
				if len(got) >= len(want) && (len(want) > 0 || time.Now().Add(2500*time.Millisecond).After(deadline)) || time.Now().After(deadline) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("roots\n got %v\nwant %v", got, want)
			}
		})
	}
}

// rootsJSON is each root of the server's copy of docName as y-prosemirror
// reads it.
func rootsJSON(t *testing.T, s *server.Server, docName string) map[string]string {
	t.Helper()
	d, err := s.OpenDocument(context.Background(), docName)
	if err != nil {
		t.Fatal(err)
	}
	state, err := d.State()
	d.Close()
	if err != nil {
		t.Fatal(err)
	}
	out, err := stateRoots(state)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// stateRoots is each root of a V1 state as ProseMirror JSON.
func stateRoots(state []byte) (map[string]string, error) {
	local := ygo.NewDoc()
	if err := ygo.ApplyUpdate(local, state); err != nil {
		return nil, err
	}
	out := map[string]string{}
	txn := local.ReadTxn()
	defer txn.Close()
	for name, br := range txn.RootBranches() {
		js, err := appendFragment(nil, br)
		if err != nil {
			return nil, err
		}
		out[name] = string(js)
	}
	return out, nil
}

// TestCreate_ParsedValueConverts: a create answer's field is converted from
// its parsed value, as Hocuspocus hands it to the transformer: -0 and an
// Infinity (1e400) reach the attributes, which JSON text in between would
// turn into 0 and null.
func TestCreate_ParsedValueConverts(t *testing.T) {
	const raw = `{"type":"doc","content":[{"type":"heading","attrs":{"level":-0}},{"type":"heading","attrs":{"level":1e400}}]}`
	w, _ := New(Config{URL: "http://127.0.0.1:1/hook", Events: []Event{Create}})
	v, _, _ := parseAnswer(t, raw)
	got, err := w.toYdoc("doc", "default", v)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := ProseMirrorToYdoc(nil, "default", []byte(raw), seedProbeClient)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(append([]byte("doc\x00"), probe...))
	want, _ := ProseMirrorToYdoc(nil, "default", []byte(raw), binary.BigEndian.Uint64(sum[:8])&(1<<52-1)|1<<52)
	if !bytes.Equal(got, want) {
		t.Errorf("seed\n got %x\nwant %x", got, want)
	}
}

// TestCreate_StringAnswerUnits: a string answer is visited as for...in
// visits it, one UTF-16 unit a field: a character beyond the BMP gives its
// two surrogates, each given to ToYdoc as an escaped lone surrogate, and a
// lone surrogate is one field.
func TestCreate_StringAnswerUnits(t *testing.T) {
	var got []string
	w, _ := New(Config{URL: "http://127.0.0.1:1/hook", Events: []Event{Create}, ToYdoc: func(field string, value json.RawMessage) ([]byte, error) {
		got = append(got, field+"="+string(value))
		return nil, nil
	}})
	for _, c := range []struct{ answer, want string }{
		{`"a😀"`, `[0="a" 1="\ud83d" 2="\ude00"]`},
		{`"😀"`, `[0="\ud83d" 1="\ude00"]`},
		{`"x\ud83d"`, `[0="x" 1="\ud83d"]`},
		{`"\ude00\ud83d"`, `[0="\ude00" 1="\ud83d"]`},
	} {
		got = nil
		v, _, _ := parseAnswer(t, c.answer)
		keys, vals := forInFields(v)
		for _, k := range keys {
			if _, err := w.toYdoc("doc", k, vals[k]); err != nil {
				t.Fatal(err)
			}
		}
		if s := fmt.Sprint(got); s != c.want {
			t.Errorf("%s: ToYdoc got %s, want %s", c.answer, s, c.want)
		}
	}
}
