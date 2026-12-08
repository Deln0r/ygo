package ygo_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/Deln0r/ygo"
)

// unsupportedValues are values lib0 Any cannot write. Before 1.64.0 the
// setters stored them and every later encode of the document panicked.
func unsupportedValues() map[string]any {
	type record struct{ A int }
	cyclic := []any{nil}
	cyclic[0] = cyclic
	other := ygo.NewDoc()
	txn := other.WriteTxn()
	wrapper := ygo.MapIn(txn, "o")
	txn.Commit()
	return map[string]any{
		"[]string":           []string{"a"},
		"map[string]string":  map[string]string{"a": "b"},
		"uint64":             uint64(5),
		"int8":               int8(1),
		"struct":             record{A: 1},
		"pointer":            new(int),
		"channel":            make(chan int),
		"json.RawMessage":    json.RawMessage(`{"a":1}`),
		"shared type":        wrapper,
		"struct in []any":    []any{1, record{}},
		"[]string in object": map[string]any{"x": map[string]any{"y": []string{"z"}}},
		"cyclic":             cyclic,
	}
}

// setters are every API that stores a caller's value as an Any value.
var setters = map[string]func(txn *ygo.TransactionMut, v any){
	"Map.Set": func(txn *ygo.TransactionMut, v any) { ygo.MapIn(txn, "m").Set(txn, "k", v) },
	"Array.Insert": func(txn *ygo.TransactionMut, v any) {
		ygo.ArrayIn(txn, "a").Insert(txn, 1, v)
	},
	"Array.InsertRange after a good value": func(txn *ygo.TransactionMut, v any) {
		ygo.ArrayIn(txn, "a").InsertRange(txn, 1, []any{"good", []byte{1}, v})
	},
	"Array.Push": func(txn *ygo.TransactionMut, v any) { ygo.ArrayIn(txn, "a").Push(txn, "good", v) },
	"XmlElement.SetAttributeAny": func(txn *ygo.TransactionMut, v any) {
		ygo.XmlFragmentIn(txn, "x").Get(0).(*ygo.XmlElement).SetAttributeAny(txn, "k", v)
	},
}

// TestSetters_RejectUnsupportedValues: every setter panics with
// ErrUnsupportedValue before the document changes, as yjs throws before an
// item exists. The document keeps its bytes, its clock and its value, and
// no update or event is emitted.
func TestSetters_RejectUnsupportedValues(t *testing.T) {
	for sname, set := range setters {
		for vname, v := range unsupportedValues() {
			t.Run(sname+"/"+vname, func(t *testing.T) {
				d := ygo.NewDocWithOptions(ygo.Options{ClientID: 9})
				txn := d.WriteTxn()
				ygo.MapIn(txn, "m").Set(txn, "k", "before")
				// Two values in one item, so an insert at 1 would split it.
				ygo.ArrayIn(txn, "a").InsertRange(txn, 0, []any{"x", "y"})
				el := ygo.XmlFragmentIn(txn, "x").InsertXmlElement(txn, 0, "p")
				el.SetAttributeAny(txn, "k", 2)
				txn.Commit()
				before := ygo.EncodeStateAsUpdate(d)
				beforeSV := ygo.EncodeStateVector(d)
				updates := 0
				d.OnUpdate(func([]byte, any) { updates++ })

				var got any
				func() {
					txn := d.WriteTxn()
					defer txn.Commit()
					clock := txn.Store().GetClock(d.ClientID())
					defer func() {
						got = recover()
						// Before the commit, which would merge back a split
						// the refused call made: nothing changed at all.
						if c := txn.Store().GetClock(d.ClientID()); c != clock {
							t.Errorf("clock %d after the refused call, was %d", c, clock)
						}
						head := ygo.ArrayIn(txn, "a").Branch().Start
						if head == nil || head.Len != 2 || head.Right != nil {
							t.Errorf("the array's item was split or joined by the refused call")
						}
					}()
					set(txn, v)
				}()
				err, ok := got.(error)
				if !ok || !errors.Is(err, ygo.ErrUnsupportedValue) {
					t.Fatalf("recovered %v, want an error wrapping ErrUnsupportedValue", got)
				}
				if updates != 0 {
					t.Errorf("%d updates emitted", updates)
				}
				if after := ygo.EncodeStateAsUpdate(d); !bytes.Equal(after, before) {
					t.Errorf("state changed:\n got %x\nwant %x", after, before)
				}
				if sv := ygo.EncodeStateVector(d); !bytes.Equal(sv, beforeSV) {
					t.Errorf("state vector changed: %x, was %x", sv, beforeSV)
				}
				_ = ygo.EncodeStateAsUpdateV2(d) // encodes, as it did not before 1.64.0
			})
		}
	}
}

