package ygo_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/Deln0r/ygo"
)

// The fixtures in testdata/subdoc-event-fixtures.json record what yjs
// 13.6.33 does with subdocuments: its 'subdocs' events (the destroy echo of
// a removed subdocument included), the subdocuments a document holds after
// each step with their options, and the bytes. This test replays the steps
// on a ygo writer where its API covers them, applies yjs's updates to ygo
// receivers in order and in reverse (references waiting in the pending
// queue first), as V1 and as V2, and compares the logs and the bytes.

type subdocEventFile struct {
	Scenarios []subdocEventScenario `json:"scenarios"`
}

type subdocEventScenario struct {
	Name             string            `json:"name"`
	Local            bool              `json:"local"`
	Parent           map[string]any    `json:"parent"`
	ParentReceiver   map[string]any    `json:"parent_receiver"`
	ReceiverClient   uint64            `json:"receiver_client"`
	Undo             bool              `json:"undo"`
	IDs              bool              `json:"ids"`
	Steps            []subdocEventStep `json:"steps"`
	Updates          []struct{ V1, V2 string }
	StateV1          string   `json:"state_v1"`
	StateV2          string   `json:"state_v2"`
	ExpectedLocal    []string `json:"expected_local"`
	ExpectedRemote   []string `json:"expected_remote"`
	ExpectedReversed []string `json:"expected_reversed"`
}

type subdocEventStep struct {
	Txn  []subdocEventOp `json:"txn"`
	Load *string         `json:"load"`
	Undo bool            `json:"undo"`
	Redo bool            `json:"redo"`
	// Destroy steps (ids scenarios): the handle at a path of keys, a
	// handle by its number, the writer itself; a transaction on a
	// subdocument's map "m".
	Destroy     []string        `json:"destroy"`
	LoadAdded   bool            `json:"loadAdded"`
	DestroyID   string          `json:"destroyId"`
	DestroyRoot bool            `json:"destroyRoot"`
	SubTxn      []string        `json:"subTxn"`
	Ops         []subdocEventOp `json:"ops"`
	// OnDestroyLoad: from here on, handle [0]'s 'destroy' loads handle [1].
	OnDestroyLoad []string `json:"onDestroyLoad"`
	// LoadFrom: the next call of a callback (Cb: "observe" on the map, or
	// a "subdocs", "update" or "afterTransaction" handler of the writer)
	// loads the handle under Key once and logs its ShouldLoad before and
	// after. LoadAgain: the same on every call (up to three), then a Load
	// of that handle outside any transaction, whose own report calls the
	// callback first.
	LoadFrom  *subdocLoadFrom `json:"loadFrom"`
	LoadAgain *subdocLoadFrom `json:"loadAgain"`
}

type subdocLoadFrom struct {
	Cb  string `json:"cb"`
	Key string `json:"key"`
}

// labels numbers handles in the order first seen, as the generator does
// in ids scenarios (guid#n); without it a handle is its GUID.
type labels struct {
	n       int
	ids     map[*ygo.Doc]int
	byLabel map[string]*ygo.Doc
	watched map[*ygo.Doc]bool
}

func newLabels() *labels {
	return &labels{ids: map[*ygo.Doc]int{}, byLabel: map[string]*ygo.Doc{}, watched: map[*ygo.Doc]bool{}}
}

func (l *labels) label(d *ygo.Doc) string {
	if l == nil {
		return d.GUID()
	}
	if _, ok := l.ids[d]; !ok {
		l.n++
		l.ids[d] = l.n
		l.byLabel[fmt.Sprintf("%s#%d", d.GUID(), l.n)] = d
	}
	return fmt.Sprintf("%s#%d", d.GUID(), l.ids[d])
}

// drops is the generator's drops line: every numbered handle's
// ListenerDrops, in number order.
func (l *labels) drops() string {
	type e struct {
		n int
		s string
	}
	var es []e
	for lb, d := range l.byLabel {
		es = append(es, e{l.ids[d], fmt.Sprintf("%s=%d", lb, d.ListenerDrops())})
	}
	sort.Slice(es, func(i, j int) bool { return es[i].n < es[j].n })
	parts := make([]string, len(es))
	for i, x := range es {
		parts[i] = x.s
	}
	return "drops " + strings.Join(parts, " ")
}

func (l *labels) list(docs []*ygo.Doc) string {
	out := make([]string, len(docs))
	for i, d := range docs {
		out[i] = l.label(d)
	}
	return jsonList(out)
}

