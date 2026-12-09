package ygo_test

import (
	"bytes"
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

// The fixtures in testdata/deep-event-fixtures.json record the events yjs
// 13.6.33 gives shallow and deep observers on XML nodes and texts (with
// shared types embedded in them), with their paths, for a writer's own
// edits and for a receiver applying the writer's updates. This test applies
// the same updates (V1, then V2) to a receiver and, where ygo has the API
// for every op, replays the edits on a writer, and compares the logs.

type deepEventFile struct {
	Scenarios []deepEventScenario `json:"scenarios"`
}

type deepEventScenario struct {
	Name           string         `json:"name"`
	Local          bool           `json:"local"`
	SetupOps       []deepEventOp  `json:"setup_ops"`
	Observers      []deepObserver `json:"observers"`
	Txns           [][]deepEventOp
	SetupUpdate    string `json:"setup_update"`
	Updates        []struct{ V1, V2 string }
	ExpectedLocal  []string `json:"expected_local"`
	ExpectedRemote []string `json:"expected_remote"`
}

type deepEventOp struct {
	Op     string         `json:"op"`
	Path   []any          `json:"path"`
	Index  uint64         `json:"index"`
	Length uint64         `json:"length"`
	Name   string         `json:"name"`
	Key    string         `json:"key"`
	Value  any            `json:"value"`
	Text   string         `json:"text"`
	Attrs  map[string]any `json:"attrs"`
}

type deepObserver struct {
	Kind string `json:"kind"`
	Path []any  `json:"path"`
	Name string `json:"name"`
}

func TestDeepEvents_Fixtures(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "deep-event-fixtures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f deepEventFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Scenarios) == 0 {
		t.Fatal("no scenarios")
	}
	for _, sc := range f.Scenarios {
		for _, v2 := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/remote/v2=%v", sc.Name, v2), func(t *testing.T) {
				d := ygo.NewDocWithOptions(ygo.Options{ClientID: 9})
				roots := newDeepRoots(d)
				if err := ygo.ApplyUpdate(d, deepHex(t, sc.SetupUpdate)); err != nil {
					t.Fatal(err)
				}
				var log []string
				watchDeep(t, roots, sc.Observers, &log)
				for _, u := range sc.Updates {
					log = append(log, "--")
					raw := u.V1
					if v2 {
						raw = u.V2
					}
					apply := ygo.ApplyUpdate
					if v2 {
						apply = ygo.ApplyUpdateV2
					}
					if err := apply(d, deepHex(t, raw)); err != nil {
						t.Fatal(err)
					}
				}
				compareDeepLogs(t, log, sc.ExpectedRemote)
			})
		}
		if !sc.Local {
			continue
		}
		t.Run(sc.Name+"/local", func(t *testing.T) {
			d := ygo.NewDocWithOptions(ygo.Options{ClientID: 7})
			roots := newDeepRoots(d)
			runDeepOps(t, d, roots, sc.SetupOps)
			var log []string
			watchDeep(t, roots, sc.Observers, &log)
			for _, txn := range sc.Txns {
				log = append(log, "--")
				runDeepOps(t, d, roots, txn)
			}
			compareDeepLogs(t, log, sc.ExpectedLocal)
		})
	}
}

func deepHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func compareDeepLogs(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("log differs\n got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// deepRoots are the scenario's root types, made before any transaction.
type deepRoots struct {
	x *ygo.XmlFragment
	t *ygo.Text
	m *ygo.Map
	a *ygo.Array
}

func newDeepRoots(d *ygo.Doc) deepRoots {
	return deepRoots{x: ygo.NewXmlFragment(d, "x"), t: ygo.NewText(d, "t"), m: ygo.NewMap(d, "m"), a: ygo.NewArray(d, "a")}
}

func (r deepRoots) resolve(t *testing.T, path []any) any {
	t.Helper()
	var cur any
	switch path[0] {
	case "x":
		cur = r.x
	case "t":
		cur = r.t
	case "m":
		cur = r.m
	case "a":
		cur = r.a
	default:
		t.Fatalf("unknown root %v", path[0])
	}
	for _, seg := range path[1:] {
		switch c := cur.(type) {
		case *ygo.XmlFragment:
			cur = c.Get(uint64(seg.(float64)))
		case *ygo.XmlElement:
			cur = c.Get(uint64(seg.(float64)))
		case *ygo.Map:
			cur = c.Get(seg.(string))
		case *ygo.Array:
			cur = c.Get(uint64(seg.(float64)))
		case *ygo.Text:
			cur = textEmbedAt(c, uint64(seg.(float64)))
		case *ygo.XmlText:
			cur = textEmbedAt(&c.Text, uint64(seg.(float64)))
		default:
			t.Fatalf("cannot descend into %T at %v", cur, path)
		}
		if cur == nil {
			t.Fatalf("no type at %v", path)
		}
	}
	return cur
}

// textEmbedAt is the embedded value at UTF-16 index i of a text.
func textEmbedAt(x *ygo.Text, i uint64) any {
	var pos uint64
	for _, op := range x.ToDelta() {
		if op.Embed == nil {
			pos += utf16Len(op.Insert)
			continue
		}
		if pos == i {
			return op.Embed
		}
		pos++
	}
	return nil
}

func utf16Len(s string) uint64 {
	var n uint64
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func runDeepOps(t *testing.T, d *ygo.Doc, roots deepRoots, ops []deepEventOp) {
	t.Helper()
	txn := d.WriteTxn()
	defer txn.Commit()
	for _, op := range ops {
		target := roots.resolve(t, op.Path)
		switch op.Op {
		case "insertElement":
			switch p := target.(type) {
			case *ygo.XmlFragment:
				p.InsertXmlElement(txn, op.Index, op.Name)
			case *ygo.XmlElement:
				p.InsertXmlElement(txn, op.Index, op.Name)
			}
		case "insertXmlText":
			switch p := target.(type) {
			case *ygo.XmlFragment:
				p.InsertXmlText(txn, op.Index)
			case *ygo.XmlElement:
				p.InsertXmlText(txn, op.Index)
			}
		case "setAttr":
			if s, ok := op.Value.(string); ok {
				target.(*ygo.XmlElement).SetAttribute(txn, op.Key, s)
			} else {
				target.(*ygo.XmlElement).SetAttributeAny(txn, op.Key, op.Value)
			}
		case "removeAttr":
			target.(*ygo.XmlElement).RemoveAttribute(txn, op.Key)
		case "delete":
			switch p := target.(type) {
			case *ygo.XmlFragment:
				p.Delete(txn, op.Index, op.Length)
			case *ygo.XmlElement:
				p.Delete(txn, op.Index, op.Length)
			case *ygo.XmlText:
				if err := p.Delete(txn, op.Index, op.Length); err != nil {
					t.Fatal(err)
				}
			case *ygo.Text:
				if err := p.Delete(txn, op.Index, op.Length); err != nil {
					t.Fatal(err)
				}
			}
		case "insert":
			x := asText(target)
			var err error
			if op.Attrs != nil {
				err = x.InsertWithAttributes(txn, op.Index, op.Text, op.Attrs)
			} else {
				err = x.Insert(txn, op.Index, op.Text)
			}
			if err != nil {
				t.Fatal(err)
			}
		case "format":
			if err := asText(target).Format(txn, op.Index, op.Length, op.Attrs); err != nil {
				t.Fatal(err)
			}
		case "set":
			target.(*ygo.Map).Set(txn, op.Key, op.Value)
		case "setMap":
			target.(*ygo.Map).SetMap(txn, op.Key)
		case "push":
			target.(*ygo.Array).Push(txn, op.Value)
		default:
			t.Fatalf("op %s has no local form", op.Op)
		}
	}
}

func asText(v any) *ygo.Text {
	switch x := v.(type) {
	case *ygo.Text:
		return x
	case *ygo.XmlText:
		return &x.Text
	}
	return nil
}

func watchDeep(t *testing.T, roots deepRoots, observers []deepObserver, log *[]string) {
	t.Helper()
	for _, o := range observers {
		name := o.Name
		target := roots.resolve(t, o.Path)
		if o.Kind == "deep" {
			fn := func(evs []any) {
				descs := make([]any, len(evs))
				for i, e := range evs {
					descs[i] = deepDesc(e)
				}
				*log = append(*log, "deep "+name+" "+deepJSON(descs))
			}
			switch x := target.(type) {
			case *ygo.XmlFragment:
				x.ObserveDeep(fn)
			case *ygo.XmlElement:
				x.ObserveDeep(fn)
			case *ygo.Text:
				x.ObserveDeep(fn)
			case *ygo.XmlText:
				x.ObserveDeep(fn)
			case *ygo.Map:
				x.ObserveDeep(fn)
			case *ygo.Array:
				x.ObserveDeep(fn)
			default:
				t.Fatalf("no ObserveDeep on %T", target)
			}
			continue
		}
		rec := func(e any) { *log = append(*log, "observe "+name+" "+deepJSON(deepDesc(e))) }
		switch x := target.(type) {
		case *ygo.XmlFragment:
			x.Observe(func(e *ygo.XmlEvent) { rec(e) })
		case *ygo.XmlElement:
			x.Observe(func(e *ygo.XmlEvent) { rec(e) })
		case *ygo.Text:
			x.Observe(func(e *ygo.TextEvent) { rec(e) })
		case *ygo.XmlText:
			x.Observe(func(e *ygo.TextEvent) { rec(e) })
		case *ygo.Map:
			x.Observe(func(e *ygo.MapEvent) { rec(e) })
		case *ygo.Array:
			x.Observe(func(e *ygo.ArrayEvent) { rec(e) })
		default:
			t.Fatalf("no Observe on %T", target)
		}
	}
}

// deepJSON writes v as JSON.stringify does: no HTML escaping.
func deepJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// deepVal is the generator's val: a shared type by its kind.
func deepVal(v any) any {
	switch x := v.(type) {
	case *ygo.XmlElement:
		return "$xml:" + x.NodeName()
	case *ygo.XmlText:
		return "$xt"
	case *ygo.XmlFragment:
		return "$frag"
	case *ygo.Text:
		return "$text"
	case *ygo.Map:
		return "$map"
	case *ygo.Array:
		return "$array"
	case *ygo.Doc:
		return "$doc:" + x.GUID()
	}
	return v
}

type deepOp struct {
	Insert     any            `json:"insert,omitempty"`
	Delete     uint64         `json:"delete,omitempty"`
	Retain     uint64         `json:"retain,omitempty"`
	Attributes map[string]any `json:"attributes,omitempty"`
}

func deepKeys(keys map[string]ygo.KeyChange) [][]any {
	names := make([]string, 0, len(keys))
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	out := [][]any{}
	for _, k := range names {
		c := keys[k]
		out = append(out, []any{k, c.Action, deepVal(c.OldValue)})
	}
	return out
}

func deepArrDelta(delta []ygo.ArrayDeltaOp) []deepOp {
	out := []deepOp{}
	for _, d := range delta {
		switch {
		case d.Insert != nil:
			vals := make([]any, len(d.Insert))
			for i, v := range d.Insert {
				vals[i] = deepVal(v)
			}
			out = append(out, deepOp{Insert: vals})
		case d.Delete > 0:
			out = append(out, deepOp{Delete: uint64(d.Delete)})
		default:
			out = append(out, deepOp{Retain: uint64(d.Retain)})
		}
	}
	return out
}

func deepPath(p []any) []any {
	if p == nil {
		return []any{}
	}
	return p
}

func deepDesc(e any) any {
	type xmlDesc struct {
		Kind              string   `json:"kind"`
		Target            any      `json:"target"`
		Path              []any    `json:"path"`
		Delta             []deepOp `json:"delta"`
		Keys              [][]any  `json:"keys"`
		ChildListChanged  bool     `json:"childListChanged"`
		AttributesChanged []string `json:"attributesChanged"`
	}
	type textDesc struct {
		Kind  string   `json:"kind"`
		Path  []any    `json:"path"`
		Delta []deepOp `json:"delta"`
		Keys  [][]any  `json:"keys"`
	}
	type mapDesc struct {
		Kind string  `json:"kind"`
		Path []any   `json:"path"`
		Keys [][]any `json:"keys"`
	}
	type arrDesc struct {
		Kind  string   `json:"kind"`
		Path  []any    `json:"path"`
		Delta []deepOp `json:"delta"`
	}
	switch x := e.(type) {
	case *ygo.XmlEvent:
		attrs := make([]string, 0, len(x.AttributesChanged))
		for k := range x.AttributesChanged {
			attrs = append(attrs, k)
		}
		sort.Strings(attrs)
		return xmlDesc{"xml", deepVal(x.Target), deepPath(x.Path), deepArrDelta(x.Delta), deepKeys(x.Keys), x.ChildListChanged, attrs}
	case *ygo.TextEvent:
		delta := []deepOp{}
		for _, op := range x.ReadDelta() {
			o := deepOp{Attributes: op.Attributes}
			switch {
			case op.Embed != nil:
				o.Insert = deepVal(op.Embed)
			case op.Insert != "":
				o.Insert = op.Insert
			case op.Delete > 0:
				o.Delete = op.Delete
			default:
				o.Retain = op.Retain
			}
			if len(o.Attributes) == 0 {
				o.Attributes = nil
			}
			delta = append(delta, o)
		}
		return textDesc{"text", deepPath(x.Path), delta, deepKeys(x.Keys)}
	case *ygo.MapEvent:
		return mapDesc{"map", deepPath(x.Path), deepKeys(x.Keys)}
	case *ygo.ArrayEvent:
		return arrDesc{"array", deepPath(x.Path), deepArrDelta(x.Delta)}
	}
	return fmt.Sprintf("%T", e)
}

// A shared type a peer embedded in a text is an embed of ToDelta and of
// Range, at its place, as yjs toDelta gives it.
func TestText_EmbeddedTypeInDeltaAndRange(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "deep-event-fixtures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f deepEventFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	for _, sc := range f.Scenarios {
		if sc.Name != "text-embedded-types" {
			continue
		}
		d := ygo.NewDoc()
		x := ygo.NewText(d, "t")
		if err := ygo.ApplyUpdate(d, deepHex(t, sc.SetupUpdate)); err != nil {
			t.Fatal(err)
		}
		// yjs: "a😀", a map, an array, "b" (the embeds went in at UTF-16 index 3).
		var got []string
		for _, op := range x.ToDelta() {
			if op.Embed != nil {
				got = append(got, fmt.Sprint(deepVal(op.Embed)))
			} else {
				got = append(got, op.Insert)
			}
		}
		if want := []string{"a😀", "$map", "$array", "b"}; strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("ToDelta %q, want %q", got, want)
		}
		got = nil
		x.Range(func(kind ygo.ChunkKind, v any, _ ygo.Attrs) bool {
			if kind == ygo.ChunkEmbed {
				got = append(got, fmt.Sprint(deepVal(v)))
			} else {
				got = append(got, v.(string))
			}
			return true
		})
		if want := []string{"a😀", "$map", "$array", "b"}; strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("Range %q, want %q", got, want)
		}
		if m, ok := textEmbedAt(x, 3).(*ygo.Map); !ok || m.Get("k") != int64(1) {
			t.Fatalf("embedded map %v", textEmbedAt(x, 3))
		}
		// The delta cannot be applied elsewhere as it is: a shared type is
		// refused, not turned into an empty object.
		other := ygo.NewDoc()
		ot := ygo.NewText(other, "t")
		txn := other.WriteTxn()
		err := ot.ApplyDelta(txn, x.ToDelta())
		err2 := ot.InsertEmbed(txn, 0, textEmbedAt(x, 3))
		txn.Commit()
		if !errors.Is(err, ygo.ErrSharedTypeEmbed) || !errors.Is(err2, ygo.ErrSharedTypeEmbed) {
			t.Fatalf("errors %v, %v; want ErrSharedTypeEmbed", err, err2)
		}
		return
	}
	t.Fatal("scenario text-embedded-types not found")
}