// TestSetters_ErrorNamesTheValue: the panic names the setter and the type.
func TestSetters_ErrorNamesTheValue(t *testing.T) {
	d := ygo.NewDoc()
	txn := d.WriteTxn()
	defer txn.Commit()
	defer func() {
		msg := fmt.Sprint(recover())
		for _, want := range []string{"Map.Set", "[]string", "unsupported value"} {
			if !bytes.Contains([]byte(msg), []byte(want)) {
				t.Errorf("panic %q does not say %q", msg, want)
			}
		}
	}()
	ygo.MapIn(txn, "m").Set(txn, "k", []string{"a"})
}

// TestBinary_EmptyStaysEmpty: an empty or nil []byte is stored as an empty
// buffer (yjs's Uint8Array(0)) and reads back as a non-nil empty []byte
// after a round trip, an undo, a redo and in events.
func TestBinary_EmptyStaysEmpty(t *testing.T) {
	for name, in := range map[string][]byte{"empty": {}, "nil": nil} {
		t.Run(name, func(t *testing.T) {
			d := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
			txn := d.WriteTxn()
			m, a := ygo.MapIn(txn, "m"), ygo.ArrayIn(txn, "a")
			txn.Commit()
			um := ygo.NewUndoManager(d, m, a)
			var mapEvents []*ygo.MapEvent
			var arrEvents []*ygo.ArrayEvent
			m.Observe(func(e *ygo.MapEvent) { mapEvents = append(mapEvents, e) })
			a.Observe(func(e *ygo.ArrayEvent) { arrEvents = append(arrEvents, e) })

			txn = d.WriteTxn()
			m.Set(txn, "k", in)
			a.InsertRange(txn, 0, []any{1, in, 2})
			txn.Commit()
			emptyBytes := func(where string, v any) {
				t.Helper()
				b, ok := v.([]byte)
				if !ok || b == nil || len(b) != 0 {
					t.Errorf("%s: %#v (%T), want a non-nil empty []byte", where, v, v)
				}
			}
			emptyBytes("Map.Get", m.Get("k"))
			emptyBytes("Array.Get", a.Get(1))
			if len(arrEvents) != 1 || len(arrEvents[0].Delta) != 1 || len(arrEvents[0].Delta[0].Insert) != 3 {
				t.Fatalf("array events %+v", arrEvents)
			}
			emptyBytes("ArrayEvent insert", arrEvents[0].Delta[0].Insert[1])

			um.StopCapturing()
			txn = d.WriteTxn()
			m.Delete(txn, "k")
			a.Delete(txn, 0, 3)
			txn.Commit()
			if len(mapEvents) != 2 {
				t.Fatalf("%d map events", len(mapEvents))
			}
			emptyBytes("MapEvent old value", mapEvents[1].Keys["k"].OldValue)
			whole := func(where string) {
				t.Helper()
				if a.Len() != 3 || fmt.Sprint(a.Get(0), a.Get(2)) != "1 2" {
					t.Errorf("%s: array %v %v %v, want [1 [] 2]", where, a.Get(0), a.Get(1), a.Get(2))
				}
				emptyBytes(where+": Map.Get", m.Get("k"))
				emptyBytes(where+": Array.Get", a.Get(1))
			}
			if !um.Undo() {
				t.Fatal("nothing to undo")
			}
			whole("after undoing the delete")
			if !um.Undo() {
				t.Fatal("the insert not undone")
			}
			if a.Len() != 0 || m.Has("k") {
				t.Fatalf("after undoing the insert: array of %d, map has k %v", a.Len(), m.Has("k"))
			}
			if !um.Redo() {
				t.Fatal("the insert not redone")
			}
			whole("after redoing the insert")

			for _, v2 := range []bool{false, true} {
				r := ygo.NewDoc()
				var err error
				if v2 {
					err = ygo.ApplyUpdateV2(r, ygo.EncodeStateAsUpdateV2(d))
				} else {
					err = ygo.ApplyUpdate(r, ygo.EncodeStateAsUpdate(d))
				}
				if err != nil {
					t.Fatal(err)
				}
				rt := r.WriteTxn()
				emptyBytes(fmt.Sprintf("Map.Get read back (V2 %v)", v2), ygo.MapIn(rt, "m").Get("k"))
				emptyBytes(fmt.Sprintf("Array.Get read back (V2 %v)", v2), ygo.ArrayIn(rt, "a").Get(1))
				rt.Commit()
			}
		})
	}
}

