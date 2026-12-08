package ygo_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/jsview"
)

// typedAttrsFixture is one scenario of testdata/typed-attrs-fixtures.json
// (testdata/gen/gen-typed-attrs.mjs, yjs 13.6.33): a document built in yjs
// from an op list, its state in V1 and V2, its map and array values, and
// for each XML root the toString and every element's attributes.
type typedAttrsFixture struct {
	Name     string                     `json:"name"`
	ClientID uint64                     `json:"client_id"`
	Replay   bool                       `json:"replay"`
	Ops      []typedAttrsOp             `json:"ops"`
	V1       *string                    `json:"v1"`
	V2       string                     `json:"v2"`
	V2FromV1 *string                    `json:"v2_from_v1"`
	Maps     map[string]json.RawMessage `json:"maps"`
	Arrays   map[string]json.RawMessage `json:"arrays"`
	XML      map[string]typedAttrsRoot  `json:"xml"`
	// Readers is the toString of each XML root in the documents yjs reads
	// from the V1 and the V2 state ("v1", "v2").
	Readers map[string]map[string]*string `json:"readers"`
}

// knownReaderDifference names the scenarios whose V2 reader in yjs builds a
// value ygo does not (docs/tech-debt.md, "Values written from Go"): a format
// value's own __proto__ key, which yjs's V2 reader makes the prototype and
// ygo, as yjs's V1 reader, keeps a key.
var knownReaderDifference = map[string]string{
	"format value with an own __proto__ key": "v2",
}

type typedAttrsOp struct {
	Op     string            `json:"op"`
	Root   string            `json:"root"`
	Key    string            `json:"key"`
	Path   []uint64          `json:"path"`
	Index  uint64            `json:"index"`
	Length uint64            `json:"length"`
	Tag    string            `json:"tag"`
	Text   string            `json:"text"`
	Value  json.RawMessage   `json:"value"`
	Values []json.RawMessage `json:"values"`
	Attrs  json.RawMessage   `json:"attrs"`
	Embed  json.RawMessage   `json:"embed"`
}

type typedAttrsRoot struct {
	ToString       *string `json:"to_string"`
	ToStringThrows string  `json:"to_string_throws"`
	Elements       []struct {
		Path           []uint64        `json:"path"`
		Attributes     json.RawMessage `json:"attributes"`
		Has            map[string]bool `json:"has"`
		ToString       *string         `json:"to_string"`
		ToStringThrows string          `json:"to_string_throws"`
	} `json:"elements"`
}

