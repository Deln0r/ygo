package gomobile_test

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/Deln0r/ygo/gomobile"
)

func mustHexBytes(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestJSON_SetJSONWritesYjsBytes: a JSON value set from Swift or Kotlin is
// written as yjs writes JSON.parse of the same text: whole numbers as
// varints, 3e9 and 1.5 as floats, -0 as lib0's -0. yjs, client 1:
// m.set("v", JSON.parse('{"a":[1,-0,3000000000,1.5],"n":2,"s":"x"}')).
func TestJSON_SetJSONWritesYjsBytes(t *testing.T) {
	d := gomobile.NewDocWithClientID(1)
	if err := d.Map("m").SetJSON("v", []byte(`{"a":[1,-0,3000000000,1.5],"n":2,"s":"x"}`)); err != nil {
		t.Fatal(err)
	}
	want := mustHexBytes(t, "010101002801016d0176017603016175047d017d407c4f32d05e7c3fc00000016e7d02017377017800")
	if got := d.EncodeStateAsUpdate(); !bytes.Equal(got, want) {
		t.Errorf("update\n got %x\nwant %x", got, want)
	}
	if got := string(d.Map("m").GetJSON("v")); got != `{"a":[1,0,3000000000,1.5],"n":2,"s":"x"}` {
		t.Errorf("GetJSON = %s", got)
	}
}

// TestJSON_NonFiniteNumbersNullInPlace: a NaN or infinity a peer stored
// renders as null where it is, as JSON.stringify writes it, instead of
// turning the whole value into null. yjs, client 1:
// m.set("o", {a: NaN, b: 1, c: [Infinity, 2]}).
func TestJSON_NonFiniteNumbersNullInPlace(t *testing.T) {
	d := gomobile.NewDoc()
	changes := &mapChanges{}
	d.Map("m").ObserveChanges(changes)
	if err := d.ApplyUpdate(mustHexBytes(t, "010101002801016d016f01760301617b7ff800000000000001627d01016375027c7f8000007d0200")); err != nil {
		t.Fatal(err)
	}
	if got, want := string(d.Map("m").GetJSON("o")), `{"a":null,"b":1,"c":[null,2]}`; got != want {
		t.Errorf("GetJSON = %s, want %s", got, want)
	}
	if len(changes.got) != 1 || changes.got[0] != `{"o":{"action":"add"}}` {
		t.Errorf("map event %q", changes.got)
	}
}

// TestJSON_TypedAttributes: SetAttributeJSON writes yjs's bytes for
// setAttribute(name, JSON.parse(text)); the reads give every type, and
// AttributesAnyJSON is JSON.stringify of getAttributes() (an undefined
// value left out).
func TestJSON_TypedAttributes(t *testing.T) {
	d := gomobile.NewDocWithClientID(1)
	el := d.XmlFragment("x").InsertElement(0, "heading")
	if err := el.SetAttributeJSON("level", []byte("2")); err != nil {
		t.Fatal(err)
	}
	// yjs, client 1: el.setAttribute("level", JSON.parse("2")).
	if got, want := d.EncodeStateAsUpdate(), mustHexBytes(t, "0102010007010178030768656164696e6728000100056c6576656c017d0200"); !bytes.Equal(got, want) {
		t.Errorf("update\n got %x\nwant %x", got, want)
	}
	if !el.HasAttribute("level") || el.GetAttribute("level") != "" {
		t.Errorf("HasAttribute %v, GetAttribute %q; want true and \"\" for a number", el.HasAttribute("level"), el.GetAttribute("level"))
	}
	if got := el.GetAttributeJSON("missing"); got != nil {
		t.Errorf("GetAttributeJSON(missing) = %s, want nil", got)
	}

	// yjs, client 1: level 2, start undefined, cw [120, 80.5];
	// JSON.stringify(getAttributes()) is {"level":2,"cw":[120,80.5]}.
	r := gomobile.NewDoc()
	if err := r.ApplyUpdate(mustHexBytes(t, "0104010007010178030768656164696e6728000100056c6576656c017d0228000100057374617274017f280001000263770175027db8017c42a1000000")); err != nil {
		t.Fatal(err)
	}
	h := r.XmlFragment("x").GetElement(0)
	for name, want := range map[string]string{"level": "2", "cw": "[120,80.5]", "start": "null"} {
		if got := string(h.GetAttributeJSON(name)); got != want {
			t.Errorf("GetAttributeJSON(%q) = %s, want %s", name, got, want)
		}
	}
	if got, want := string(h.AttributesAnyJSON()), `{"cw":[120,80.5],"level":2}`; got != want {
		t.Errorf("AttributesAnyJSON = %s, want %s", got, want)
	}
	if got := string(h.AttributesJSON()); got != "{}" {
		t.Errorf("AttributesJSON = %s, want only string attributes: {}", got)
	}
	if !h.HasAttribute("start") {
		t.Error("HasAttribute(start) = false for an undefined attribute")
	}
}

// TestJSON_TooDeepIsAnError: JSON nested deeper than the decoders read is
// an error from the setters, not a panic in the app.
func TestJSON_TooDeepIsAnError(t *testing.T) {
	deep := []byte(strings.Repeat("[", 10001) + strings.Repeat("]", 10001))
	d := gomobile.NewDoc()
	if err := d.Map("m").SetJSON("k", deep); err == nil {
		t.Error("Map.SetJSON accepted 10,001 levels")
	}
	if err := d.Array("a").PushJSON(deep); err == nil {
		t.Error("Array.PushJSON accepted 10,001 levels")
	}
	if err := d.XmlFragment("x").InsertElement(0, "p").SetAttributeJSON("k", deep); err == nil {
		t.Error("SetAttributeJSON accepted 10,001 levels")
	}
	ok := []byte(strings.Repeat("[", 10000) + strings.Repeat("]", 10000))
	if err := d.Map("m").SetJSON("k", ok); err != nil {
		t.Errorf("Map.SetJSON refused 10,000 levels: %v", err)
	}
}

// TestJSON_NestedAttributeAndEventNaN: a nested type held by an attribute
// renders as null in AttributesAnyJSON; a NaN in an array insert renders as
// null in the change event (the event JSON was empty).
func TestJSON_NestedAttributeAndEventNaN(t *testing.T) {
	// yjs, client 1: el.setAttribute("child", new Y.XmlElement("span")),
	// el.setAttribute("n", 1).
	d := gomobile.NewDoc()
	if err := d.ApplyUpdate(mustHexBytes(t, "010301000701017803017027000100056368696c6403047370616e28000100016e017d0100")); err != nil {
		t.Fatal(err)
	}
	if got, want := string(d.XmlFragment("x").GetElement(0).AttributesAnyJSON()), `{"child":null,"n":1}`; got != want {
		t.Errorf("AttributesAnyJSON = %s, want %s", got, want)
	}

	// yjs, client 1: a.insert(0, [NaN, 1]).
	a := gomobile.NewDoc()
	changes := &arrayChanges{}
	a.Array("a").ObserveChanges(changes)
	if err := a.ApplyUpdate(mustHexBytes(t, "0101010008010161027b7ff80000000000007d0100")); err != nil {
		t.Fatal(err)
	}
	if len(changes.got) != 1 || changes.got[0] != `[{"insert":[null,1]}]` {
		t.Errorf("array event %q, want [{\"insert\":[null,1]}]", changes.got)
	}
}

// TestJSON_OldValueNaNNullInPlace: a replaced value holding a NaN reaches
// the map event as JSON with null in place (the whole event JSON was
// empty). yjs, client 1: m.set("o", {a: NaN, b: [Infinity]}), then
// m.set("o", 0).
func TestJSON_OldValueNaNNullInPlace(t *testing.T) {
	d := gomobile.NewDoc()
	changes := &mapChanges{}
	d.Map("m").ObserveChanges(changes)
	for _, h := range []string{
		"010101002801016d016f01760201617b7ff8000000000000016275017c7f80000000",
		"01010101a80100017d000101010001",
	} {
		if err := d.ApplyUpdate(mustHexBytes(t, h)); err != nil {
			t.Fatal(err)
		}
	}
	if len(changes.got) != 2 || changes.got[1] != `{"o":{"action":"update","oldValue":{"a":null,"b":[null]}}}` {
		t.Errorf("map events %q", changes.got)
	}
}

// TestJSON_LoneSurrogates: a lone surrogate escape in JSON text is one
// U+FFFD, in a string and in a key, at any depth, as lib0 writes the
// string JSON.parse made. yjs, client 1: m.set("s", JSON.parse('"\ud800x"')),
// m.set("k", JSON.parse('{"\udc00":1}')).
func TestJSON_LoneSurrogates(t *testing.T) {
	d := gomobile.NewDocWithClientID(1)
	m := d.Map("m")
	if err := m.SetJSON("s", []byte(`"\ud800x"`)); err != nil {
		t.Fatal(err)
	}
	if err := m.SetJSON("k", []byte(`{"\udc00":1}`)); err != nil {
		t.Fatal(err)
	}
	if got, want := d.EncodeStateAsUpdate(), mustHexBytes(t, "010201002801016d0173017704efbfbd782801016d016b01760103efbfbd7d0100"); !bytes.Equal(got, want) {
		t.Errorf("update\n got %x\nwant %x", got, want)
	}
	if got := string(m.GetJSON("s")); got != "\"�x\"" {
		t.Errorf("GetJSON(s) = %q", got)
	}
	// Nested past the 1000 levels the core's own check walks.
	deep := strings.Repeat("[", 1001) + `"\ud800"` + strings.Repeat("]", 1001)
	if err := m.SetJSON("deep", []byte(deep)); err != nil {
		t.Fatal(err)
	}
	r := gomobile.NewDoc()
	if err := r.ApplyUpdate(d.EncodeStateAsUpdate()); err != nil {
		t.Fatalf("the update does not read back: %v", err)
	}
	if got := string(r.Map("m").GetJSON("deep")); !strings.Contains(got, "\"�\"") || strings.Count(got, "�") != 1 {
		t.Errorf("deep string read back as %.40q...", got[len(got)/2-10:])
	}
}

// TestJSON_TrailingDataIsAnError: one JSON value per call, as JSON.parse
// refuses "1 2".
func TestJSON_TrailingDataIsAnError(t *testing.T) {
	if err := gomobile.NewDoc().Map("m").SetJSON("k", []byte("1 2")); err == nil {
		t.Error(`SetJSON("1 2") accepted trailing data`)
	}
	if err := gomobile.NewDoc().Map("m").SetJSON("k", []byte("1.0e0")); err != nil {
		t.Errorf("SetJSON(1.0e0): %v", err)
	}
}
