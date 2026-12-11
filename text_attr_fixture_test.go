package ygo_test

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/Deln0r/ygo"
)

// testdata/text-attr-fixtures.json: attributes of a text as a whole (yjs
// YText setAttribute / removeAttribute / getAttributes) on a root text, a
// nested text and an XmlText, from yjs 13.6.33. The ops are replayed
// through ygo's API (state bytes, attributes after each transaction) and
// the updates applied to a receiver (attributes, the keys its observer
// sees).

type textAttrFile struct {
	Scenarios []textAttrScenario `json:"scenarios"`
}

type textAttrScenario struct {
	Name        string `json:"name"`
	Target      string `json:"target"`
	Txns        [][]textAttrOp
	SetupUpdate string `json:"setup_update"`
	Updates     []struct{ V1, V2 string }
	Attributes  []json.RawMessage `json:"attributes"`
	Keys        []json.RawMessage `json:"keys"`
	StateV1     string            `json:"state_v1"`
	StateV2     string            `json:"state_v2"`
	Delta       string            `json:"delta"`
}

type textAttrOp struct {
	Op    string `json:"op"`
	Key   string `json:"key"`
	Value any    `json:"value"`
	Hex   string `json:"hex"`
	Index uint64 `json:"index"`
	Text  string `json:"text"`
}

func textAttrTarget(t *testing.T, d *ygo.Doc, kind string) *ygo.Text {
	t.Helper()
	switch kind {
	case "root":
		return ygo.NewText(d, "t")
	case "nested":
		x, _ := ygo.NewMap(d, "m").Get("t").(*ygo.Text)
		if x == nil {
			t.Fatal("no nested text")
		}
		return x
	default:
		x, _ := ygo.NewXmlFragment(d, "x").Get(0).(*ygo.XmlText)
		if x == nil {
			t.Fatal("no XmlText")
		}
		return &x.Text
	}
}

func canonAttrs(m map[string]any) string {
	return deepJSON(canonMeta(m))
}

// compactJSON writes a fixture's JSON as deepJSON writes ygo's.
func compactJSON(raw json.RawMessage) string {
	var v any
	_ = json.Unmarshal(raw, &v)
	return deepJSON(v)
}