// watchDeep is the generator's watch in ids scenarios: d's 'subdocs'
// events with numbered handles, its 'destroy', and the same for every
// handle an event reports, from when it is reported.
func (l *labels) watchDeep(d *ygo.Doc, name string, log *[]string) {
	if l.watched[d] {
		return
	}
	l.watched[d] = true
	prefix := ""
	if name != "" {
		prefix = name + " "
	}
	d.OnSubdocs(func(e ygo.SubdocsEvent) {
		*log = append(*log, fmt.Sprintf("%ssubdocs added=%s removed=%s loaded=%s guids=%s",
			prefix, l.list(e.AddedDocs), l.list(e.RemovedDocs), l.list(e.LoadedDocs), jsonList(d.Subdocs())))
		for _, set := range [][]*ygo.Doc{e.AddedDocs, e.RemovedDocs, e.LoadedDocs} {
			for _, h := range set {
				l.watchDeep(h, l.label(h), log)
			}
		}
	})
	d.OnDestroy(func(x *ygo.Doc) { *log = append(*log, "destroy "+l.label(x)) })
}

type subdocEventOp struct {
	Op     string         `json:"op"`
	Key    string         `json:"key"`
	Index  uint64         `json:"index"`
	Length uint64         `json:"length"`
	Value  any            `json:"value"`
	Opts   map[string]any `json:"opts"`
}

