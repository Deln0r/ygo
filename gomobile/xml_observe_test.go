package gomobile_test

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/gomobile"
)

type xmlRecorder struct {
	mu  sync.Mutex
	got []string
}

func (r *xmlRecorder) OnXmlChange(b []byte) {
	r.mu.Lock()
	r.got = append(r.got, string(b))
	r.mu.Unlock()
}

func (r *xmlRecorder) OnXmlDeepChange(b []byte) {
	r.mu.Lock()
	r.got = append(r.got, string(b))
	r.mu.Unlock()
}

// deepFixtureUpdates gives a deep-event fixture scenario's setup and
// per-transaction V1 updates (testdata/deep-event-fixtures.json, yjs
// 13.6.33).
func deepFixtureUpdates(t *testing.T, name string) (setup []byte, updates [][]byte) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "testdata", "deep-event-fixtures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Scenarios []struct {
			Name        string
			SetupUpdate string `json:"setup_update"`
			Updates     []struct{ V1 string }
		}
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	for _, sc := range f.Scenarios {
		if sc.Name != name {
			continue
		}
		setup, _ = hex.DecodeString(sc.SetupUpdate)
		for _, u := range sc.Updates {
			b, _ := hex.DecodeString(u.V1)
			updates = append(updates, b)
		}
		return setup, updates
	}
	t.Fatalf("scenario %s not found", name)
	return nil, nil
}

func mustApply(t *testing.T, d *gomobile.Doc, u []byte) {
	t.Helper()
	if err := d.ApplyUpdate(u); err != nil {
		t.Fatal(err)
	}
}

func wantJSON(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d events %q, want %d %q", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event %d\n got %s\nwant %s", i, got[i], want[i])
		}
	}
}

// Children and attributes changed in one transaction: one event with both.
func TestXmlListener_ChildrenAndAttributesInOneEvent(t *testing.T) {
	setup, updates := deepFixtureUpdates(t, "xml-children-and-attributes-in-one-event")
	d := gomobile.NewDoc()
	mustApply(t, d, setup)
	p := d.XmlFragment("x").GetElement(0)
	r := &xmlRecorder{}
	p.ObserveChanges(r)
	// Each update carries the writer's whole delete set: apply them in order.
	for _, u := range updates[:4] {
		mustApply(t, d, u)
	}
	wantJSON(t, r.got,
		// p.setAttribute("id","1"), p.insert(1, [<b>]) in one transaction
		`{"attributesChanged":["id"],"childListChanged":true,"delta":[{"retain":1},{"insert":[{"attributes":{},"children":[],"nodeName":"b"}]}],"keys":{"id":{"action":"add","value":"1"}}}`,
		// (the text inside p changing gives p no event) p.delete(1, 1)
		`{"attributesChanged":[],"childListChanged":true,"delta":[{"retain":1},{"delete":1}],"keys":{}}`,
		// p.removeAttribute("class")
		`{"attributesChanged":["class"],"childListChanged":false,"delta":[],"keys":{"class":{"action":"delete","oldValue":"a"}}}`,
	)
}

// An attribute set and removed in one transaction is touched but not
// changed.
func TestXmlListener_AttributeSetAndRemoved(t *testing.T) {
	setup, updates := deepFixtureUpdates(t, "xml-attribute-set-and-removed")
	d := gomobile.NewDoc()
	mustApply(t, d, setup)
	r := &xmlRecorder{}
	d.XmlFragment("x").GetElement(0).ObserveChanges(r)
	mustApply(t, d, updates[0])
	wantJSON(t, r.got, `{"attributesChanged":["tmp"],"childListChanged":false,"delta":[],"keys":{}}`)
}

// A deep listener gets text events under elements with their path.
func TestXmlListener_DeepTextEvent(t *testing.T) {
	setup, updates := deepFixtureUpdates(t, "xml-nested-paths")
	d := gomobile.NewDoc()
	mustApply(t, d, setup)
	r := &xmlRecorder{}
	d.XmlFragment("x").ObserveDeepChanges(r)
	mustApply(t, d, updates[0]) // bold over the first two characters of ul/li[1]/text
	mustApply(t, d, updates[1]) // li[1].data = "x" and "d" typed
	wantJSON(t, r.got,
		`[{"delta":[{"attributes":{"bold":true},"retain":2}],"keys":{},"kind":"text","path":[0,1,0]}]`,
		`[{"attributesChanged":["data"],"childListChanged":false,"delta":[],"keys":{"data":{"action":"add","value":"x"}},"kind":"xml","path":[0,1]},{"delta":[{"retain":3},{"insert":"d"}],"keys":{},"kind":"text","path":[0,1,0]}]`,
	)
}