// TestBinary_CallerBufferNotAliased: the stored bytes are a copy; the
// caller may reuse its buffer.
func TestBinary_CallerBufferNotAliased(t *testing.T) {
	d := ygo.NewDoc()
	buf := []byte{1, 2, 3}
	txn := d.WriteTxn()
	ygo.MapIn(txn, "m").Set(txn, "k", buf)
	ygo.ArrayIn(txn, "a").Push(txn, buf)
	el := ygo.XmlFragmentIn(txn, "x").InsertXmlElement(txn, 0, "p")
	el.SetAttributeAny(txn, "b", buf)
	txn.Commit()
	buf[0] = 9
	txn = d.WriteTxn()
	defer txn.Commit()
	for what, v := range map[string]any{
		"map":       ygo.MapIn(txn, "m").Get("k"),
		"array":     ygo.ArrayIn(txn, "a").Get(0),
		"attribute": func() any { v, _ := el.GetAttributeAny("b"); return v }(),
	} {
		if b, _ := v.([]byte); !bytes.Equal(b, []byte{1, 2, 3}) {
			t.Errorf("%s holds %v after the caller changed its buffer", what, v)
		}
	}
}

// TestAttributes_StringAndTypedReads: GetAttribute and Attributes stay
// string-only; the Any reads, HasAttribute and ToString see every type.
func TestAttributes_StringAndTypedReads(t *testing.T) {
	d := ygo.NewDoc()
	txn := d.WriteTxn()
	defer txn.Commit()
	el := ygo.XmlFragmentIn(txn, "x").InsertXmlElement(txn, 0, "h")
	el.SetAttribute(txn, "id", "a")
	el.SetAttributeAny(txn, "level", 2)
	el.SetAttributeAny(txn, "start", ygo.Undefined{})
	el.SetAttributeAny(txn, "none", nil)
	if v, ok := el.GetAttribute("level"); ok || v != "" {
		t.Errorf(`GetAttribute("level") = %q, %v; want "", false`, v, ok)
	}
	if got := el.Attributes(); len(got) != 1 || got["id"] != "a" {
		t.Errorf("Attributes() = %v, want only id", got)
	}
	for _, k := range []string{"id", "level", "start", "none"} {
		if !el.HasAttribute(k) {
			t.Errorf("HasAttribute(%q) = false", k)
		}
	}
	if el.HasAttribute("missing") {
		t.Error(`HasAttribute("missing") = true`)
	}
	if v, ok := el.GetAttributeAny("none"); !ok || v != nil {
		t.Errorf(`GetAttributeAny("none") = %v, %v; want nil, true`, v, ok)
	}
	if v, ok := el.GetAttributeAny("missing"); ok || v != nil {
		t.Errorf(`GetAttributeAny("missing") = %v, %v; want nil, false`, v, ok)
	}
	if _, ok := el.AttributesAny()["start"].(ygo.Undefined); !ok {
		t.Errorf("AttributesAny()[start] = %#v, want Undefined", el.AttributesAny()["start"])
	}
	if got, want := el.ToString(), `<h id="a" level="2" none="null" start="undefined"></h>`; got != want {
		t.Errorf("ToString() = %q, want %q", got, want)
	}
	el.RemoveAttribute(txn, "level")
	if el.HasAttribute("level") {
		t.Error("HasAttribute after RemoveAttribute")
	}
	if v, ok := el.GetAttributeAny("level"); ok || v != nil {
		t.Errorf("GetAttributeAny after RemoveAttribute = %v, %v; want nil, false", v, ok)
	}
	if _, ok := el.AttributesAny()["level"]; ok {
		t.Error("AttributesAny after RemoveAttribute holds level")
	}
}

// TestXmlText_ToStringPlainAndXML: XmlText.ToString keeps the plain text,
// ToXMLString and the parent's ToString write the formats as yjs does.
func TestXmlText_ToStringPlainAndXML(t *testing.T) {
	d := ygo.NewDoc()
	txn := d.WriteTxn()
	defer txn.Commit()
	p := ygo.XmlFragmentIn(txn, "x").InsertXmlElement(txn, 0, "p")
	x := p.InsertXmlText(txn, 0)
	if err := x.InsertWithAttributes(txn, 0, "hi", ygo.Attrs{"bold": true}); err != nil {
		t.Fatal(err)
	}
	if got := x.ToString(); got != "hi" {
		t.Errorf("ToString() = %q, want the plain text", got)
	}
	if got, want := x.ToXMLString(), "<bold>hi</bold>"; got != want {
		t.Errorf("ToXMLString() = %q, want %q", got, want)
	}
	if got, want := p.ToString(), "<p><bold>hi</bold></p>"; got != want {
		t.Errorf("element ToString() = %q, want %q", got, want)
	}
}