func loadTypedAttrsFixtures(t *testing.T) []typedAttrsFixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/typed-attrs-fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Fixtures []typedAttrsFixture `json:"scenarios"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Fixtures) == 0 {
		t.Fatal("no fixtures")
	}
	return f.Fixtures
}

// lenientToString is what ygo's ToString writes where yjs's toString
// throws, per scenario and node kind (XmlFragment.ToString doc comment).
var lenientToString = map[string]string{
	"null child in a fragment|root":            "<p></p>null",
	"object with its own toString key|root":    `<p v="[object Object]"></p>`,
	"object with its own toString key|element": `<p v="[object Object]"></p>`,
}

// xmlAt is the node at path under the root fragment.
func xmlAt(t *testing.T, f *ygo.XmlFragment, path []uint64) any {
	t.Helper()
	var node any = f
	for _, i := range path {
		switch n := node.(type) {
		case *ygo.XmlFragment:
			node = n.Get(i)
		case *ygo.XmlElement:
			node = n.Get(i)
		default:
			t.Fatalf("path %v: %T has no children", path, node)
		}
	}
	return node
}

// replayTypedAttrs builds the scenario's document through ygo's API, one
// transaction per op, as the generator runs them.
func replayTypedAttrs(t *testing.T, s typedAttrsFixture) *ygo.Doc {
	t.Helper()
	d := ygo.NewDocWithOptions(ygo.Options{ClientID: s.ClientID})
	for _, op := range s.Ops {
		txn := d.WriteTxn()
		values := func() []any {
			out := make([]any, len(op.Values))
			for i, v := range op.Values {
				out[i] = untag(t, v)
			}
			return out
		}
		attrs := func() ygo.Attrs {
			if len(op.Attrs) == 0 || string(op.Attrs) == "null" {
				return nil
			}
			return untag(t, op.Attrs).(map[string]any)
		}
		var err error
		switch op.Op {
		case "mapSet":
			ygo.MapIn(txn, op.Root).Set(txn, op.Key, untag(t, op.Value))
		case "mapDelete":
			ygo.MapIn(txn, op.Root).Delete(txn, op.Key)
		case "arrayInsert":
			ygo.ArrayIn(txn, op.Root).InsertRange(txn, op.Index, values())
		case "arrayPush":
			ygo.ArrayIn(txn, op.Root).Push(txn, values()...)
		case "arrayDelete":
			ygo.ArrayIn(txn, op.Root).Delete(txn, op.Index, op.Length)
		case "xmlElement", "xmlText":
			parent := xmlAt(t, ygo.XmlFragmentIn(txn, op.Root), op.Path)
			switch p := parent.(type) {
			case *ygo.XmlFragment:
				if op.Op == "xmlElement" {
					p.InsertXmlElement(txn, op.Index, op.Tag)
				} else {
					p.InsertXmlText(txn, op.Index)
				}
			case *ygo.XmlElement:
				if op.Op == "xmlElement" {
					p.InsertXmlElement(txn, op.Index, op.Tag)
				} else {
					p.InsertXmlText(txn, op.Index)
				}
			default:
				t.Fatalf("%s under %T", op.Op, parent)
			}
		case "setAttr":
			xmlAt(t, ygo.XmlFragmentIn(txn, op.Root), op.Path).(*ygo.XmlElement).SetAttributeAny(txn, op.Key, untag(t, op.Value))
		case "removeAttr":
			xmlAt(t, ygo.XmlFragmentIn(txn, op.Root), op.Path).(*ygo.XmlElement).RemoveAttribute(txn, op.Key)
		case "textInsert":
			x := xmlAt(t, ygo.XmlFragmentIn(txn, op.Root), op.Path).(*ygo.XmlText)
			if a := attrs(); a != nil {
				err = x.InsertWithAttributes(txn, op.Index, op.Text, a)
			} else {
				err = x.Insert(txn, op.Index, op.Text)
			}
		case "textFormat":
			err = xmlAt(t, ygo.XmlFragmentIn(txn, op.Root), op.Path).(*ygo.XmlText).Format(txn, op.Index, op.Length, attrs())
		case "textEmbed":
			err = xmlAt(t, ygo.XmlFragmentIn(txn, op.Root), op.Path).(*ygo.XmlText).InsertEmbed(txn, op.Index, untag(t, op.Embed))
		default:
			t.Fatalf("op %q cannot be replayed", op.Op)
		}
		txn.Commit()
		if err != nil {
			t.Fatalf("%s: %v", op.Op, err)
		}
	}
	return d
}

// checkTypedAttrsState compares d with the scenario: state bytes, map and
// array values, attributes and toString.
func checkTypedAttrsState(t *testing.T, s typedAttrsFixture, d *ygo.Doc, reader string) {
	t.Helper()
	if s.V1 != nil {
		if got := hex.EncodeToString(ygo.EncodeStateAsUpdate(d)); got != *s.V1 {
			t.Errorf("V1 state\n got %s\nwant %s", got, *s.V1)
		}
	}
	if got := hex.EncodeToString(ygo.EncodeStateAsUpdateV2(d)); got != s.V2 {
		t.Errorf("V2 state\n got %s\nwant %s", got, s.V2)
	}
	txn := d.WriteTxn()
	defer txn.Commit()
	for root, raw := range s.Maps {
		want := untag(t, raw).(map[string]any)
		got := map[string]any{}
		ygo.MapIn(txn, root).Range(func(k string, v any) bool {
			got[k] = v
			return true
		})
		if err := sameJSValue(got, want); err != nil {
			t.Errorf("map %q: %v", root, err)
		}
	}
	for root, raw := range s.Arrays {
		want := untag(t, raw).([]any)
		a := ygo.ArrayIn(txn, root)
		got := []any{}
		for i := uint64(0); i < a.Len(); i++ {
			got = append(got, a.Get(i))
		}
		if err := sameJSValue(got, want); err != nil {
			t.Errorf("array %q: %v", root, err)
		}
	}
	for root, want := range s.XML {
		f := ygo.XmlFragmentIn(txn, root)
		checkToString(t, s.Name, "root", f.ToString(), f.Branch(), want.ToString, want.ToStringThrows)
		if reader != "" && want.ToString != nil {
			// Also what yjs itself reads from these bytes.
			got, theirs := f.ToString(), s.Readers[reader][root]
			switch {
			case theirs == nil:
				t.Errorf("root %s: no %s reader string recorded", root, reader)
			case knownReaderDifference[s.Name] == reader:
				// Pinned: ygo gives the V1 reader's string, yjs's V2 reader
				// another one. A change on either side shows here.
				if v1 := s.Readers["v1"][root]; v1 == nil || got != *v1 || got == *theirs {
					t.Errorf("root %s: ToString %q, want the V1 reader's %v and not the %s reader's %q", root, got, v1, reader, *theirs)
				}
			case got != *theirs:
				t.Errorf("root %s ToString %q, yjs's %s reader %q", root, got, reader, *theirs)
			}
		}
		for _, el := range want.Elements {
			e, ok := xmlAt(t, f, el.Path).(*ygo.XmlElement)
			if !ok {
				t.Errorf("element %v: not an element", el.Path)
				continue
			}
			wantAttrs := untag(t, el.Attributes).(map[string]any)
			got := e.AttributesAny()
			delete(got, "__proto__") // not an own key of getAttributes()
			if err := sameJSValue(got, wantAttrs); err != nil {
				t.Errorf("element %v attributes: %v", el.Path, err)
			}
			for k, v := range wantAttrs {
				gv, ok := e.GetAttributeAny(k)
				if !ok {
					t.Errorf("element %v GetAttributeAny(%q): not set", el.Path, k)
				} else if err := sameJSValue(gv, v); err != nil {
					t.Errorf("element %v GetAttributeAny(%q): %v", el.Path, k, err)
				}
			}
			for k, has := range el.Has {
				if got := e.HasAttribute(k); got != has {
					t.Errorf("element %v HasAttribute(%q) = %v, want %v", el.Path, k, got, has)
				}
			}
			checkToString(t, s.Name, "element", e.ToString(), e.Branch(), el.ToString, el.ToStringThrows)
		}
	}
}

// checkToString compares ygo's ToString with yjs's toString, or, where
// yjs throws, requires the strict port to fail with the same message and
// ToString to write the scenario's lenient text.
func checkToString(t *testing.T, scenario, kind, got string, br *ygo.Branch, want *string, throws string) {
	t.Helper()
	if want != nil {
		if got != *want {
			t.Errorf("%s ToString\n got %q\nwant %q", kind, got, *want)
		}
		if strict, err := jsview.TypeToString(br); err != nil || strict != *want {
			t.Errorf("%s strict toString = %q, %v; want %q", kind, strict, err, *want)
		}
		return
	}
	if _, err := jsview.TypeToString(br); err == nil || !bytes.Contains([]byte(err.Error()), []byte(throws)) {
		t.Errorf("%s strict toString error %v, want one saying %q", kind, err, throws)
	}
	if lenient, ok := lenientToString[scenario+"|"+kind]; !ok {
		t.Errorf("%s: no lenient ToString recorded where yjs throws %q", kind, throws)
	} else if got != lenient {
		t.Errorf("%s ToString = %q, want %q", kind, got, lenient)
	}
}

// TestTypedAttrs_FromYjsBytes applies each scenario's yjs state, V2 and
// V1, to a fresh document and requires yjs's bytes back, its values, its
// attributes and its toString.
func TestTypedAttrs_FromYjsBytes(t *testing.T) {
	for _, s := range loadTypedAttrsFixtures(t) {
		t.Run(s.Name, func(t *testing.T) {
			formats := map[string]string{"V2": s.V2}
			if s.V1 != nil {
				formats["V1"] = *s.V1
			}
			for name, h := range formats {
				t.Run(name, func(t *testing.T) {
					d := ygo.NewDoc()
					var err error
					if name == "V2" {
						err = ygo.ApplyUpdateV2(d, mustHex(t, h))
					} else {
						err = ygo.ApplyUpdate(d, mustHex(t, h))
					}
					if err != nil {
						t.Fatal(err)
					}
					if name == "V1" && s.V2FromV1 != nil && *s.V2FromV1 != s.V2 {
						// V1 carries format values as JSON: the document
						// read from it is the one yjs reads from it.
						if got := hex.EncodeToString(ygo.EncodeStateAsUpdateV2(d)); got != *s.V2FromV1 {
							t.Errorf("V2 of the V1 reader\n got %s\nwant %s", got, *s.V2FromV1)
						}
						return
					}
					checkTypedAttrsState(t, s, d, strings.ToLower(name))
				})
			}
		})
	}
}

// TestTypedAttrs_WrittenFromGo replays each scenario's ops through ygo's
// API (Map.Set, Array inserts, SetAttributeAny, ...) and requires yjs's
// bytes, values and strings.
func TestTypedAttrs_WrittenFromGo(t *testing.T) {
	replayed := 0
	for _, s := range loadTypedAttrsFixtures(t) {
		if !s.Replay {
			continue
		}
		replayed++
		t.Run(s.Name, func(t *testing.T) {
			checkTypedAttrsState(t, s, replayTypedAttrs(t, s), "")
		})
	}
	if replayed < 40 {
		t.Fatalf("replayed %d scenarios, want at least 40", replayed)
	}
}
