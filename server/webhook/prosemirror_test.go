package webhook

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	ygo "github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/anyval"
)

// fixtures is testdata/webhook-fixtures.json (testdata/gen/gen-webhook.mjs).
type fixtures struct {
	Secret      string `json:"secret"`
	Context     string `json:"context"`
	BodyState   string `json:"bodyState"`
	ProseMirror []struct {
		Name      string   `json:"name"`
		GC        bool     `json:"gc"`
		V2        bool     `json:"v2"`
		Updates   []string `json:"updates"`
		Full      *string  `json:"full"`
		FullError *string  `json:"fullError"`
		Roots     []struct {
			Root  string  `json:"root"`
			JSON  *string `json:"json"`
			Error *string `json:"error"`
		} `json:"roots"`
	} `json:"prosemirror"`
	Headers []struct {
		Raw        string `json:"raw"`
		Headers    string `json:"headers"`
		URL        string `json:"url"`
		Parameters string `json:"parameters"`
	} `json:"headers"`
	Bodies []struct {
		Name     string    `json:"name"`
		Requests []request `json:"requests"`
		Result   *string   `json:"result"`
		Error    *string   `json:"error"`
	} `json:"bodies"`
	Live struct {
		DocumentName  string    `json:"documentName"`
		Query         string    `json:"query"`
		ConnectAnswer string    `json:"connectAnswer"`
		Requests      []request `json:"requests"`
	} `json:"live"`
	Debounces []struct {
		Debounce int64   `json:"debounce"`
		MaxWait  int64   `json:"maxWait"`
		Calls    []int64 `json:"calls"`
		Sent     []struct {
			At   int64 `json:"at"`
			Last int   `json:"last"`
		} `json:"sent"`
	} `json:"debounces"`
}

type request struct {
	Body        string `json:"body"`
	Signature   string `json:"signature"`
	ContentType string `json:"contentType"`
}