// TestGetAttributeAny_NestedElement: an attribute that holds an XML
// element (set by a yjs peer; ygo's setter does not take shared types)
// reads as its wrapper. Map.Get read such values as nil before 1.64.0.
func TestGetAttributeAny_NestedElement(t *testing.T) {
	d := ygo.NewDoc()
	if err := ygo.ApplyUpdate(d, mustHex(t, typedAttrsFixtureV1(t, "element as an attribute value"))); err != nil {
		t.Fatal(err)
	}
	rt := d.WriteTxn()
	defer rt.Commit()
	p := ygo.XmlFragmentIn(rt, "f").Get(0).(*ygo.XmlElement)
	v, ok := p.GetAttributeAny("child")
	if !ok {
		t.Fatal("child not set")
	}
	if child, isEl := v.(*ygo.XmlElement); !isEl || child.NodeName() != "Span" {
		t.Fatalf("child = %#v, want the Span element", v)
	}
}

// typedAttrsFixtureV1 is the V1 state of a named typed-attrs scenario.
func typedAttrsFixtureV1(t *testing.T, name string) string {
	t.Helper()
	for _, s := range loadTypedAttrsFixtures(t) {
		if s.Name == name && s.V1 != nil {
			return *s.V1
		}
	}
	t.Fatalf("no scenario %q with V1", name)
	return ""
}

// TestArray_IndexesAfterBinaryRuns: an insert that holds bytes becomes
// several items; later inserts by index land where a list model says,
// whatever search markers the multi-item insert left behind.
func TestArray_IndexesAfterBinaryRuns(t *testing.T) {
	d := ygo.NewDoc()
	txn := d.WriteTxn()
	a := ygo.ArrayIn(txn, "a")
	txn.Commit()
	var model []any
	insert := func(idx int, vals ...any) {
		t.Helper()
		txn := d.WriteTxn()
		a.InsertRange(txn, uint64(idx), vals)
		txn.Commit()
		model = append(model[:idx:idx], append(append([]any(nil), vals...), model[idx:]...)...)
	}
	for i := 0; i < 120; i++ {
		insert(len(model), int64(i))
	}
	seq := 1000
	for step := 0; step < 200; step++ {
		idx := (step * 37) % (len(model) + 1)
		switch step % 4 {
		case 0:
			insert(idx, int64(seq), []byte{byte(step)}, int64(seq+1))
		case 1:
			insert(idx, []byte{byte(step)}, []byte{byte(step + 1)})
		case 2:
			insert(idx, int64(seq), int64(seq+1), []byte{byte(step)})
		default:
			insert(idx, int64(seq))
		}
		seq += 2
		if got := a.Len(); got != uint64(len(model)) {
			t.Fatalf("step %d: Len %d, model %d", step, got, len(model))
		}
		// Read near the insert, as an editor does, so markers are used.
		for _, j := range []int{idx, idx + 1, idx + 3, len(model) - 1} {
			if j < 0 || j >= len(model) {
				continue
			}
			got := a.Get(uint64(j))
			if fmt.Sprint(got) != fmt.Sprint(model[j]) {
				t.Fatalf("step %d: Get(%d) = %v, model %v", step, j, got, model[j])
			}
		}
	}
	for j := range model {
		if got := a.Get(uint64(j)); fmt.Sprint(got) != fmt.Sprint(model[j]) {
			t.Fatalf("Get(%d) = %v, model %v", j, got, model[j])
		}
	}
}

