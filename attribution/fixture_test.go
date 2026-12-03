package attribution

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/encoding"
)

// The fixtures are yjs 14.0.0-16's results (testdata/gen/gen-attribution.mjs).

type fixtureFile struct {
	Generator    string            `json:"generator"`
	Scripts      []fixtureScript   `json:"scripts"`
	Decode       []decodeCase      `json:"decode"`
	Updates      []updateCase      `json:"updates"`
	Docs         []docCase         `json:"docs"`
	Fingerprints []fingerprintCase `json:"fingerprints"`
	Projections  []projectionCase  `json:"projections"`
}

type fixtureScript struct {
	Name    string            `json:"name"`
	Ops     []map[string]any  `json:"ops"`
	Results []json.RawMessage `json:"results"`
}

type decodeCase struct {
	Name   string          `json:"name"`
	Kind   string          `json:"kind"`
	Input  string          `json:"input"`
	GoErr  bool            `json:"goErr"`
	Err    string          `json:"err"`
	Out    string          `json:"out"`
	Ranges json.RawMessage `json:"ranges"`
	V1     string          `json:"v1"`
	V2     json.RawMessage `json:"v2"`
}

type idsResult struct {
	V1      string          `json:"v1"`
	Clients json.RawMessage `json:"clients"`
}

type updateCase struct {
	Name    string    `json:"name"`
	V2      bool      `json:"v2"`
	GoErr   bool      `json:"goErr"`
	Update  string    `json:"update"`
	Err     string    `json:"err"`
	Inserts idsResult `json:"inserts"`
	Deletes idsResult `json:"deletes"`
}

type docCase struct {
	Name        string          `json:"name"`
	Update      string          `json:"update"`
	InsertsAll  json.RawMessage `json:"insertsAll"`
	InsertsLive json.RawMessage `json:"insertsLive"`
	Deletes     json.RawMessage `json:"deletes"`
}

type fingerprintCase struct {
	Name       string         `json:"name"`
	Value      map[string]any `json:"value"`
	ValueBytes string         `json:"valueBytes"`
	Hash       string         `json:"hash"`
}

type projectionCase struct {
	Attrs   [][]any        `json:"attrs"`
	Deleted bool           `json:"deleted"`
	Out     map[string]any `json:"out"`
}