func TestSubdocEvents_Fixtures(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "subdoc-event-fixtures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f subdocEventFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Scenarios) == 0 {
		t.Fatal("no scenarios")
	}
	for _, sc := range f.Scenarios {
		for _, v2 := range []bool{false, true} {
			for _, reversed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/remote/v2=%v/reversed=%v", sc.Name, v2, reversed), func(t *testing.T) {
					d := ygo.NewDocWithOptions(ygo.Options{ClientID: sc.ReceiverClient, CollectionID: optString(sc.ParentReceiver, "collectionid")})
					var log []string
					var lab *labels
					if sc.IDs {
						lab = newLabels()
						lab.watchDeep(d, "", &log)
					} else {
						watchSubdocs(d, &log)
					}
					order := make([]int, len(sc.Updates))
					for i := range order {
						order[i] = i
						if reversed {
							order[i] = len(order) - 1 - i
						}
					}
					for _, i := range order {
						log = append(log, "--")
						apply, raw := ygo.ApplyUpdate, sc.Updates[i].V1
						if v2 {
							apply, raw = ygo.ApplyUpdateV2, sc.Updates[i].V2
						}
						b, _ := hex.DecodeString(raw)
						if err := apply(d, b); err != nil {
							t.Fatal(err)
						}
						log = append(log, describeSubdocs(d, lab)...)
						if lab != nil {
							log = append(log, lab.drops())
						}
					}
					log = append(log, "state "+hex.EncodeToString(ygo.EncodeStateAsUpdate(d))+" "+hex.EncodeToString(ygo.EncodeStateAsUpdateV2(d)))
					want := sc.ExpectedRemote
					if reversed {
						want = sc.ExpectedReversed
					}
					compareDeepLogs(t, log, want)
				})
			}
		}
		if !sc.Local {
			continue
		}
		t.Run(sc.Name+"/local", func(t *testing.T) {
			wopts := ygo.Options{ClientID: 7, CollectionID: optString(sc.Parent, "collectionid")}
			var lab *labels
			if sc.IDs {
				wopts.GUID = "root"
				lab = newLabels()
			}
			d := ygo.NewDocWithOptions(wopts)
			m := ygo.NewMap(d, "m")
			a := ygo.NewArray(d, "a")
			var um *ygo.UndoManager
			if sc.Undo {
				um = ygo.NewUndoManagerWithOptions(d, ygo.UndoManagerOptions{CaptureTimeout: -1}, m, a)
			}
			var log []string
			if lab != nil {
				lab.watchDeep(d, "", &log)
			} else {
				watchSubdocs(d, &log)
			}
			resolve := func(path []string) *ygo.Doc {
				sub, ok := m.GetDoc(d, path[0])
				for _, k := range path[1:] {
					if !ok {
						break
					}
					sub, ok = ygo.NewMap(sub, "m").GetDoc(sub, k)
				}
				if !ok {
					t.Fatalf("no subdocument at %v", path)
				}
				return sub
			}
			runOps := func(doc *ygo.Doc, m *ygo.Map, a *ygo.Array, ops []subdocEventOp) {
				txn := doc.WriteTxn()
				for _, op := range ops {
					switch op.Op {
					case "setDoc":
						sub := subdocFromOpts(op.Opts)
						lab.label(sub)
						if err := m.SetSubdoc(txn, op.Key, sub); err != nil {
							t.Fatal(err)
						}
					case "insertDoc":
						if err := a.InsertSubdoc(txn, op.Index, subdocFromOpts(op.Opts)); err != nil {
							t.Fatal(err)
						}
					case "delete":
						m.Delete(txn, op.Key)
					case "arrayDelete":
						a.Delete(txn, op.Index, op.Length)
					case "set":
						m.Set(txn, op.Key, metaFromJSON(op.Value))
					case "load":
						keyHandle(t, m, op.Key).Load()
					default:
						t.Fatalf("op %s", op.Op)
					}
				}
				txn.Commit()
			}
			for _, st := range sc.Steps {
				log = append(log, "--")
				switch {
				case st.Txn != nil:
					runOps(d, m, a, st.Txn)
				case st.SubTxn != nil:
					sd := resolve(st.SubTxn)
					runOps(sd, ygo.NewMap(sd, "m"), ygo.NewArray(sd, "a"), st.Ops)
				case st.Destroy != nil:
					if st.LoadAdded {
						var off func()
						off = d.OnSubdocs(func(e ygo.SubdocsEvent) {
							off()
							for _, h := range e.AddedDocs {
								h.Load()
							}
						})
					}
					resolve(st.Destroy).Destroy()
				case st.DestroyID != "":
					h := lab.byLabel[st.DestroyID]
					if h == nil {
						t.Fatalf("no handle %s", st.DestroyID)
					}
					h.Destroy()
				case st.DestroyRoot:
					d.Destroy()
				case st.OnDestroyLoad != nil:
					a, b := lab.byLabel[st.OnDestroyLoad[0]], lab.byLabel[st.OnDestroyLoad[1]]
					if a == nil || b == nil {
						t.Fatalf("no handles %v", st.OnDestroyLoad)
					}
					a.OnDestroy(func(*ygo.Doc) { b.Load() })
				case st.LoadFrom != nil || st.LoadAgain != nil:
					lf := st.LoadFrom
					if lf == nil {
						lf = st.LoadAgain
					}
					h := keyHandle(t, m, lf.Key)
					limit := 1
					if st.LoadAgain != nil {
						limit = 3
					}
					calls := 0
					fire := func() {
						if calls == limit {
							return
						}
						calls++
						before := h.ShouldLoad()
						h.Load()
						log = append(log, fmt.Sprintf("load %s shouldLoad %v->%v", lab.label(h), before, h.ShouldLoad()))
					}
					switch lf.Cb {
					case "observe":
						m.Observe(func(*ygo.MapEvent) { fire() })
					case "subdocs":
						d.OnSubdocs(func(ygo.SubdocsEvent) { fire() })
					case "update":
						d.OnUpdate(func([]byte, any) { fire() })
					case "afterTransaction":
						d.OnAfterTransaction(func(*ygo.TransactionMut) { fire() })
					default:
						t.Fatalf("callback %q", lf.Cb)
					}
					if st.LoadAgain != nil {
						h.Load()
					}
				case st.Load != nil:
					sub, ok := m.GetDoc(d, *st.Load)
					if !ok {
						t.Fatalf("no subdocument under %q", *st.Load)
					}
					sub.Load()
				case st.Undo:
					um.Undo()
				case st.Redo:
					um.Redo()
				}
				log = append(log, describeSubdocs(d, lab)...)
				if lab != nil {
					log = append(log, lab.drops())
				}
			}
			compareDeepLogs(t, log, sc.ExpectedLocal)
			if got := hex.EncodeToString(ygo.EncodeStateAsUpdate(d)); got != sc.StateV1 {
				t.Errorf("state V1\n got %s\nwant %s", got, sc.StateV1)
			}
			if got := hex.EncodeToString(ygo.EncodeStateAsUpdateV2(d)); got != sc.StateV2 {
				t.Errorf("state V2\n got %s\nwant %s", got, sc.StateV2)
			}
		})
	}
}

// keyHandle is the handle of the reference last set under key, deleted or
// not, as the generator reads m._map.get(key).content.doc.
func keyHandle(t *testing.T, m *ygo.Map, key string) *ygo.Doc {
	t.Helper()
	var sub *ygo.Doc
	if it := m.Branch().Map[key]; it != nil {
		sub, _ = it.Content.DocHandle.(*ygo.Doc)
	}
	if sub == nil {
		t.Fatalf("no reference under %q", key)
	}
	return sub
}