func loadFixtures(t *testing.T) *fixtures {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/webhook-fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var f fixtures
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return &f
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestProseMirror_Fixtures: each document, its updates applied one by
// one as a server applies them, gives y-prosemirror 1.3.7's JSON for
// every root, byte for byte, or fails where it throws.
func TestProseMirror_Fixtures(t *testing.T) {
	f := loadFixtures(t)
	if len(f.ProseMirror) < 50 {
		t.Fatalf("%d scenarios: the fixture file is short", len(f.ProseMirror))
	}
	for _, sc := range f.ProseMirror {
		t.Run(sc.Name, func(t *testing.T) {
			d := serverDoc(t, sc.GC, sc.V2, sc.Updates)
			txn := d.ReadTxn()
			roots := txn.RootBranches()
			if len(roots) != len(sc.Roots) {
				names := []string{}
				for n := range roots {
					names = append(names, n)
				}
				t.Errorf("roots %v, want %d", names, len(sc.Roots))
			}
			for _, r := range sc.Roots {
				br := roots[r.Root]
				if br == nil {
					t.Errorf("no root %q", r.Root)
					continue
				}
				got, err := appendFragment(nil, br)
				switch {
				case r.Error != nil:
					if err == nil {
						t.Errorf("root %q: %s, want the error %q", r.Root, got, *r.Error)
					}
				case err != nil:
					t.Errorf("root %q: %v", r.Root, err)
				case string(got) != *r.JSON:
					t.Errorf("root %q\n got  %s\n want %s", r.Root, got, *r.JSON)
				}
			}
			txn.Close()
		})
	}
}

// serverDoc is a server's copy: the updates applied one by one.
func serverDoc(t *testing.T, gc, v2 bool, updates []string) *ygo.Doc {
	t.Helper()
	d := ygo.NewDocWithOptions(ygo.Options{DisableGC: !gc})
	for _, u := range updates {
		apply := ygo.ApplyUpdate
		if v2 {
			apply = ygo.ApplyUpdateV2
		}
		if err := apply(d, mustHex(t, u)); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// TestProseMirrorJSON_Object: ProseMirrorJSON is what Hocuspocus's
// TiptapTransformer.fromYdoc gives for the whole document (every root in
// one object; a root named __proto__ left out, as the assignment sets the
// prototype), in name order where Hocuspocus keeps the document's, and
// fails as a whole when one root fails.
func TestProseMirrorJSON_Object(t *testing.T) {
	f := loadFixtures(t)
	for _, sc := range f.ProseMirror {
		d := serverDoc(t, sc.GC, sc.V2, sc.Updates)
		got, err := ProseMirrorJSON(d)
		if sc.FullError != nil {
			if err == nil {
				t.Errorf("%s: %s, want the error %q", sc.Name, got, *sc.FullError)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", sc.Name, err)
			continue
		}
		if canonical(t, string(got)) != canonical(t, *sc.Full) {
			t.Errorf("%s\n got  %s\n want %s", sc.Name, got, *sc.Full)
		}
		parsed, err := anyval.ParseJSON(got)
		if err != nil {
			t.Fatalf("%s: %v", sc.Name, err)
		}
		obj := parsed.(*anyval.Object)
		for i := 1; i < len(obj.Keys); i++ {
			if obj.Keys[i-1] > obj.Keys[i] && !anyval.IsArrayIndexKey(obj.Keys[i-1]) {
				t.Errorf("%s: roots %v not in name order", sc.Name, obj.Keys)
			}
		}
	}
}

// TestProseMirror_TypedRoot: a root server code typed as a Text or an
// XmlText fails, as Hocuspocus's getXmlFragment throws on a root of
// another type. (A Map or Array root is not told from an untyped one.)
func TestProseMirror_TypedRoot(t *testing.T) {
	for name, typ := range map[string]func(d *ygo.Doc){
		"text":    func(d *ygo.Doc) { ygo.NewText(d, "r") },
		"xmltext": func(d *ygo.Doc) { ygo.NewXmlText(d, "r") },
	} {
		d := ygo.NewDoc()
		typ(d)
		if _, err := ProseMirrorJSON(d); err == nil || !strings.Contains(err.Error(), "different constructor") {
			t.Errorf("%s root: %v, want getXmlFragment's error", name, err)
		}
	}
	d := ygo.NewDoc()
	ygo.NewXmlFragment(d, "r")
	if got, err := ProseMirrorJSON(d); err != nil || string(got) != `{"r":{"type":"doc","content":[]}}` {
		t.Errorf("fragment root: %s %v", got, err)
	}
}

// TestMarkName: y-prosemirror's yattr2markname, /(.*)(--[a-zA-Z0-9+/=]{8})$/.
func TestMarkName(t *testing.T) {
	for in, want := range map[string]string{
		"comment--AbCd12+/": "comment",
		"comment--AbCd12==": "comment",
		"c--a--12345678":    "c--a",
		"x--1234567":        "x--1234567",
		"x--123456789":      "x--123456789",
		"x--1234567!":       "x--1234567!",
		"--12345678":        "",
		"bold":              "bold",
	} {
		if got := markName(in); got != want {
			t.Errorf("markName(%q) = %q, want %q", in, got, want)
		}
	}
}

// BenchmarkProseMirror_FragmentedText converts a text of one-character
// items that do not merge (each typed before the last), which a string
// built by += copies quadratically.
func BenchmarkProseMirror_FragmentedText(b *testing.B) {
	d := ygo.NewDoc()
	f := ygo.NewXmlFragment(d, "default")
	txn := d.WriteTxn()
	p := f.InsertXmlElement(txn, 0, "paragraph")
	x := p.InsertXmlText(txn, 0)
	txn.Commit()
	for i := 0; i < 20000; i++ {
		txn := d.WriteTxn()
		_ = x.Insert(txn, 0, "a")
		txn.Commit()
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ProseMirrorJSON(d); err != nil {
			b.Fatal(err)
		}
	}
}
