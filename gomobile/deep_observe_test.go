package gomobile_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/gomobile"
)

type deepRecorder struct {
	mu  sync.Mutex
	got []string
}

func (r *deepRecorder) OnDeepChange(b []byte) {
	r.mu.Lock()
	r.got = append(r.got, string(b))
	r.mu.Unlock()
}

type deepFunc func([]byte)

func (f deepFunc) OnDeepChange(b []byte) { f(b) }

type arrayChangesRec struct{ got []string }

func (c *arrayChangesRec) OnArrayChange(b []byte) { c.got = append(c.got, string(b)) }

type mapChangesRec struct{ got []string }

func (c *mapChangesRec) OnMapChange(b []byte) { c.got = append(c.got, string(b)) }

type textFunc func([]byte)

func (f textFunc) OnTextChange(b []byte) { f(b) }

// deepScenario is a scenario of testdata/deep-event-fixtures.json (yjs
// 13.6.33): the setup update, one V1 update per transaction, and the
// receiver's observer log.
type deepScenario struct {
	SetupUpdate    string `json:"setup_update"`
	Updates        []struct{ V1 string }
	ExpectedRemote []string `json:"expected_remote"`
}

func loadDeepScenario(t *testing.T, name string) (setup []byte, updates [][]byte, expected []string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "testdata", "deep-event-fixtures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Scenarios []struct {
			Name string
			deepScenario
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
		return setup, updates, sc.ExpectedRemote
	}
	t.Fatalf("scenario %s not found", name)
	return nil, nil, nil
}

// canonFixture is a fixture event list as gomobile can render it: a shared
// type (the generator's "$map", "$array", "$text", "$frag", "$doc:...") is
// null, and an XML event has no target. "$xml:name" and "$xt" stay, which
// canonEvents gives for gomobile's XML snapshots.
func canonFixture(v any) any {
	switch x := v.(type) {
	case string:
		if strings.HasPrefix(x, "$") && !strings.HasPrefix(x, "$xml:") && x != "$xt" {
			return nil
		}
		return x
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = canonFixture(e)
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			if k == "target" && x["kind"] != nil {
				continue
			}
			out[k] = canonFixture(e)
		}
		return out
	}
	return v
}

// canonKeys is gomobile's keys object in the fixture's form: [key, action,
// oldValue] sorted by key, an absent oldValue null.
func canonKeys(v any) []any {
	m, _ := v.(map[string]any)
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	out := []any{}
	for _, k := range names {
		e := m[k].(map[string]any)
		out = append(out, []any{k, e["action"], e["oldValue"]})
	}
	return out
}

// canonArrayDelta is a child or array delta in the fixture's form: an XML
// snapshot by its node name.
func canonArrayDelta(v any) []any {
	ops, _ := v.([]any)
	out := []any{}
	for _, o := range ops {
		op := o.(map[string]any)
		ins, ok := op["insert"].([]any)
		if !ok {
			out = append(out, op)
			continue
		}
		vals := make([]any, len(ins))
		for i, x := range ins {
			vals[i] = x
			if snap, ok := x.(map[string]any); ok && snap["nodeName"] != nil {
				if snap["nodeName"] == "#text" {
					vals[i] = "$xt"
				} else {
					vals[i] = "$xml:" + snap["nodeName"].(string)
				}
			}
		}
		out = append(out, map[string]any{"insert": vals})
	}
	return out
}

