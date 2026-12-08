package webhook

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"

	ygo "github.com/Deln0r/ygo"
)

type schemaDump struct {
	Nodes []struct {
		Name  string     `json:"name"`
		Attrs []attrDump `json:"attrs"`
	} `json:"nodes"`
	Marks []struct {
		Name        string     `json:"name"`
		Attrs       []attrDump `json:"attrs"`
		Overlapping bool       `json:"overlapping"`
	} `json:"marks"`
}

type attrDump struct {
	Name     string          `json:"name"`
	Default  json.RawMessage `json:"default"`
	Required bool            `json:"required"`
}

// schemaFrom builds a Schema from a dump of a ProseMirror schema
// (gen-webhook.mjs schemaOf).
func schemaFrom(t *testing.T, d schemaDump) *Schema {
	t.Helper()
	attrs := func(list []attrDump) []AttrSpec {
		var out []AttrSpec
		for _, a := range list {
			spec := AttrSpec{Name: a.Name, Required: a.Required}
			if !a.Required {
				var v any
				if err := json.Unmarshal(a.Default, &v); err != nil {
					t.Fatal(err)
				}
				if f, ok := v.(float64); ok && f == math.Trunc(f) && math.Abs(f) <= 0x7FFFFFFF {
					v = int64(f)
				}
				spec.Default = v
			}
			out = append(out, spec)
		}
		return out
	}
	s := &Schema{}
	for _, n := range d.Nodes {
		s.Nodes = append(s.Nodes, NodeSpec{Name: n.Name, Attrs: attrs(n.Attrs)})
	}
	for _, m := range d.Marks {
		s.Marks = append(s.Marks, MarkSpec{Name: m.Name, Attrs: attrs(m.Attrs), Overlapping: m.Overlapping})
	}
	return s
}

type toYdocFixtures struct {
	StarterKit schemaDump `json:"starterKit"`
	Custom     schemaDump `json:"custom"`
	Cases      []struct {
		Name   string `json:"name"`
		Schema string `json:"schema"`
		Field  string `json:"field"`
		JSON   string `json:"json"`
		V1     string `json:"v1"`
		Back   string `json:"back"`
		Error  string `json:"error"`
	} `json:"cases"`
}

func loadToYdoc(t *testing.T) toYdocFixtures {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/webhook-fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		ToYdoc toYdocFixtures `json:"toYdoc"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.ToYdoc.Cases) == 0 {
		t.Fatal("no toYdoc cases")
	}
	return f.ToYdoc
}

// TestStarterKitSchema_MatchesTiptap: StarterKitSchema is getSchema([StarterKit])
// of @tiptap/starter-kit 3.35.2 (the dump CI regenerates).
func TestStarterKitSchema_MatchesTiptap(t *testing.T) {
	f := loadToYdoc(t)
	if got, want := StarterKitSchema(), schemaFrom(t, f.StarterKit); !reflect.DeepEqual(got, want) {
		t.Errorf("StarterKitSchema\n got %+v\nwant %+v", got, want)
	}
}

// toYdocKnown names the cases whose bytes differ from yjs's, and why.
var toYdocKnown = map[string]string{
	// An object-valued node attribute is written through SetAttributeAny,
	// which writes a Go map's keys in ascending order (README, key order of
	// objects built in Go); yjs writes the JSON's order.
	"object and array attrs": "object attribute keys written in ascending order",
}

// TestProseMirrorToYdoc_Fixtures: each document converts to TiptapTransformer's
// bytes with the same client ID (y-prosemirror's prosemirrorToYXmlFragment
// after Node.fromJSON), reads back as y-prosemirror reads it, or fails with
// Node.fromJSON's error.
func TestProseMirrorToYdoc_Fixtures(t *testing.T) {
	f := loadToYdoc(t)
	schemas := map[string]*Schema{"starterkit": StarterKitSchema(), "custom": schemaFrom(t, f.Custom)}
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			u, err := ProseMirrorToYdoc(schemas[c.Schema], c.Field, []byte(c.JSON), 7)
			if c.Error != "" {
				if err == nil || !strings.HasSuffix(err.Error(), c.Error) {
					t.Fatalf("error %v, want one ending %q", err, c.Error)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			reason, known := toYdocKnown[c.Name]
			got := hex.EncodeToString(u)
			switch {
			case known && got == c.V1:
				t.Errorf("now equal to yjs's bytes; drop %q from toYdocKnown (%s)", c.Name, reason)
			case !known && got != c.V1:
				t.Errorf("V1\n got %s\nwant %s", got, c.V1)
			}
			// Read back from ygo's own bytes. A pinned case differs only
			// in what its reason says: it reads back as the same JSON
			// but for the key order of objects.
			d := serverDoc(t, true, false, []string{got})
			txn := d.ReadTxn()
			br := txn.RootBranches()[c.Field]
			if br == nil {
				txn.Close()
				if c.Back != `{"type":"doc","content":[]}` {
					t.Fatalf("no root %q", c.Field)
				}
				return
			}
			back, err := appendFragment(nil, br)
			txn.Close()
			if err != nil {
				t.Fatal(err)
			}
			if known {
				var g, w any
				if json.Unmarshal(back, &g) != nil || json.Unmarshal([]byte(c.Back), &w) != nil || !reflect.DeepEqual(g, w) {
					t.Errorf("read back, keys in any order\n got %s\nwant %s", back, c.Back)
				}
				return
			}
			if k, ok := readBackKnown[c.Name]; ok {
				switch string(back) {
				case c.Back:
					t.Errorf("now reads back as yjs does; drop %q from readBackKnown (%s)", c.Name, k.reason)
				case k.back:
				default:
					t.Errorf("read back\n got %s\nwant %s (yjs: %s; %s)", back, k.back, c.Back, k.reason)
				}
				return
			}
			if string(back) != c.Back {
				t.Errorf("read back\n got %s\nwant %s", back, c.Back)
			}
		})
	}
}

// readBackKnown names the cases whose bytes are yjs's but which ygo reads
// back otherwise: what ygo reads, and why.
var readBackKnown = map[string]struct{ back, reason string }{
	// docs/tech-debt.md, "Wire details yjs reads that ygo does not" (2):
	// the JSON of a format value decodes an escaped lone surrogate as
	// U+FFFD, so two keys that differ only there become one (the last).
	"lone surrogate keys stay apart in the hash": {
		back:   `{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"x","marks":[{"type":"comment","attrs":{"id":null,"data":{"` + "\ufffd" + `":2}}}]}]}]}`,
		reason: "format value keys with lone surrogates merge on decoding",
	},
}

// TestProseMirrorToYdoc_ClientIDRange: a ygo document cannot be given
// client ID 0 (zero draws a random one), so 0 is refused, as is an ID a
// JavaScript peer cannot read exactly; the bounds convert.
func TestProseMirrorToYdoc_ClientIDRange(t *testing.T) {
	for _, id := range []uint64{0, ygo.MaxClientID + 1} {
		if _, err := ProseMirrorToYdoc(nil, "default", []byte(pmHello), id); err == nil {
			t.Errorf("client ID %d accepted", id)
		}
	}
	for _, id := range []uint64{1, ygo.MaxClientID} {
		a, err := ProseMirrorToYdoc(nil, "default", []byte(pmHello), id)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := ProseMirrorToYdoc(nil, "default", []byte(pmHello), id)
		if !bytes.Equal(a, b) {
			t.Errorf("client ID %d: two conversions differ", id)
		}
	}
}
