package webhook

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	ygo "github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/anyval"
)

// canonical parses JSON and writes it back with every object's keys
// sorted: two texts with the same value in another key order compare
// equal.
func canonical(t *testing.T, s string) string {
	t.Helper()
	var v any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("%v: %s", err, s)
	}
	b, err := json.Marshal(v) // encoding/json sorts map keys
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// payloadKeys returns a body's top-level keys and its payload's keys, in
// the order the text has them.
func payloadKeys(t *testing.T, body string) (top, payload []string) {
	t.Helper()
	v, err := anyval.ParseJSON([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	o := v.(*anyval.Object)
	return o.Keys, o.Vals["payload"].(*anyval.Object).Keys
}

// sameBody checks got against a body Hocuspocus sent: the same keys in
// the same order at the top and in the payload, the same values (in any
// key order inside the values that come from Go maps), and the document
// byte for byte.
func sameBody(t *testing.T, what, got, want string) {
	t.Helper()
	gt, gp := payloadKeys(t, got)
	wt, wp := payloadKeys(t, want)
	if !reflect.DeepEqual(gt, wt) || !reflect.DeepEqual(gp, wp) {
		t.Fatalf("%s: keys %v %v, want %v %v", what, gt, gp, wt, wp)
	}
	if canonical(t, got) != canonical(t, want) {
		t.Fatalf("%s\n got  %s\n want %s", what, got, want)
	}
	if i := strings.Index(want, `"document":`); i >= 0 {
		end := strings.Index(want, `,"documentName":`)
		doc := want[i:end]
		if !strings.Contains(got, doc) {
			t.Fatalf("%s: the document differs byte for byte\n got  %s\n want %s", what, got, doc)
		}
	}
}

// readRaw parses a raw HTTP request, base64 in the fixtures, as Go's
// server does.
func readRaw(t *testing.T, raw string) *http.Request {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		t.Fatal(err)
	}
	r, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(b)))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestHeaders_Node: a request's headers are written as Node's own parser
// gives req.headers for the same bytes (names lower-case, set-cookie an
// array, cookie joined with "; ", the discarded repeats dropped, others
// joined with ", "), and its parameters as Hocuspocus 4's
// getParameters, byte for byte.
func TestHeaders_Node(t *testing.T) {
	f := loadFixtures(t)
	for _, h := range f.Headers {
		r := readRaw(t, h.Raw)
		got := requestInfoOf(r, false)
		if canonical(t, string(got.headers)) != canonical(t, h.Headers) {
			t.Errorf("%q\n headers %s\n want    %s", r.URL, got.headers, h.Headers)
		}
		if string(got.params) != h.Parameters {
			t.Errorf("%q\n parameters %s\n want       %s", r.URL, got.params, h.Parameters)
		}
		if none := requestInfoOf(r, true); string(none.headers) != "{}" || string(none.params) != h.Parameters {
			t.Errorf("NoRequestHeaders: %s %s", none.headers, none.params)
		}
	}
	if got := requestInfoOf(nil, false); string(got.headers) != "{}" || string(got.params) != "{}" {
		t.Errorf("no request: %s %s", got.headers, got.params)
	}
}

// bodyFixture returns the named body fixture.
func bodyFixture(t *testing.T, f *fixtures, name string) struct {
	Name     string    `json:"name"`
	Requests []request `json:"requests"`
	Result   *string   `json:"result"`
	Error    *string   `json:"error"`
} {
	t.Helper()
	for _, b := range f.Bodies {
		if b.Name == name {
			return b
		}
	}
	t.Fatalf("no body fixture %q", name)
	panic("unreachable")
}

// TestBodies_Extension: the change, connect and disconnect bodies equal
// what @hocuspocus/extension-webhook 4.10.0 sends for the same document,
// context and request, and they are signed as it signs: where every key
// order is defined (connect), the body and its signature byte for byte.
func TestBodies_Extension(t *testing.T) {
	f := loadFixtures(t)
	d := ygo.NewDoc()
	if err := ygo.ApplyUpdate(d, mustHex(t, f.BodyState)); err != nil {
		t.Fatal(err)
	}
	document, err := ProseMirrorJSON(d)
	if err != nil {
		t.Fatal(err)
	}
	var context any
	if err := json.Unmarshal([]byte(f.Context), &context); err != nil {
		t.Fatal(err)
	}
	ctx, ok := contextJSON(context)
	if !ok {
		t.Fatal("context not written")
	}
	r := readRaw(t, f.Headers[0].Raw)

	change := changeBody("doc-1", document, ctx, requestInfoOf(r, false))
	want := bodyFixture(t, f, "change").Requests[0]
	sameBody(t, "change", string(change), want.Body)
	if want.ContentType != "application/json" || !VerifySignature([]byte(want.Body), f.Secret, want.Signature) {
		t.Fatalf("the extension's signature %s does not verify", want.Signature)
	}

	v4 := changeBody("doc-1", document, emptyObject, requestInfoOf(r, true))
	sameBody(t, "change, Hocuspocus 4's headers", string(v4), bodyFixture(t, f, "change with a web Headers object (Hocuspocus 4)").Requests[0].Body)

	for _, name := range []string{"connect, a text answer", "connect, an empty JSON answer", "connect, refused"} {
		want := bodyFixture(t, f, name).Requests[0]
		got := connectBody("doc-1", requestInfoOf(nil, false))
		if string(got) != want.Body || sign(f.Secret, got) != want.Signature {
			t.Fatalf("%s\n got  %s %s\n want %s %s", name, got, sign(f.Secret, got), want.Body, want.Signature)
		}
	}
	unsigned := bodyFixture(t, f, "connect, no secret").Requests[0]
	if got := connectBody("doc-2", requestInfoOf(nil, false)); string(got) != unsigned.Body || sign("", got) != unsigned.Signature {
		t.Fatalf("no secret: %s %s, want %s %s", got, sign("", got), unsigned.Body, unsigned.Signature)
	}
	sameBody(t, "connect", string(connectBody("doc-1", requestInfoOf(r, false))), bodyFixture(t, f, "connect, a JSON answer").Requests[0].Body)
	sameBody(t, "disconnect", string(disconnectBody("doc-1", ctx, requestInfoOf(r, false))), bodyFixture(t, f, "disconnect").Requests[0].Body)

	// VerifySignature refuses a changed body, another secret, a header
	// without its prefix or with bad hex.
	body := []byte(want.Body)
	for _, c := range []struct {
		body         []byte
		secret, head string
	}{
		{append(append([]byte(nil), body...), ' '), f.Secret, want.Signature},
		{body, "other", want.Signature},
		{body, f.Secret, strings.TrimPrefix(want.Signature, "sha256=")},
		{body, f.Secret, "sha256=zz"},
		{body, f.Secret, ""},
	} {
		if VerifySignature(c.body, c.secret, c.head) {
			t.Errorf("verified %q with %q", c.head, c.secret)
		}
	}
}