func optString(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// subdocFromOpts is new Y.Doc(opts) in Go.
func subdocFromOpts(o map[string]any) *ygo.Doc {
	opts := ygo.Options{}
	if g, ok := o["guid"].(string); ok {
		opts.GUID = g
	}
	if v, ok := o["autoLoad"].(bool); ok {
		opts.AutoLoad = v
	}
	if v, ok := o["gc"].(bool); ok && !v {
		opts.DisableGC = true
	}
	if v, ok := o["shouldLoad"].(bool); ok && !v {
		opts.DeferLoad = true
	}
	if v, ok := o["collectionid"].(string); ok {
		opts.CollectionID = v
	}
	if v, ok := o["meta"]; ok {
		opts.Meta = metaFromJSON(v)
	}
	return ygo.NewDocWithOptions(opts)
}

// metaFromJSON turns a JSON meta from the fixture into Go values: whole
// numbers as int64, an object {"0":..} of byte values... JSON has no bytes,
// so the generator's Uint8Array meta arrives as an object of indices.
func metaFromJSON(v any) any {
	switch x := v.(type) {
	case float64:
		if x == math.Trunc(x) {
			return int64(x)
		}
		return x
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = metaFromJSON(e)
		}
		return out
	case map[string]any:
		if isByteObject(x) {
			b := make([]byte, len(x))
			for k, e := range x {
				var i int
				fmt.Sscan(k, &i)
				b[i] = byte(e.(float64))
			}
			return b
		}
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = metaFromJSON(e)
		}
		return out
	}
	return v
}

func isByteObject(m map[string]any) bool {
	if len(m) == 0 {
		return false
	}
	for i := 0; i < len(m); i++ {
		if _, ok := m[fmt.Sprint(i)]; !ok {
			return false
		}
	}
	return true
}

func watchSubdocs(d *ygo.Doc, log *[]string) {
	d.OnSubdocs(func(e ygo.SubdocsEvent) {
		*log = append(*log, fmt.Sprintf("subdocs added=%s removed=%s loaded=%s guids=%s",
			jsonList(e.Added), jsonList(e.Removed), jsonList(e.Loaded), jsonList(d.Subdocs())))
	})
}

func jsonList(s []string) string {
	if s == nil {
		s = []string{}
	}
	return deepJSON(s)
}

func describeSubdocs(d *ygo.Doc, lab *labels) []string {
	var out []string
	for _, s := range d.GetSubdocs() {
		var meta any
		if m := s.Meta(); m != nil {
			meta = canonMeta(m)
		}
		var col any = map[string]any{"$null": true}
		if c, ok := s.CollectionIDValue(); ok {
			col = canonMeta(c)
		}
		out = append(out, "doc "+deepJSON([]any{lab.label(s), s.ShouldLoad(), s.AutoLoad(), s.GC(), meta, col, s.ClientID() == d.ClientID(), s.IsDestroyed()}))
	}
	return out
}

// canonMeta is the generator's canon: objects with sorted keys, the
// values JSON cannot tell apart tagged.
func canonMeta(v any) any {
	switch x := v.(type) {
	case ygo.Undefined:
		return map[string]any{"$undefined": true}
	case ygo.BigInt:
		return map[string]any{"$bigint": fmt.Sprint(int64(x))}
	case float64:
		switch {
		case math.IsNaN(x):
			return map[string]any{"$nan": true}
		case x == 0 && math.Signbit(x):
			return map[string]any{"$negzero": true}
		case math.IsInf(x, 0):
			if x > 0 {
				return map[string]any{"$inf": 1}
			}
			return map[string]any{"$inf": -1}
		}
		return x
	case []byte:
		return map[string]any{"$bytes": hex.EncodeToString(x)}
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = canonMeta(e)
		}
		return out
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		pairs := make([]any, len(keys))
		for i, k := range keys {
			pairs[i] = []any{k, canonMeta(x[k])}
		}
		return map[string]any{"$obj": pairs}
	}
	return v
}

// The update utilities keep a subdocument meta's key order, as yjs writes
// what it read.
func TestSubdocEvents_MetaOrderThroughUtilities(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "subdoc-event-fixtures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f subdocEventFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	for _, sc := range f.Scenarios {
		if sc.Name != "meta-key-order" {
			continue
		}
		u, _ := hex.DecodeString(sc.Updates[0].V1)
		u2, _ := hex.DecodeString(sc.Updates[0].V2)
		diff, err := ygo.DiffUpdate(u, []byte{0})
		if err != nil || !bytes.Equal(diff, u) {
			t.Errorf("DiffUpdate %x, %v", diff, err)
		}
		merged, err := ygo.MergeUpdates([][]byte{u, u})
		if err != nil || !bytes.Equal(merged, u) {
			t.Errorf("MergeUpdates %x, %v", merged, err)
		}
		v2, err := ygo.ConvertUpdateFormatV1ToV2(u)
		if err != nil || !bytes.Equal(v2, u2) {
			t.Errorf("V1 to V2 %x, %v; want yjs's %x", v2, err, u2)
		}
		return
	}
	t.Fatal("scenario meta-key-order not found")
}