func TestTextAttrs_Fixtures(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "text-attr-fixtures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f textAttrFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Scenarios) == 0 {
		t.Fatal("no scenarios")
	}
	for _, sc := range f.Scenarios {
		t.Run(sc.Name+"/writer", func(t *testing.T) {
			d := ygo.NewDocWithOptions(ygo.Options{ClientID: 5})
			m := ygo.NewMap(d, "m")
			x := ygo.NewXmlFragment(d, "x")
			txn := d.WriteTxn()
			switch sc.Target {
			case "nested":
				m.SetText(txn, "t")
			case "xml":
				x.InsertXmlText(txn, 0)
			}
			txn.Commit()
			if got := hex.EncodeToString(ygo.EncodeStateAsUpdate(d)); got != sc.SetupUpdate {
				t.Fatalf("setup\n got %s\nwant %s", got, sc.SetupUpdate)
			}
			target := textAttrTarget(t, d, sc.Target)
			for i, ops := range sc.Txns {
				txn := d.WriteTxn()
				for _, op := range ops {
					switch op.Op {
					case "set":
						target.SetAttribute(txn, op.Key, metaFromJSON(op.Value))
					case "setBytes":
						b, _ := hex.DecodeString(op.Hex)
						target.SetAttribute(txn, op.Key, b)
					case "remove":
						target.RemoveAttribute(txn, op.Key)
					case "insert":
						if err := target.Insert(txn, op.Index, op.Text); err != nil {
							t.Fatal(err)
						}
					}
				}
				txn.Commit()
				if got, want := canonAttrs(target.Attributes()), compactJSON(sc.Attributes[i]); got != want {
					t.Errorf("attributes after txn %d\n got %s\nwant %s", i, got, want)
				}
			}
			if got := hex.EncodeToString(ygo.EncodeStateAsUpdate(d)); got != sc.StateV1 {
				t.Errorf("state V1\n got %s\nwant %s", got, sc.StateV1)
			}
			if got := hex.EncodeToString(ygo.EncodeStateAsUpdateV2(d)); got != sc.StateV2 {
				t.Errorf("state V2\n got %s\nwant %s", got, sc.StateV2)
			}
			var delta []struct{ Insert string }
			_ = json.Unmarshal([]byte(sc.Delta), &delta)
			var want strings.Builder
			for _, op := range delta {
				want.WriteString(op.Insert)
			}
			if target.String() != want.String() {
				t.Errorf("text %q, want %q", target.String(), want.String())
			}
		})
		for _, v2 := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/receiver/v2=%v", sc.Name, v2), func(t *testing.T) {
				d := ygo.NewDocWithOptions(ygo.Options{ClientID: 9})
				ygo.NewMap(d, "m")
				ygo.NewXmlFragment(d, "x")
				setup, _ := hex.DecodeString(sc.SetupUpdate)
				if err := ygo.ApplyUpdate(d, setup); err != nil {
					t.Fatal(err)
				}
				target := textAttrTarget(t, d, sc.Target)
				var keys []string
				target.Observe(func(e *ygo.TextEvent) {
					names := make([]string, 0, len(e.Keys))
					for k := range e.Keys {
						names = append(names, k)
					}
					sort.Strings(names)
					list := []any{}
					for _, k := range names {
						c := e.Keys[k]
						old := canonMeta(c.OldValue)
						if c.Action == "add" {
							old = map[string]any{"$undefined": true}
						}
						list = append(list, []any{k, c.Action, old})
					}
					keys = append(keys, deepJSON(list))
				})
				for i, u := range sc.Updates {
					raw, apply := u.V1, ygo.ApplyUpdate
					if v2 {
						raw, apply = u.V2, ygo.ApplyUpdateV2
					}
					b, _ := hex.DecodeString(raw)
					if err := apply(d, b); err != nil {
						t.Fatal(err)
					}
					if got, want := canonAttrs(target.Attributes()), compactJSON(sc.Attributes[i]); got != want {
						t.Errorf("attributes after update %d\n got %s\nwant %s", i, got, want)
					}
				}
				want := make([]string, len(sc.Keys))
				for i, k := range sc.Keys {
					var v any
					_ = json.Unmarshal(k, &v)
					want[i] = deepJSON(v)
				}
				if strings.Join(keys, "\n") != strings.Join(want, "\n") {
					t.Errorf("keys\n got %v\nwant %v", keys, want)
				}
			})
		}
	}
}

// GetAttribute reads one attribute, a stored null included.
func TestTextAttrs_GetAttribute(t *testing.T) {
	d := ygo.NewDoc()
	x := ygo.NewText(d, "t")
	txn := d.WriteTxn()
	x.SetAttribute(txn, "a", "1")
	x.SetAttribute(txn, "n", nil)
	txn.Commit()
	if v, ok := x.GetAttribute("a"); !ok || v != "1" {
		t.Errorf("a = %v, %v", v, ok)
	}
	if v, ok := x.GetAttribute("n"); !ok || v != nil {
		t.Errorf("n = %v, %v; want nil, true", v, ok)
	}
	if _, ok := x.GetAttribute("missing"); ok {
		t.Error("missing attribute reads as set")
	}
}

// A value lib0 cannot write panics before the text changes.
func TestTextAttrs_UnsupportedValuePanics(t *testing.T) {
	d := ygo.NewDoc()
	x := ygo.NewText(d, "t")
	txn := d.WriteTxn()
	func() {
		defer func() {
			err, _ := recover().(error)
			if !errors.Is(err, ygo.ErrUnsupportedValue) {
				t.Errorf("recovered %v, want ErrUnsupportedValue", err)
			}
		}()
		x.SetAttribute(txn, "bad", struct{ A int }{1})
	}()
	txn.Commit()
	if len(x.Attributes()) != 0 {
		t.Errorf("attributes %v after a refused value", x.Attributes())
	}
}