// A subdocument a peer inserted as a child is null in the delta.
func TestXmlListener_SubdocumentChildIsNull(t *testing.T) {
	setup, updates := deepFixtureUpdates(t, "subdocument-in-a-fragment")
	d := gomobile.NewDoc()
	mustApply(t, d, setup)
	r := &xmlRecorder{}
	d.XmlFragment("x").ObserveChanges(r)
	mustApply(t, d, updates[0])
	wantJSON(t, r.got, `{"attributesChanged":[],"childListChanged":true,"delta":[{"retain":1},{"insert":[null]}],"keys":{}}`)
}

// An inserted subtree comes as a snapshot: attributes, children, an
// XmlText's attributes and content; old values that were null stay null.
func TestXmlListener_InsertedSubtreeSnapshot(t *testing.T) {
	w := ygo.NewDocWithOptions(ygo.Options{ClientID: 3})
	frag := ygo.NewXmlFragment(w, "x")
	var updates [][]byte
	w.OnUpdate(func(u []byte, _ any) { updates = append(updates, append([]byte(nil), u...)) })
	txn := w.WriteTxn()
	p := frag.InsertXmlElement(txn, 0, "p")
	p.SetAttributeAny(txn, "n", 2)
	p.SetAttributeAny(txn, "none", nil)
	text := p.InsertXmlText(txn, 0)
	_ = text.Insert(txn, 0, "hi")
	text.SetAttribute(txn, "lang", "en")
	p.InsertXmlElement(txn, 1, "br")
	txn.Commit()
	txn = w.WriteTxn()
	p.SetAttribute(txn, "none", "x")
	txn.Commit()

	d := gomobile.NewDoc()
	fr, deep := &xmlRecorder{}, &xmlRecorder{}
	x := d.XmlFragment("x")
	x.ObserveChanges(fr)
	x.ObserveDeepChanges(deep)
	mustApply(t, d, updates[0])
	el := x.GetElement(0)
	pr := &xmlRecorder{}
	el.ObserveChanges(pr)
	mustApply(t, d, updates[1])
	wantJSON(t, fr.got, `{"attributesChanged":[],"childListChanged":true,"delta":[{"insert":[{"attributes":{"n":2,"none":null},"children":[{"attributes":{"lang":"en"},"delta":[{"insert":"hi"}],"nodeName":"#text"},{"attributes":{},"children":[],"nodeName":"br"}],"nodeName":"p"}]}],"keys":{}}`)
	if len(deep.got) != 2 {
		t.Fatalf("deep events %q, want two", deep.got)
	}
	wantJSON(t, pr.got, `{"attributesChanged":["none"],"childListChanged":false,"delta":[],"keys":{"none":{"action":"update","oldValue":null,"value":"x"}}}`)
	if got := string(x.GetElement(0).GetText(0).AttributesJSON()); got != `{"lang":"en"}` {
		t.Errorf("XmlText attributes %s", got)
	}
}

// Local edits through this package reach the listeners; the two slots of
// one handle are independent; replacing and detaching work.
func TestXmlListener_ReplaceDetachAndSlots(t *testing.T) {
	d := gomobile.NewDoc()
	x := d.XmlFragment("x")
	a, b, deep := &xmlRecorder{}, &xmlRecorder{}, &xmlRecorder{}
	x.ObserveChanges(a)
	x.ObserveDeepChanges(deep)
	el := x.InsertElement(0, "p")
	x.ObserveChanges(b) // replaces a
	el.SetAttribute("k", "v")
	x.InsertElement(1, "q")
	x.ObserveChanges(nil)
	x.ObserveDeepChanges(nil)
	x.InsertElement(2, "r")
	if len(a.got) != 1 || len(b.got) != 1 || len(deep.got) != 3 {
		t.Errorf("a %d, b %d, deep %d events; want 1, 1, 3", len(a.got), len(b.got), len(deep.got))
	}
	// Two handles of one element each keep their own listener.
	h1, h2 := x.GetElement(0), x.GetElement(0)
	r1, r2 := &xmlRecorder{}, &xmlRecorder{}
	h1.ObserveChanges(r1)
	h2.ObserveChanges(r2)
	h1.SetAttribute("z", "1")
	if len(r1.got) != 1 || len(r2.got) != 1 {
		t.Errorf("two handles: %d and %d events, want 1 each", len(r1.got), len(r2.got))
	}
	// An XmlText's attributes through this package.
	tx := el.InsertText(0)
	if err := tx.SetAttributeJSON("lang", []byte(`"de"`)); err != nil {
		t.Fatal(err)
	}
	if got := string(tx.GetAttributeJSON("lang")); got != `"de"` {
		t.Errorf("GetAttributeJSON %s", got)
	}
	tx.RemoveAttribute("lang")
	if tx.GetAttributeJSON("lang") != nil {
		t.Error("attribute still set")
	}
}