// canonEvents turns a deep listener's JSON into the fixture's form.
func canonEvents(t *testing.T, b []byte) []any {
	t.Helper()
	var evs []map[string]any
	if err := json.Unmarshal(b, &evs); err != nil {
		t.Fatalf("deep listener JSON %s: %v", b, err)
	}
	out := []any{}
	for _, e := range evs {
		c := map[string]any{"kind": e["kind"], "path": e["path"]}
		switch e["kind"] {
		case "map":
			c["keys"] = canonKeys(e["keys"])
		case "array":
			c["delta"] = canonArrayDelta(e["delta"])
		case "text":
			c["delta"], c["keys"] = e["delta"], canonKeys(e["keys"])
		case "xml":
			c["delta"], c["keys"] = canonArrayDelta(e["delta"]), canonKeys(e["keys"])
			c["childListChanged"], c["attributesChanged"] = e["childListChanged"], e["attributesChanged"]
		default:
			t.Fatalf("unknown kind in %s", b)
		}
		out = append(out, c)
	}
	return out
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// The deep listeners of a Text, a Map and an Array report what yjs's
// observeDeep reports on the same updates: which events, in which order,
// their paths, keys and deltas (deep-event fixtures). A Text's shallow
// listener gives the delta its deep listener gives for the text itself.
func TestDeepListener_AgainstYjs(t *testing.T) {
	for _, c := range []struct {
		scenario string
		listen   func(d *gomobile.Doc, deep gomobile.DeepChangeListener, text gomobile.TextChangeListener)
		prefixes []string
	}{
		{"text-embedded-types", func(d *gomobile.Doc, deep gomobile.DeepChangeListener, text gomobile.TextChangeListener) {
			t := d.Text("t")
			t.ObserveDeepChanges(deep)
			t.ObserveChanges(text)
		}, []string{"deep t ", "observe t "}},
		{"xml-inside-a-map", func(d *gomobile.Doc, deep gomobile.DeepChangeListener, _ gomobile.TextChangeListener) {
			d.Map("m").ObserveDeepChanges(deep)
		}, []string{"deep m "}},
		{"xml-inside-an-array", func(d *gomobile.Doc, deep gomobile.DeepChangeListener, _ gomobile.TextChangeListener) {
			d.Array("a").ObserveDeepChanges(deep)
		}, []string{"deep a "}},
	} {
		t.Run(c.scenario, func(t *testing.T) {
			setup, updates, expected := loadDeepScenario(t, c.scenario)
			var want []string
			for _, line := range expected {
				for _, p := range c.prefixes {
					if line == "--" {
						want = append(want, line)
						break
					}
					if strings.HasPrefix(line, p) {
						var v any
						if err := json.Unmarshal([]byte(strings.TrimPrefix(line, p)), &v); err != nil {
							t.Fatal(err)
						}
						want = append(want, p+mustJSON(canonFixture(v)))
					}
				}
			}
			var got []string
			deepPrefix := c.prefixes[0]
			d := gomobile.NewDoc()
			mustApply(t, d, setup)
			c.listen(d,
				deepFunc(func(b []byte) { got = append(got, deepPrefix+mustJSON(canonEvents(t, b))) }),
				textFunc(func(b []byte) {
					var delta any
					if err := json.Unmarshal(b, &delta); err != nil {
						t.Fatal(err)
					}
					got = append(got, "observe t "+mustJSON(map[string]any{"kind": "text", "path": []any{}, "delta": delta, "keys": []any{}}))
				}))
			for _, u := range updates {
				got = append(got, "--")
				mustApply(t, d, u)
			}
			if !slices.Equal(got, want) {
				t.Errorf("listener log\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
			}
		})
	}
}

// The exact JSON of a deep listener on a map: nested types made by a peer
// in one transaction, with paths, a map event's value after the
// transaction, a shared type as null, and a type made in the same
// transaction reported only through its parent's event, as in yjs.
func TestDeepListener_NestedTypesJSON(t *testing.T) {
	w := ygo.NewDocWithOptions(ygo.Options{ClientID: 3})
	root := ygo.NewMap(w, "m")
	txn := w.WriteTxn()
	x := root.SetMap(txn, "x")
	x.Set(txn, "k", int64(1))
	list := x.SetArray(txn, "list")
	list.Push(txn, "a")
	body := root.SetText(txn, "body")
	_ = body.Insert(txn, 0, "hi")
	txn.Commit()

	d := gomobile.NewDoc()
	mustApply(t, d, ygo.EncodeStateAsUpdate(w))
	deep := &deepRecorder{}
	d.Map("m").ObserveDeepChanges(deep)
	step := func(edit func(*ygo.TransactionMut)) {
		t.Helper()
		sv := ygo.EncodeStateVector(w)
		txn := w.WriteTxn()
		edit(txn)
		txn.Commit()
		diff, err := ygo.EncodeDiff(w, sv)
		if err != nil {
			t.Fatal(err)
		}
		mustApply(t, d, diff)
	}
	step(func(txn *ygo.TransactionMut) {
		x.Set(txn, "k", int64(2))
		list.Insert(txn, 1, "b")
		_ = body.Insert(txn, 2, "!")
		root.Set(txn, "title", "t")
	})
	step(func(txn *ygo.TransactionMut) {
		y := root.SetMap(txn, "y")
		y.Set(txn, "a", int64(1))
		x.Set(txn, "k", nil)
	})
	step(func(txn *ygo.TransactionMut) {
		root.Set(txn, "x", "gone")
		x.Set(txn, "k", int64(3)) // x is deleted in this transaction: no event
	})
	wantJSON(t, deep.got,
		// Sorted by path length, as yjs sorts a deep observer's events.
		`[{"keys":{"title":{"action":"add","value":"t"}},"kind":"map","path":[]},{"keys":{"k":{"action":"update","oldValue":1,"value":2}},"kind":"map","path":["x"]},{"delta":[{"retain":2},{"insert":"!"}],"keys":{},"kind":"text","path":["body"]},{"delta":[{"retain":1},{"insert":["b"]}],"kind":"array","path":["x","list"]}]`,
		`[{"keys":{"y":{"action":"add","value":null}},"kind":"map","path":[]},{"keys":{"k":{"action":"update","oldValue":2,"value":null}},"kind":"map","path":["x"]}]`,
		`[{"keys":{"x":{"action":"update","oldValue":null,"value":"gone"}},"kind":"map","path":[]}]`,
	)
}

// A shared type in a value is null in every listener, as GetJSON reads it,
// not {} (which an empty object a peer stored also reads as).
func TestListeners_SharedTypesAreNull(t *testing.T) {
	setup, _, _ := loadDeepScenario(t, "text-embedded-types")
	d := gomobile.NewDoc()
	tr := &textChanges{}
	d.Text("t").ObserveChanges(tr)
	mustApply(t, d, setup) // "a😀b" with a Y.Map and a Y.Array embedded at 3 and 4
	if len(tr.got) != 1 || tr.got[0] != `[{"insert":"a😀"},{"insert":null},{"insert":null},{"insert":"b"}]` {
		t.Errorf("text listener %q", tr.got)
	}
	// The listener's delta is a notification: one with a null insert is
	// refused by ApplyDelta, as yjs applyDelta refuses it, and the text is
	// left as it was.
	other := gomobile.NewDoc()
	ot := other.Text("t")
	if err := ot.ApplyDelta([]byte(tr.got[0])); err == nil {
		t.Error("ApplyDelta took a null insert")
	}
	if ot.Length() != 0 {
		t.Errorf("text changed by a refused delta: %q", ot.String())
	}

	src := gomobile.NewDoc()
	r := gomobile.NewDoc()
	src.ObserveUpdates(forward{t, r})
	arr := &arrayChangesRec{}
	r.Array("a").ObserveChanges(arr)
	a := src.Array("a")
	a.InsertMap(0).SetString("k", "v")
	a.InsertArray(1)
	a.InsertText(2)
	_ = a.PushJSON([]byte(`{}`))
	wantJSON(t, arr.got,
		`[{"insert":[null]}]`,
		`[{"retain":1},{"insert":[null]}]`,
		`[{"retain":2},{"insert":[null]}]`,
		`[{"retain":3},{"insert":[{}]}]`,
	)
}

type forward struct {
	t *testing.T
	d *gomobile.Doc
}

func (f forward) OnUpdate(u []byte, _ string) {
	if err := f.d.ApplyUpdate(u); err != nil {
		f.t.Error(err)
	}
}

// A map listener's oldValue: there for update and delete, null for a
// stored null and a shared type, left out for an undefined value; a deep
// listener adds value.
func TestMapListener_OldValues(t *testing.T) {
	w := ygo.NewDocWithOptions(ygo.Options{ClientID: 5})
	m := ygo.NewMap(w, "m")
	d := gomobile.NewDoc()
	shallow, deep := &mapChangesRec{}, &deepRecorder{}
	d.Map("m").ObserveChanges(shallow)
	d.Map("m").ObserveDeepChanges(deep)
	step := func(edit func(*ygo.TransactionMut)) {
		t.Helper()
		sv := ygo.EncodeStateVector(w)
		txn := w.WriteTxn()
		edit(txn)
		txn.Commit()
		diff, err := ygo.EncodeDiff(w, sv)
		if err != nil {
			t.Fatal(err)
		}
		mustApply(t, d, diff)
	}
	step(func(txn *ygo.TransactionMut) {
		m.Set(txn, "u", ygo.Undefined{})
		m.Set(txn, "n", nil)
		m.Set(txn, "s", "v")
		m.SetMap(txn, "x")
	})
	step(func(txn *ygo.TransactionMut) {
		for _, k := range []string{"u", "n", "s", "x"} {
			m.Set(txn, k, int64(1))
		}
	})
	step(func(txn *ygo.TransactionMut) {
		m.Set(txn, "u", ygo.Undefined{})
		m.Set(txn, "n", nil)
		m.SetMap(txn, "x")
	})
	step(func(txn *ygo.TransactionMut) {
		for _, k := range []string{"u", "n", "s", "x"} {
			m.Delete(txn, k)
		}
	})
	wantJSON(t, shallow.got,
		`{"n":{"action":"add"},"s":{"action":"add"},"u":{"action":"add"},"x":{"action":"add"}}`,
		`{"n":{"action":"update","oldValue":null},"s":{"action":"update","oldValue":"v"},"u":{"action":"update"},"x":{"action":"update","oldValue":null}}`,
		`{"n":{"action":"update","oldValue":1},"u":{"action":"update","oldValue":1},"x":{"action":"update","oldValue":1}}`,
		`{"n":{"action":"delete","oldValue":null},"s":{"action":"delete","oldValue":1},"u":{"action":"delete"},"x":{"action":"delete","oldValue":null}}`,
	)
	wantJSON(t, deep.got,
		`[{"keys":{"n":{"action":"add","value":null},"s":{"action":"add","value":"v"},"u":{"action":"add"},"x":{"action":"add","value":null}},"kind":"map","path":[]}]`,
		`[{"keys":{"n":{"action":"update","oldValue":null,"value":1},"s":{"action":"update","oldValue":"v","value":1},"u":{"action":"update","value":1},"x":{"action":"update","oldValue":null,"value":1}},"kind":"map","path":[]}]`,
		`[{"keys":{"n":{"action":"update","oldValue":1,"value":null},"u":{"action":"update","oldValue":1},"x":{"action":"update","oldValue":1,"value":null}},"kind":"map","path":[]}]`,
		`[{"keys":{"n":{"action":"delete","oldValue":null},"s":{"action":"delete","oldValue":1},"u":{"action":"delete"},"x":{"action":"delete","oldValue":null}},"kind":"map","path":[]}]`,
	)
}

// Slots: the deep slot is apart from the shallow one; a new listener
// replaces the old, nil detaches, and both work from inside a listener;
// two handles of one type keep their own.
func TestDeepListener_Slots(t *testing.T) {
	d := gomobile.NewDoc()
	m := d.Map("m")
	shallow, a, b := &mapChangesRec{}, &deepRecorder{}, &deepRecorder{}
	m.ObserveChanges(shallow)
	m.ObserveDeepChanges(a)
	m.SetString("k", "1")
	m.ObserveDeepChanges(b) // replaces a, keeps the shallow one
	m.SetString("k", "2")
	m.ObserveDeepChanges(nil)
	m.ObserveDeepChanges(nil) // twice: still nothing registered
	m.SetString("k", "3")
	if len(shallow.got) != 3 || len(a.got) != 1 || len(b.got) != 1 {
		t.Fatalf("shallow %d, a %d, b %d calls; want 3, 1, 1", len(shallow.got), len(a.got), len(b.got))
	}

	// Replaced from inside its own call: the new one gets the next
	// transaction, not this one.
	next := &deepRecorder{}
	calls := 0
	m.ObserveDeepChanges(deepFunc(func([]byte) {
		calls++
		m.ObserveDeepChanges(next)
	}))
	m.SetString("k", "4")
	m.SetString("k", "5")
	if calls != 1 || len(next.got) != 1 {
		t.Errorf("self-replacing listener %d calls, its replacement %d; want 1, 1", calls, len(next.got))
	}
	// Detached from inside its own call.
	calls = 0
	m.ObserveDeepChanges(deepFunc(func([]byte) {
		calls++
		m.ObserveDeepChanges(nil)
	}))
	m.SetString("k", "6")
	m.SetString("k", "7")
	if calls != 1 {
		t.Errorf("self-detaching listener called %d times, want 1", calls)
	}
	// The deep listener replaces the shallow one of its handle.
	other := &mapChangesRec{}
	m.ObserveDeepChanges(deepFunc(func([]byte) { m.ObserveChanges(other) }))
	m.SetString("k", "8")
	m.SetString("k", "9")
	if len(other.got) != 1 {
		t.Errorf("shallow listener set from a deep one got %d calls, want 1", len(other.got))
	}
	m.ObserveDeepChanges(nil)
	m.ObserveChanges(nil)

	// Two handles of one nested map each keep their own deep listener.
	nested := m.SetMap("n")
	h1, h2 := m.GetMap("n"), m.GetMap("n")
	r1, r2 := &deepRecorder{}, &deepRecorder{}
	h1.ObserveDeepChanges(r1)
	h2.ObserveDeepChanges(r2)
	h2.ObserveDeepChanges(nil) // h2 cannot detach h1's
	nested.SetString("z", "1")
	if len(r1.got) != 1 || len(r2.got) != 0 {
		t.Errorf("two handles: %d and %d calls, want 1 and 0", len(r1.got), len(r2.got))
	}
	// Paths start at the handle's own type.
	wantJSON(t, r1.got, `[{"keys":{"z":{"action":"add","value":"1"}},"kind":"map","path":[]}]`)

	// Text and Array slots too.
	tx, arr := d.Text("t"), d.Array("a")
	td, ad := &deepRecorder{}, &deepRecorder{}
	tx.ObserveDeepChanges(td)
	arr.ObserveDeepChanges(ad)
	_ = tx.InsertAt(0, "hi")
	_ = arr.PushJSON([]byte(`1`))
	_ = arr.InsertMap(1).SetJSON("k", []byte(`true`))
	wantJSON(t, td.got, `[{"delta":[{"insert":"hi"}],"keys":{},"kind":"text","path":[]}]`)
	wantJSON(t, ad.got,
		`[{"delta":[{"insert":[1]}],"kind":"array","path":[]}]`,
		`[{"delta":[{"retain":1},{"insert":[null]}],"kind":"array","path":[]}]`,
		`[{"keys":{"k":{"action":"add","value":true}},"kind":"map","path":[1]}]`,
	)
}

// eventDeltaScenario is a scenario of testdata/event-delta-fixtures.json
// (yjs 13.6.33): V2 updates of concurrent formatting, and the receivers'
// update events and final state per way of observing.
type eventDeltaScenario struct {
	Updates   []string
	Receivers []struct {
		Mode   string
		Events []struct{ Local bool }
		State  string
	}
}

func loadEventDeltaScenario(t *testing.T, name string) eventDeltaScenario {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "testdata", "event-delta-fixtures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Scenarios []struct {
			Name string
			eventDeltaScenario
		}
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	for _, sc := range f.Scenarios {
		if sc.Name == name {
			return sc.eventDeltaScenario
		}
	}
	t.Fatalf("scenario %s not found", name)
	return eventDeltaScenario{}
}

type localUpdates struct{ n int }

func (c *localUpdates) OnUpdate(_ []byte, origin string) {
	if origin != "remote" {
		c.n++
	}
}

// A deep listener reads a text's change as a yjs binding reads
// event.delta: the read deletes the formatting markers yjs's getter
// deletes, once per event however many listeners read it. The document
// ends where yjs's receiver whose observer reads the delta ends, with as
// many local updates.
func TestDeepListener_ReadsDeltaAsYjs(t *testing.T) {
	for _, c := range []struct {
		name, scenario, mode string
		listen               func(d *gomobile.Doc)
	}{
		{"text deep only", "three peers bold the same range", "observed", func(d *gomobile.Doc) {
			d.Text("t").ObserveDeepChanges(&deepRecorder{})
		}},
		{"text shallow and deep on one handle", "three peers bold the same range", "observed", func(d *gomobile.Doc) {
			h := d.Text("t")
			h.ObserveChanges(&textChanges{})
			h.ObserveDeepChanges(&deepRecorder{})
		}},
		{"text shallow and deep on two handles", "three peers bold the same range", "observed", func(d *gomobile.Doc) {
			d.Text("t").ObserveChanges(&textChanges{})
			d.Text("t").ObserveDeepChanges(&deepRecorder{})
		}},
		{"nested text under a deep map listener", "a nested text bolded by two peers", "deep", func(d *gomobile.Doc) {
			d.Map("m").ObserveDeepChanges(&deepRecorder{})
		}},
		{"texts at two depths", "texts at two depths under one deep observer, the deeper changed first", "deep", func(d *gomobile.Doc) {
			d.Map("m").ObserveDeepChanges(&deepRecorder{})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sc := loadEventDeltaScenario(t, c.scenario)
			i := slices.IndexFunc(sc.Receivers, func(r struct {
				Mode   string
				Events []struct{ Local bool }
				State  string
			}) bool {
				return r.Mode == c.mode
			})
			if i < 0 {
				t.Fatalf("no %s receiver", c.mode)
			}
			want := sc.Receivers[i]
			wantLocal := 0
			for _, e := range want.Events {
				if e.Local {
					wantLocal++
				}
			}
			d := gomobile.NewDoc()
			c.listen(d)
			local := &localUpdates{}
			d.ObserveUpdates(local)
			for _, u := range sc.Updates {
				v2, _ := hex.DecodeString(u)
				v1, err := ygo.ConvertUpdateFormatV2ToV1(v2)
				if err != nil {
					t.Fatal(err)
				}
				if err := d.ApplyUpdateWithOrigin(v1, "remote"); err != nil {
					t.Fatal(err)
				}
			}
			stateV2, _ := hex.DecodeString(want.State)
			ref := ygo.NewDoc()
			if err := ygo.ApplyUpdateV2(ref, stateV2); err != nil {
				t.Fatal(err)
			}
			if got, want := d.EncodeStateAsUpdate(), ygo.EncodeStateAsUpdate(ref); !bytes.Equal(got, want) {
				t.Errorf("final state differs from yjs's %s receiver", c.mode)
			}
			if local.n != wantLocal {
				t.Errorf("%d local updates, yjs's %s receiver has %d", local.n, c.mode, wantLocal)
			}
		})
	}
}

// XML a peer inserts into an array: the shallow listener gives null, as
// GetJSON does; the deep listener gives an element (and an XmlText) as a
// snapshot of its subtree, as the XML deep listener does, and a fragment
// as null.
func TestDeepListener_XmlInsertedIntoAnArray(t *testing.T) {
	d := gomobile.NewDoc()
	shallow, deep := &arrayChangesRec{}, &deepRecorder{}
	d.Array("a").ObserveChanges(shallow)
	d.Array("a").ObserveDeepChanges(deep)
	for _, u := range []string{
		// yjs 13.6.33, client 1: p = new Y.XmlElement("p"), p.setAttribute("k", "v"),
		// p.insert(0, [new Y.XmlText("hi")]), a.insert(0, [p]) in one transaction
		"010401000701016103017007000100060400010102686928000100016b0177017600",
		// f = new Y.XmlFragment(), f.insert(0, [new Y.XmlElement("q")]), a.insert(1, [f])
		"01020105870100040700010503017100",
	} {
		b, _ := hex.DecodeString(u)
		mustApply(t, d, b)
	}
	wantJSON(t, shallow.got, `[{"insert":[null]}]`, `[{"retain":1},{"insert":[null]}]`)
	wantJSON(t, deep.got,
		`[{"delta":[{"insert":[{"attributes":{"k":"v"},"children":[{"attributes":{},"delta":[{"insert":"hi"}],"nodeName":"#text"}],"nodeName":"p"}]}],"kind":"array","path":[]}]`,
		`[{"delta":[{"retain":1},{"insert":[null]}],"kind":"array","path":[]}]`,
	)
}