// TestNaN_BitsKept: a NaN is written with its bits, so a value read from
// the document and set again is written as yjs writes it (yjs keeps a
// decoded NaN's payload). yjs: a map value NaN with bits 7ff8000000000001,
// then m.set("again", m.get("k")) writes them again.
func TestNaN_BitsKept(t *testing.T) {
	d := ygo.NewDoc()
	if err := ygo.ApplyUpdate(d, mustHex(t, "010101002801016d016b017b7ff800000000000100")); err != nil {
		t.Fatal(err)
	}
	txn := d.WriteTxn()
	m := ygo.MapIn(txn, "m")
	v := m.Get("k")
	m.Set(txn, "again", v)
	ygo.ArrayIn(txn, "a").Push(txn, v, []any{v})
	ygo.XmlFragmentIn(txn, "x").InsertXmlElement(txn, 0, "p").SetAttributeAny(txn, "n", v)
	txn.Commit()
	payload := mustHex(t, "7b7ff8000000000001")
	if n := bytes.Count(ygo.EncodeStateAsUpdate(d), payload); n != 5 {
		t.Errorf("the NaN's bits are written %d times, want 5 (the original, the copy, two in the array, the attribute)", n)
	}
}

// TestSetters_DepthLimit: a container nested as deep as the decoders read
// (10,000 levels) is written and read back; one more level is refused at
// the call, so no update ygo writes fails to decode.
func TestSetters_DepthLimit(t *testing.T) {
	nest := func(levels int, obj bool) any {
		var v any = []any{}
		if obj {
			v = map[string]any{}
		}
		for i := 1; i < levels; i++ {
			if obj {
				v = map[string]any{"x": v}
			} else {
				v = []any{v}
			}
		}
		return v
	}
	for _, obj := range []bool{false, true} {
		t.Run(fmt.Sprintf("object=%v", obj), func(t *testing.T) {
			d := ygo.NewDoc()
			txn := d.WriteTxn()
			ygo.MapIn(txn, "m").Set(txn, "k", nest(10000, obj))
			txn.Commit()
			r := ygo.NewDoc()
			if err := ygo.ApplyUpdate(r, ygo.EncodeStateAsUpdate(d)); err != nil {
				t.Fatalf("10,000 levels written but not read back: %v", err)
			}
			func() {
				txn := d.WriteTxn()
				defer txn.Commit()
				defer func() {
					if err, _ := recover().(error); !errors.Is(err, ygo.ErrUnsupportedValue) {
						t.Errorf("10,001 levels: recovered %v, want ErrUnsupportedValue", err)
					}
				}()
				ygo.MapIn(txn, "m").Set(txn, "deeper", nest(10001, obj))
			}()
		})
	}
}

// TestJSONText_FormatAndEmbedValues: a format or embed value given as JSON
// text (stored as such) renders as the value the text holds.
func TestJSONText_FormatAndEmbedValues(t *testing.T) {
	d := ygo.NewDoc()
	txn := d.WriteTxn()
	defer txn.Commit()
	x := ygo.XmlFragmentIn(txn, "x").InsertXmlText(txn, 0)
	if err := x.InsertWithAttributes(txn, 0, "x", ygo.Attrs{"link": json.RawMessage(`{"href":"h","a":[null,1]}`)}); err != nil {
		t.Fatal(err)
	}
	if err := x.InsertEmbed(txn, 1, json.RawMessage(`"hi"`)); err != nil {
		t.Fatal(err)
	}
	if got, want := x.ToXMLString(), `<link a=",1" href="h">x</link>hi`; got != want {
		t.Errorf("ToXMLString() = %q, want %q", got, want)
	}
}

// TestApplyDelta_AttributeKeys: an insert's attribute order decides the
// order of its format markers; AttributeKeys must name each key once.
func TestApplyDelta_AttributeKeys(t *testing.T) {
	encode := func(keys []string) ([]byte, error) {
		d := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
		txn := d.WriteTxn()
		err := ygo.TextIn(txn, "t").ApplyDelta(txn, []ygo.DeltaOp{{Insert: "x", Attributes: ygo.Attrs{"link": true, "bold": true}, AttributeKeys: keys}})
		txn.Commit()
		return ygo.EncodeStateAsUpdate(d), err
	}
	sorted, err := encode(nil)
	if err != nil {
		t.Fatal(err)
	}
	asGiven, err := encode([]string{"link", "bold"})
	if err != nil {
		t.Fatal(err)
	}
	same, _ := encode([]string{"bold", "link"})
	if bytes.Equal(sorted, asGiven) || !bytes.Equal(sorted, same) {
		t.Error("AttributeKeys did not decide the marker order")
	}
	if bytes.Index(asGiven, []byte("link")) > bytes.Index(asGiven, []byte("bold")) {
		t.Error("link's marker is not first")
	}
	for _, bad := range [][]string{{"link"}, {"link", "bold", "bold"}, {"link", "italic"}} {
		if _, err := encode(bad); err == nil {
			t.Errorf("AttributeKeys %v accepted", bad)
		}
	}
}