// Replacing a listener from inside a listener does not deadlock.
func TestXmlListener_ReplaceFromInsideAListener(t *testing.T) {
	d := gomobile.NewDoc()
	x := d.XmlFragment("x")
	r := &xmlRecorder{}
	x.ObserveChanges(listenerFunc(func([]byte) { x.ObserveChanges(r) }))
	x.InsertElement(0, "p")
	x.InsertElement(1, "q")
	if len(r.got) != 1 {
		t.Errorf("replacement got %d events, want 1", len(r.got))
	}
}

type listenerFunc func([]byte)

func (f listenerFunc) OnXmlChange(b []byte) { f(b) }

// A null embed (yjs insertEmbed(i, null)) is {"insert":null}, in an XML
// snapshot and in a Text listener, not a lost item.
func TestXmlListener_NullEmbed(t *testing.T) {
	w := ygo.NewDocWithOptions(ygo.Options{ClientID: 4})
	frag := ygo.NewXmlFragment(w, "x")
	plain := ygo.NewText(w, "t")
	var updates [][]byte
	w.OnUpdate(func(u []byte, _ any) { updates = append(updates, append([]byte(nil), u...)) })
	txn := w.WriteTxn()
	xt := frag.InsertXmlText(txn, 0)
	_ = xt.Insert(txn, 0, "ab")
	_ = xt.InsertEmbed(txn, 1, nil)
	_ = plain.Insert(txn, 0, "cd")
	_ = plain.InsertEmbed(txn, 1, nil)
	txn.Commit()

	d := gomobile.NewDoc()
	r, deep := &xmlRecorder{}, &xmlRecorder{}
	d.XmlFragment("x").ObserveChanges(r)
	d.XmlFragment("x").ObserveDeepChanges(deep)
	tr := &textChanges{}
	d.Text("t").ObserveChanges(tr)
	mustApply(t, d, updates[0])
	wantJSON(t, r.got, `{"attributesChanged":[],"childListChanged":true,"delta":[{"insert":[{"attributes":{},"delta":[{"insert":"a"},{"insert":null},{"insert":"b"}],"nodeName":"#text"}]}],"keys":{}}`)
	wantJSON(t, deep.got, `[{"attributesChanged":[],"childListChanged":true,"delta":[{"insert":[{"attributes":{},"delta":[{"insert":"a"},{"insert":null},{"insert":"b"}],"nodeName":"#text"}]}],"keys":{},"kind":"xml","path":[]}]`)
	// A later edit of the XmlText reaches the deep listener as a text
	// event whose delta keeps the null embed's place.
	if len(tr.got) != 1 || tr.got[0] != `[{"insert":"c"},{"insert":null},{"insert":"d"}]` {
		t.Errorf("text listener %q", tr.got)
	}
}

type textChanges struct{ got []string }

func (c *textChanges) OnTextChange(b []byte) { c.got = append(c.got, string(b)) }

// An undefined attribute value leaves oldValue / value out, as
// JSON.stringify drops undefined; a stored null is null.
func TestXmlListener_UndefinedAttributeValues(t *testing.T) {
	w := ygo.NewDocWithOptions(ygo.Options{ClientID: 6})
	frag := ygo.NewXmlFragment(w, "x")
	var updates [][]byte
	w.OnUpdate(func(u []byte, _ any) { updates = append(updates, append([]byte(nil), u...)) })
	txn := w.WriteTxn()
	p := frag.InsertXmlElement(txn, 0, "p")
	txn.Commit()
	for _, v := range []any{ygo.Undefined{}, "v", nil} {
		txn = w.WriteTxn()
		p.SetAttributeAny(txn, "a", v)
		txn.Commit()
	}
	d := gomobile.NewDoc()
	mustApply(t, d, updates[0])
	r := &xmlRecorder{}
	d.XmlFragment("x").GetElement(0).ObserveChanges(r)
	for _, u := range updates[1:] {
		mustApply(t, d, u)
	}
	wantJSON(t, r.got,
		`{"attributesChanged":["a"],"childListChanged":false,"delta":[],"keys":{"a":{"action":"add"}}}`,
		`{"attributesChanged":["a"],"childListChanged":false,"delta":[],"keys":{"a":{"action":"update","value":"v"}}}`,
		`{"attributesChanged":["a"],"childListChanged":false,"delta":[],"keys":{"a":{"action":"update","oldValue":"v","value":null}}}`,
	)
}