func loadFixtures(t testing.TB) *fixtureFile {
	t.Helper()
	raw, err := os.ReadFile("../testdata/attribution-fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var f fixtureFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return &f
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// value builds the Go value a descriptor stands for: a "num" as a
// float64, so that JavaScript's number rules are what makes it match.
func value(t *testing.T, d map[string]any) any {
	t.Helper()
	switch d["t"] {
	case "num":
		switch v := d["v"].(type) {
		case float64:
			return v
		case string:
			return map[string]float64{"-0": math.Copysign(0, -1), "NaN": math.Float64frombits(0x7ff8000000000000), "Inf": math.Inf(1), "-Inf": math.Inf(-1)}[v]
		}
	case "int":
		return int64(d["v"].(float64))
	case "str", "bool":
		return d["v"]
	case "null":
		return nil
	case "undef":
		return ygo.Undefined{}
	case "bigint":
		n, ok := new(big.Int).SetString(d["v"].(string), 10)
		if !ok {
			t.Fatalf("bigint %v", d["v"])
		}
		return ygo.BigInt(n.Int64())
	case "bytes":
		return unhex(t, d["v"].(string))
	case "arr":
		out := []any{}
		for _, el := range d["v"].([]any) {
			out = append(out, value(t, el.(map[string]any)))
		}
		return out
	case "obj":
		out := map[string]any{}
		for _, kv := range d["v"].([]any) {
			p := kv.([]any)
			out[p[0].(string)] = value(t, p[1].(map[string]any))
		}
		return out
	}
	t.Fatalf("descriptor %v", d)
	return nil
}

func num(v any) uint64 { return uint64(v.(float64)) }

func ids(xs any) []string {
	var out []string
	for _, x := range xs.([]any) {
		out = append(out, x.(string))
	}
	return out
}

// scriptRun is the Go side of the generator's interpreter.
type scriptRun struct {
	t      *testing.T
	env    map[string]any
	label  map[*Attribute]string
	byFP   map[[16]byte]string
	result []any
}

func (r *scriptRun) attrLabel(a *Attribute) string {
	if l, ok := r.label[a]; ok {
		return l
	}
	if l, ok := r.byFP[a.Fingerprint()]; ok {
		return l + "'"
	}
	return "?'"
}

func (r *scriptRun) attrs(xs any) []*Attribute {
	out := []*Attribute{}
	for _, id := range ids(xs) {
		out = append(out, r.env[id].(*Attribute))
	}
	return out
}

func (r *scriptRun) ids(id string) Ids {
	switch x := r.env[id].(type) {
	case *IdSet:
		return x
	case *IdMap:
		return x
	}
	r.t.Fatalf("no set or map %q", id)
	return nil
}

func setRanges(s *IdSet) []any {
	out := []any{}
	for _, c := range s.Clients() {
		rs := []any{}
		for _, x := range s.clients[c].get() {
			rs = append(rs, []any{x.Clock, x.Len})
		}
		out = append(out, []any{c, rs})
	}
	return out
}

func (r *scriptRun) mapRanges(m *IdMap) []any {
	out := []any{}
	for _, c := range m.Clients() {
		rs := []any{}
		for _, x := range m.clients[c].get() {
			labels := []any{}
			for _, a := range x.Attrs {
				labels = append(labels, r.attrLabel(a))
			}
			rs = append(rs, []any{x.Clock, x.Len, labels})
		}
		out = append(out, []any{c, rs})
	}
	return out
}

func (r *scriptRun) step(op map[string]any) {
	t := r.t
	id, _ := op["id"].(string)
	switch op["op"] {
	case "attr":
		a, err := NewAttribute(op["name"].(string), value(t, op["value"].(map[string]any)))
		if err != nil {
			t.Fatal(err)
		}
		r.env[id] = a
		r.label[a] = id
		if _, ok := r.byFP[a.Fingerprint()]; !ok {
			r.byFP[a.Fingerprint()] = id
		}
	case "set":
		r.env[id] = NewIdSet()
	case "map":
		r.env[id] = NewIdMap()
	case "add":
		r.env[id].(*IdSet).Add(num(op["c"]), num(op["k"]), num(op["n"]))
	case "madd":
		r.env[id].(*IdMap).Add(num(op["c"]), num(op["k"]), num(op["n"]), r.attrs(op["a"]))
	case "del":
		r.env[id].(*IdSet).Delete(num(op["c"]), num(op["k"]), num(op["n"]))
	case "mdel":
		r.env[id].(*IdMap).Delete(num(op["c"]), num(op["k"]), num(op["n"]))
	case "fromSet":
		r.env[id] = IdMapFromIdSet(r.env[op["set"].(string)].(*IdSet), r.attrs(op["a"]))
	case "mergeSets":
		var of []*IdSet
		for _, x := range ids(op["of"]) {
			of = append(of, r.env[x].(*IdSet))
		}
		r.env[id] = MergeIdSets(of...)
	case "mergeMaps":
		var of []*IdMap
		for _, x := range ids(op["of"]) {
			of = append(of, r.env[x].(*IdMap))
		}
		r.env[id] = MergeIdMaps(of...)
	case "insertSet":
		InsertIntoIdSet(r.env[op["dest"].(string)].(*IdSet), r.env[op["src"].(string)].(*IdSet))
	case "insertMap":
		InsertIntoIdMap(r.env[op["dest"].(string)].(*IdMap), r.env[op["src"].(string)].(*IdMap))
	case "diffSet":
		r.env[id] = DiffIdSet(r.env[op["set"].(string)].(*IdSet), r.ids(op["ex"].(string)))
	case "diffMap":
		r.env[id] = DiffIdMap(r.env[op["map"].(string)].(*IdMap), r.ids(op["ex"].(string)))
	case "isectSet":
		r.env[id] = IntersectIdSets(r.env[op["a"].(string)].(*IdSet), r.ids(op["b"].(string)))
	case "isectMap":
		r.env[id] = IntersectIdMaps(r.env[op["a"].(string)].(*IdMap), r.ids(op["b"].(string)))
	case "decV1":
		s, err := DecodeIdSetV1(unhex(t, op["hex"].(string)))
		if err != nil {
			t.Fatal(err)
		}
		r.env[id] = s
	case "decMap":
		m, err := DecodeIdMap(unhex(t, op["hex"].(string)))
		if err != nil {
			t.Fatal(err)
		}
		r.env[id] = m
	case "redecodeMap":
		m, err := DecodeIdMap(EncodeIdMap(r.env[op["src"].(string)].(*IdMap)))
		if err != nil {
			t.Fatal(err)
		}
		r.env[id] = m
	case "check":
		switch o := r.env[id].(type) {
		case *IdSet:
			res := map[string]any{"v1": hex.EncodeToString(o.EncodeV1()), "ranges": setRanges(o)}
			if b, err := o.EncodeV2(); err != nil {
				res["v2"] = map[string]any{"err": "error"}
			} else {
				res["v2"] = hex.EncodeToString(b)
			}
			r.result = append(r.result, res)
		case *IdMap:
			r.result = append(r.result, map[string]any{"bytes": hex.EncodeToString(EncodeIdMap(o)), "ranges": r.mapRanges(o)})
		}
	case "slice":
		var out []any
		switch o := r.env[id].(type) {
		case *IdSet:
			for _, x := range o.Slice(num(op["c"]), num(op["k"]), num(op["n"])) {
				out = append(out, []any{x.Clock, x.Len, x.Exists})
			}
		case *IdMap:
			for _, x := range o.Slice(num(op["c"]), num(op["k"]), num(op["n"])) {
				var labels any
				if x.Attrs != nil {
					ls := []any{}
					for _, a := range x.Attrs {
						ls = append(ls, r.attrLabel(a))
					}
					labels = ls
				}
				out = append(out, []any{x.Clock, x.Len, labels})
			}
		}
		r.result = append(r.result, map[string]any{"slice": out})
	case "has":
		var has bool
		switch o := r.env[id].(type) {
		case *IdSet:
			has = o.Has(num(op["c"]), num(op["k"]))
		case *IdMap:
			has = o.Has(num(op["c"]), num(op["k"]))
		}
		r.result = append(r.result, map[string]any{"has": has})
	case "equal":
		r.result = append(r.result, map[string]any{"equal": r.env[op["a"].(string)].(*IdSet).Equal(r.env[op["b"].(string)].(*IdSet))})
	default:
		t.Fatalf("op %v", op["op"])
	}
}

// normalize turns a value into what encoding/json gives back for it, so
// Go's results and yjs's compare as JSON.
func normalize(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestFixtures_Scripts runs each of yjs's operation scripts and requires
// yjs's bytes, ranges and slices at every check.
func TestFixtures_Scripts(t *testing.T) {
	f := loadFixtures(t)
	if len(f.Scripts) < 300 {
		t.Fatalf("%d scripts", len(f.Scripts))
	}
	for _, sc := range f.Scripts {
		t.Run(sc.Name, func(t *testing.T) {
			r := &scriptRun{t: t, env: map[string]any{}, label: map[*Attribute]string{}, byFP: map[[16]byte]string{}}
			for _, op := range sc.Ops {
				r.step(op)
			}
			if len(r.result) != len(sc.Results) {
				t.Fatalf("%d results, yjs %d", len(r.result), len(sc.Results))
			}
			for i, want := range sc.Results {
				var w any
				if err := json.Unmarshal(want, &w); err != nil {
					t.Fatal(err)
				}
				// yjs's V2 error message is its own; only that it failed counts.
				if m, ok := w.(map[string]any); ok {
					if v2, ok := m["v2"].(map[string]any); ok && v2["err"] != nil {
						v2["err"] = "error"
					}
				}
				if got := normalize(t, r.result[i]); !reflect.DeepEqual(got, w) {
					t.Fatalf("result %d (after op %s):\n go  %v\n yjs %v", i, checkOp(sc.Ops, i), got, w)
				}
			}
		})
	}
}

// checkOp names the op that produced result i, for the failure message.
func checkOp(ops []map[string]any, i int) string {
	n := 0
	for k, op := range ops {
		switch op["op"] {
		case "check", "slice", "has", "equal":
			if n == i {
				return fmt.Sprintf("#%d %v", k, op)
			}
			n++
		}
	}
	return "?"
}

// TestFixtures_Decode: what yjs reads from hand-written and canonical
// bytes, written back; its errors are errors here, and where yjs reads an
// out-of-order intern reference into an undefined entry ygo refuses it.
func TestFixtures_Decode(t *testing.T) {
	for _, c := range loadFixtures(t).Decode {
		t.Run(c.Name, func(t *testing.T) {
			in := unhex(t, c.Input)
			switch c.Kind {
			case "map":
				m, err := DecodeIdMap(in)
				if c.GoErr || c.Err != "" {
					if err == nil {
						t.Fatalf("decoded, yjs: %q", c.Err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := hex.EncodeToString(EncodeIdMap(m)); got != c.Out {
					t.Fatalf("written back\n go  %s\n yjs %s", got, c.Out)
				}
				var ranges []any
				for _, cl := range m.Clients() {
					rs := []any{}
					for _, x := range m.clients[cl].get() {
						names := []any{}
						for _, a := range x.Attrs {
							names = append(names, a.Name)
						}
						rs = append(rs, []any{cl, x.Clock, x.Len, names})
					}
					ranges = append(ranges, []any{cl, rs})
				}
				var want []any
				if err := json.Unmarshal(c.Ranges, &want); err != nil {
					t.Fatal(err)
				}
				// yjs lists [clock, len, names]; drop the client repeated above.
				for _, cl := range ranges {
					for i, x := range cl.([]any)[1].([]any) {
						cl.([]any)[1].([]any)[i] = x.([]any)[1:]
					}
				}
				if got := normalize(t, ranges); !reflect.DeepEqual(got, normalize(t, want)) {
					t.Fatalf("ranges\n go  %v\n yjs %v", got, want)
				}
			default:
				dec := DecodeIdSetV1
				if c.Kind == "setV2" {
					dec = DecodeIdSetV2
				}
				s, err := dec(in)
				if c.Err != "" {
					if err == nil {
						t.Fatalf("decoded, yjs: %q", c.Err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := hex.EncodeToString(s.EncodeV1()); got != c.V1 {
					t.Fatalf("V1\n go  %s\n yjs %s", got, c.V1)
				}
				var wantV2 any
				_ = json.Unmarshal(c.V2, &wantV2)
				b, err := s.EncodeV2()
				if m, ok := wantV2.(map[string]any); ok && m["err"] != nil {
					if err == nil {
						t.Fatalf("V2 written, yjs: %v", m["err"])
					}
				} else if err != nil || hex.EncodeToString(b) != wantV2 {
					t.Fatalf("V2 %x %v, yjs %v", b, err, wantV2)
				}
			}
		})
	}
}

func clientRanges(s *IdSet) []any { return setRanges(s) }

// TestFixtures_UpdateIdRanges: readUpdateIdRanges(V2) of each update, or
// an error where yjs throws or ygo refuses the update's content.
func TestFixtures_UpdateIdRanges(t *testing.T) {
	for _, c := range loadFixtures(t).Updates {
		t.Run(c.Name, func(t *testing.T) {
			read := UpdateIdRanges
			if c.V2 {
				read = UpdateIdRangesV2
			}
			got, err := read(unhex(t, c.Update))
			// ygo refuses legacy ContentJSON and a V2 string cut inside a
			// surrogate pair, as its update utilities do; yjs reads them.
			if c.GoErr || c.Err != "" {
				if err == nil {
					t.Fatalf("read, yjs: %q", c.Err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, half := range []struct {
				name string
				set  *IdSet
				want idsResult
			}{{"inserts", got.Inserts, c.Inserts}, {"deletes", got.Deletes, c.Deletes}} {
				if v1 := hex.EncodeToString(half.set.EncodeV1()); v1 != half.want.V1 {
					t.Errorf("%s V1\n go  %s\n yjs %s", half.name, v1, half.want.V1)
				}
				var want any
				_ = json.Unmarshal(half.want.Clients, &want)
				if g := normalize(t, clientRanges(half.set)); !reflect.DeepEqual(g, want) {
					t.Errorf("%s\n go  %v\n yjs %v", half.name, g, want)
				}
			}
		})
	}
}

// TestFixtures_DocSets: the insert and delete sets of a document holding
// yjs's update, as yjs's struct store gives them.
func TestFixtures_DocSets(t *testing.T) {
	for _, c := range loadFixtures(t).Docs {
		t.Run(c.Name, func(t *testing.T) {
			d := ygo.NewDoc()
			if err := ygo.ApplyUpdate(d, unhex(t, c.Update)); err != nil {
				t.Fatal(err)
			}
			for _, x := range []struct {
				name string
				set  *IdSet
				want json.RawMessage
			}{{"all inserts", InsertSet(d, false), c.InsertsAll}, {"live inserts", InsertSet(d, true), c.InsertsLive}, {"deletes", DeleteSet(d), c.Deletes}} {
				var want []any
				_ = json.Unmarshal(x.want, &want)
				// Client order follows each store's first sight of a client;
				// compare by client.
				got := normalize(t, clientRanges(x.set)).([]any)
				sortByClient := func(xs []any) {
					slices.SortFunc(xs, func(a, b any) int {
						return int(a.([]any)[0].(float64) - b.([]any)[0].(float64))
					})
				}
				sortByClient(got)
				sortByClient(want)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s\n go  %v\n yjs %v", x.name, got, want)
				}
			}
		})
	}
}

// inJSOrder reports whether every object in a descriptor lists its keys
// in JavaScript enumeration order, the order a Go map is written in.
func inJSOrder(d map[string]any) bool {
	switch d["t"] {
	case "arr":
		for _, el := range d["v"].([]any) {
			if !inJSOrder(el.(map[string]any)) {
				return false
			}
		}
	case "obj":
		var keys []string
		for _, kv := range d["v"].([]any) {
			p := kv.([]any)
			keys = append(keys, p[0].(string))
			if !inJSOrder(p[1].(map[string]any)) {
				return false
			}
		}
		m := map[string]bool{}
		for _, k := range keys {
			m[k] = true
		}
		return slices.Equal(keys, anyval.SortedJSOrder(m))
	}
	return true
}

// TestFixtures_Fingerprints: yjs's hash of each name and value, for the
// value decoded from yjs's bytes (key order kept) and, where Go's map
// order is the same, for the value built in Go.
func TestFixtures_Fingerprints(t *testing.T) {
	for _, c := range loadFixtures(t).Fingerprints {
		t.Run(fmt.Sprintf("%s %v", c.Name, c.Value), func(t *testing.T) {
			want, err := base64.StdEncoding.DecodeString(c.Hash)
			if err != nil {
				t.Fatal(err)
			}
			v, order, rest, err := encoding.DecodeAnyKeepOrder(unhex(t, c.ValueBytes))
			if err != nil || len(rest) != 0 {
				t.Fatalf("value bytes: %v, %d left", err, len(rest))
			}
			decoded := &Attribute{Name: c.Name, Value: v, order: order}
			if fp := decoded.Fingerprint(); !slices.Equal(fp[:], want) {
				t.Errorf("decoded: %x, yjs %x", fp, want)
			}
			if got := hex.EncodeToString(decoded.appendValue(nil)); got != c.ValueBytes {
				t.Errorf("decoded value written back %s, yjs %s", got, c.ValueBytes)
			}
			if inJSOrder(c.Value) {
				built, err := NewAttribute(c.Name, value(t, c.Value))
				if err != nil {
					t.Fatal(err)
				}
				if fp := built.Fingerprint(); !slices.Equal(fp[:], want) {
					t.Errorf("built in Go: %x, yjs %x (value %s)", fp, want, hex.EncodeToString(built.appendValue(nil)))
				}
			}
		})
	}
}

// TestFixtures_Projections: createAttributionFromAttributionItems.
func TestFixtures_Projections(t *testing.T) {
	for i, c := range loadFixtures(t).Projections {
		attrs := []*Attribute{}
		for _, a := range c.Attrs {
			attrs = append(attrs, MustAttribute(a[0].(string), value(t, a[1].(map[string]any))))
		}
		if got := normalize(t, Attribution(attrs, c.Deleted)); !reflect.DeepEqual(got, normalize(t, c.Out)) {
			t.Errorf("projection %d\n go  %v\n yjs %v", i, got, c.Out)
		}
	}
	if Attribution(nil, false) != nil {
		t.Error("nil attributes project to non-nil")
	}
}
