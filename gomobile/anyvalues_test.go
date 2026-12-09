package gomobile_test

import (
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/gomobile"
)

type mapChanges struct{ got []string }

func (m *mapChanges) OnMapChange(keysJSON []byte) { m.got = append(m.got, string(keysJSON)) }

// TestJSON_AnyValuesAsJSONStringify: values a peer stored as undefined,
// -0 or BigInt reach Swift and Kotlin as JSON.stringify would write them
// (BigInt, where it throws, as a number), and an undefined oldValue is left
// out of the event, as JSON.stringify leaves out an undefined entry.
func TestJSON_AnyValuesAsJSONStringify(t *testing.T) {
	src := ygo.NewDoc()
	m := ygo.NewMap(src, "m")
	txn := src.WriteTxn()
	m.Set(txn, "obj", map[string]any{"a": ygo.Undefined{}, "b": math.Copysign(0, -1), "c": ygo.BigInt(1<<53 + 1)})
	m.Set(txn, "arr", []any{ygo.Undefined{}, math.Copysign(0, -1)})
	m.Set(txn, "u", ygo.Undefined{})
	txn.Commit()

	d := gomobile.NewDoc()
	if err := d.ApplyUpdate(ygo.EncodeStateAsUpdate(src)); err != nil {
		t.Fatal(err)
	}
	gm := d.Map("m")
	for key, want := range map[string]string{
		"obj": `{"b":0,"c":9007199254740993}`,
		"arr": `[null,0]`,
		"u":   `null`,
	} {
		if got := string(gm.GetJSON(key)); got != want {
			t.Errorf("GetJSON(%q) = %s, want %s", key, got, want)
		}
	}

	changes := &mapChanges{}
	gm.ObserveChanges(changes)
	sv := ygo.EncodeStateVector(src)
	txn = src.WriteTxn()
	m.Set(txn, "u", int64(1))
	txn.Commit()
	diff, err := ygo.EncodeDiff(src, sv)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyUpdate(diff); err != nil {
		t.Fatal(err)
	}
	if len(changes.got) != 1 || changes.got[0] != `{"u":{"action":"update"}}` {
		t.Fatalf("map change JSON = %q, want {\"u\":{\"action\":\"update\"}}", changes.got)
	}
}

// TestJSON_XMLValuesAreNull: a map value a peer stored as an XML type reads
// as null, as the other nested types do. yjs: m.set("e", new Y.XmlElement("p")),
// m.set("f", new Y.XmlFragment()), m.set("t", new Y.XmlText()), clientID 1.
func TestJSON_XMLValuesAreNull(t *testing.T) {
	u, err := hex.DecodeString("010301002701016d01650301702701016d0166042701016d01740600")
	if err != nil {
		t.Fatal(err)
	}
	d := gomobile.NewDoc()
	if err := d.ApplyUpdate(u); err != nil {
		t.Fatal(err)
	}
	gm := d.Map("m")
	for _, k := range []string{"e", "f", "t"} {
		if got := string(gm.GetJSON(k)); got != "null" {
			t.Errorf("GetJSON(%q) = %s, want null", k, got)
		}
	}
}

type arrayChanges struct{ got []string }

func (a *arrayChanges) OnArrayChange(deltaJSON []byte) { a.got = append(a.got, string(deltaJSON)) }

// TestJSON_XMLValuesAreNullInEvents: an XML value a peer inserts into an
// array, or replaces in a map, reads as null in the change events, as it
// did before the core read such values as wrappers.
func TestJSON_XMLValuesAreNullInEvents(t *testing.T) {
	apply := func(d *gomobile.Doc, hexes ...string) {
		t.Helper()
		for _, h := range hexes {
			u, err := hex.DecodeString(h)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.ApplyUpdate(u); err != nil {
				t.Fatal(err)
			}
		}
	}
	da := gomobile.NewDoc()
	arr := &arrayChanges{}
	da.Array("a").ObserveChanges(arr)
	apply(da, "010101000701016103017000") // yjs: a.insert(0, [new Y.XmlElement("p")])
	if len(arr.got) != 1 || arr.got[0] != `[{"insert":[null]}]` {
		t.Errorf("array events %q, want [{\"insert\":[null]}]", arr.got)
	}

	dm := gomobile.NewDoc()
	mc := &mapChanges{}
	dm.Map("m").ObserveChanges(mc)
	// yjs, client 1: m.set("e", new Y.XmlElement("p")), then m.set("e", 1).
	apply(dm, "010101002701016d016503017000", "01010101a80100017d010101010001")
	if len(mc.got) != 2 || mc.got[1] != `{"e":{"action":"update","oldValue":null}}` {
		t.Errorf("map events %q, want the update's oldValue null", mc.got)
	}
}

// TestJSON_SubdocumentsAreNullInEvents: a subdocument a peer inserts into
// an array, or replaces in a map, reads as null in the change events, as
// GetJSON reads it (the core gives its handle since 1.70.0).
func TestJSON_SubdocumentsAreNullInEvents(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "testdata", "subdoc-event-fixtures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Scenarios []struct {
			Name    string
			Updates []struct{ V1 string }
		}
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	updates := map[string][]string{}
	for _, sc := range f.Scenarios {
		for _, u := range sc.Updates {
			updates[sc.Name] = append(updates[sc.Name], u.V1)
		}
	}
	apply := func(d *gomobile.Doc, hexes ...string) {
		t.Helper()
		for _, h := range hexes {
			u, err := hex.DecodeString(h)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.ApplyUpdate(u); err != nil {
				t.Fatal(err)
			}
		}
	}
	da := gomobile.NewDoc()
	arr := &arrayChanges{}
	da.Array("a").ObserveChanges(arr)
	apply(da, updates["array-references"][0]) // a.insert(0, [Doc]), a.insert(1, [Doc])
	if len(arr.got) != 1 || arr.got[0] != `[{"insert":[null,null]}]` {
		t.Errorf("array events %q, want [{\"insert\":[null,null]}]", arr.got)
	}
	if got := string(da.Array("a").GetJSON(0)); got != "null" {
		t.Errorf("GetJSON %s, want null", got)
	}
	dm := gomobile.NewDoc()
	mc := &mapChanges{}
	dm.Map("m").ObserveChanges(mc)
	apply(dm, updates["overwrite-a-key"]...) // m.set("k", Doc), then m.set("k", another Doc)
	// A core before 1.70.0 gives no old value for a subdocument (the key
	// is left out); 1.70.0 gives its handle, which reads as null.
	if len(mc.got) != 2 || (mc.got[1] != `{"k":{"action":"update","oldValue":null}}` && mc.got[1] != `{"k":{"action":"update"}}`) {
		t.Errorf("map events %q, want the update's oldValue null", mc.got)
	}
}