// TestAnswerContext: a connect answer is spread into the context as
// Hocuspocus spreads it, and the application's map keys win.
func TestAnswerContext(t *testing.T) {
	f := loadFixtures(t)
	for _, c := range []struct {
		fixture string
		want    map[string]any
	}{
		{"connect, a JSON answer", map[string]any{"user": map[string]any{"id": float64(7)}, "role": "editor"}},
		{"connect, a text answer", map[string]any{"0": "w", "1": "e", "2": "l", "3": "c", "4": "o", "5": "m", "6": "e"}},
		{"connect, an empty JSON answer", map[string]any{}},
	} {
		b := bodyFixture(t, f, c.fixture)
		var answer any
		if err := json.Unmarshal([]byte(*b.Result), &answer); err != nil {
			t.Fatal(err)
		}
		if got := answerContext(answer); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.fixture, got, c.want)
		}
	}
	for _, c := range []struct {
		answer any
		want   map[string]any
	}{
		{[]any{"a", float64(2)}, map[string]any{"0": "a", "1": float64(2)}},
		{float64(3), map[string]any{}},
		{true, map[string]any{}},
		{nil, map[string]any{}},
	} {
		if got := answerContext(c.answer); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v: %v, want %v", c.answer, got, c.want)
		}
	}
	merged := mergeContext(map[string]any{"a": 1, "b": 2}, map[string]any{"b": "app", "c": 3})
	if !reflect.DeepEqual(merged, map[string]any{"a": 1, "b": "app", "c": 3}) {
		t.Errorf("merged %v", merged)
	}
	type user struct{ ID int }
	if got := mergeContext(map[string]any{"a": 1}, &user{7}); got.(*user).ID != 7 {
		t.Errorf("an application struct was replaced: %v", got)
	}
	if got := mergeContext(map[string]any{"a": 1}, nil); !reflect.DeepEqual(got, map[string]any{"a": 1}) {
		t.Errorf("nil application context: %v", got)
	}
}

// TestUpdateBody: the update event's body carries the merged update as
// base64 and the rest as change does.
func TestUpdateBody(t *testing.T) {
	b := updateBody("d", []byte{1, 2, 3}, emptyObject, requestInfoOf(nil, false))
	if string(b) != `{"event":"update","payload":{"documentName":"d","update":"AQID","context":{},"requestHeaders":{},"requestParameters":{}}}` {
		t.Fatalf("%s", b)
	}
	if b, ok := contextJSON(nil); !ok || string(b) != "{}" {
		t.Fatalf("a nil context: %s", b)
	}
	if _, ok := contextJSON(make(chan int)); ok {
		t.Fatal("a channel context written")
	}
	if b, _ := contextJSON(map[string]any{"<": "&", "b": 1, "1": 2}); string(b) != `{"1":2,"<":"&","b":1}` {
		t.Fatalf("a context with HTML characters and an index key: %s", b)
	}
}

// TestFormDecode covers the WHATWG percent-decode cases the Node fixtures
// do not reach.
func TestFormDecode(t *testing.T) {
	for in, want := range map[string]string{
		"%":       "%",
		"%4":      "%4",
		"%41":     "A",
		"a%2":     "a%2",
		"%FF":     "�",
		"%C3%A9":  "é",
		"%e2%82":  "�",
		"x+y%2B":  "x y+",
		"\xff":    "�",
		"%%41%41": "%AA",
		"%4G":     "%4G",
		"%G4":     "%G4",
	} {
		if got := formDecode(in); got != want {
			t.Errorf("formDecode(%q) = %q, want %q", in, got, want)
		}
	}
	got := urlSearchParams("b=1&a=2&b=3&2=x&1=y&&=e&__proto__=p")
	if string(got) != `{"1":"y","2":"x","b":"3","a":"2","":"e","__proto__":"p"}` {
		t.Fatalf("%s", got)
	}
}
