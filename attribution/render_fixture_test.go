package attribution_test

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"reflect"
	"sort"
	"sync"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/attribution"
)

// The fixtures are yjs 14.0.0-16's renderings
// (testdata/gen/gen-attribution-render.mjs).

type renderUpdate struct {
	Author string  `json:"author"`
	At     float64 `json:"at"`
	Hex    string  `json:"hex"`
	V2     bool    `json:"v2"`
}

type renderCase struct {
	Name    string         `json:"name"`
	Updates []renderUpdate `json:"updates"`
	Renders []struct {
		GC   bool            `json:"gc"`
		Root string          `json:"root"`
		Type string          `json:"type"`
		Am   string          `json:"am"`
		Opts map[string]any  `json:"opts"`
		JSON json.RawMessage `json:"json"`
	} `json:"renders"`
	Diffs []struct {
		PrevCount int             `json:"prevCount"`
		NextGC    bool            `json:"nextGC"`
		JSON      json.RawMessage `json:"json"`
		Err       string          `json:"err"`
	} `json:"diffs"`
	Snapshots []struct {
		PrevCount int             `json:"prevCount"`
		Root      string          `json:"root"`
		Type      string          `json:"type"`
		Both      bool            `json:"both"`
		JSON      json.RawMessage `json:"json"`
		Err       string          `json:"err"`
	} `json:"snapshots"`
}

// Where yjs throws, ygo's own output is pinned in
// testdata/attribution-render-divergent.json (go test -update-divergent
// rewrites it): a map key with no piece to render is left out.
var updateDivergent = flag.Bool("update-divergent", false, "rewrite testdata/attribution-render-divergent.json")

var divergent = struct {
	sync.Mutex
	loaded bool
	want   map[string]json.RawMessage
	got    map[string]json.RawMessage
}{want: map[string]json.RawMessage{}, got: map[string]json.RawMessage{}}

const divergentPath = "../testdata/attribution-render-divergent.json"

// checkDivergent compares ygo's output for a case yjs throws on with the
// pinned one, or records it with -update-divergent.
func checkDivergent(t *testing.T, key string, got any) {
	t.Helper()
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	divergent.Lock()
	defer divergent.Unlock()
	if !divergent.loaded {
		divergent.loaded = true
		if b, err := os.ReadFile(divergentPath); err == nil {
			if err := json.Unmarshal(b, &divergent.want); err != nil {
				t.Fatal(err)
			}
		}
	}
	divergent.got[key] = raw
	if *updateDivergent {
		return
	}
	want, ok := divergent.want[key]
	if !ok {
		t.Errorf("%s: no pinned output (run with -update-divergent)", key)
		return
	}
	if same, g, w := sameJSON(t, json.RawMessage(raw), want); !same {
		t.Errorf("%s: output changed:\n now    %s\n pinned %s", key, g, w)
	}
}

func TestMain(m *testing.M) {
	flag.Parse()
	code := m.Run()
	if *updateDivergent && code == 0 {
		keys := make([]string, 0, len(divergent.got))
		for k := range divergent.got {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := map[string]json.RawMessage{}
		for _, k := range keys {
			out[k] = divergent.got[k]
		}
		b, _ := json.MarshalIndent(out, "", " ")
		if err := os.WriteFile(divergentPath, append(b, '\n'), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	os.Exit(code)
}

func loadRenderCases(t *testing.T) []renderCase {
	t.Helper()
	raw, err := os.ReadFile("../testdata/attribution-render-fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Cases []renderCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f.Cases
}

func applied(t *testing.T, ups []renderUpdate, gc bool) *ygo.Doc {
	t.Helper()
	d := ygo.NewDocWithOptions(ygo.Options{DisableGC: !gc})
	for _, u := range ups {
		b, _ := hex.DecodeString(u.Hex)
		apply := ygo.ApplyUpdate
		if u.V2 {
			apply = ygo.ApplyUpdateV2
		}
		if err := apply(d, b); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// stampedMaps builds the IdMaps the generator builds: each update's IDs
// with its author and time.
func stampedMaps(t *testing.T, ups []renderUpdate) (ins, del *attribution.IdMap) {
	t.Helper()
	ins, del = attribution.NewIdMap(), attribution.NewIdMap()
	for _, u := range ups {
		b, _ := hex.DecodeString(u.Hex)
		read := attribution.UpdateIdRanges
		if u.V2 {
			read = attribution.UpdateIdRangesV2
		}
		ids, err := read(b)
		if err != nil {
			t.Fatal(err)
		}
		ins = attribution.MergeIdMaps(ins, attribution.IdMapFromIdSet(ids.Inserts, []*attribution.Attribute{attribution.MustAttribute("insert", u.Author), attribution.MustAttribute("insertedAt", u.At)}))
		del = attribution.MergeIdMaps(del, attribution.IdMapFromIdSet(ids.Deletes, []*attribution.Attribute{attribution.MustAttribute("delete", u.Author), attribution.MustAttribute("deletedAt", u.At)}))
	}
	return ins, del
}

func shared(d *ygo.Doc, root, typ string) attribution.Shared {
	switch typ {
	case "text":
		return ygo.NewText(d, root)
	case "array":
		return ygo.NewArray(d, root)
	case "map":
		return ygo.NewMap(d, root)
	case "xmlFragment":
		return ygo.NewXmlFragment(d, root)
	}
	panic(typ)
}

func sameJSON(t *testing.T, got any, want json.RawMessage) (bool, string, string) {
	t.Helper()
	g, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var gv, wv any
	if err := json.Unmarshal(g, &gv); err != nil {
		t.Fatalf("%v: %s", err, g)
	}
	if err := json.Unmarshal(want, &wv); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(gv, wv), string(g), string(want)
}

// TestRender_Fixtures: getContent with TwosetAttributionManager and with
// noAttributionsManager, plain, retaining inserts or deletes, and deep,
// of documents with garbage collection on and off.
func TestRender_Fixtures(t *testing.T) {
	for _, c := range loadRenderCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			ins, del := stampedMaps(t, c.Updates)
			docs := map[bool]*ygo.Doc{false: applied(t, c.Updates, false), true: applied(t, c.Updates, true)}
			for i, r := range c.Renders {
				d := docs[r.GC]
				am := attribution.NoAttributions()
				switch r.Am {
				case "twoset":
					am = attribution.Twoset(ins, del)
				case "twosetInsertsOnly":
					am = attribution.Twoset(ins, attribution.NewIdMap())
				}
				flag := func(k string) bool { v, _ := r.Opts[k].(bool); return v }
				opts := attribution.Options{RetainInserts: flag("retainInserts"), RetainDeletes: flag("retainDeletes"), Deep: flag("deep")}
				switch r.Opts["itemsToRender"] {
				case "last":
					lastU := c.Updates[len(c.Updates)-1]
					b, _ := hex.DecodeString(lastU.Hex)
					read := attribution.UpdateIdRanges
					if lastU.V2 {
						read = attribution.UpdateIdRangesV2
					}
					ids, err := read(b)
					if err != nil {
						t.Fatal(err)
					}
					opts.ItemsToRender = attribution.MergeIdSets(ids.Inserts, ids.Deletes)
				case "deleteSet":
					opts.ItemsToRender = attribution.DeleteSet(d)
				}
				got, err := attribution.Render(d, shared(d, r.Root, r.Type), am, opts)
				if err != nil {
					t.Fatalf("render %d: %v", i, err)
				}
				if ok, g, w := sameJSON(t, got, r.JSON); !ok {
					t.Errorf("render %d (gc %v, %s, %v):\n go  %s\n yjs %s", i, r.GC, r.Am, r.Opts, g, w)
				}
			}
		})
	}
}

// TestDiffDocsToDelta_Fixtures: diffDocsToDelta between the document after
// the first k updates and the one after all of them.
func TestDiffDocsToDelta_Fixtures(t *testing.T) {
	for _, c := range loadRenderCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			for _, df := range c.Diffs {
				prev := applied(t, c.Updates[:df.PrevCount], false)
				next := applied(t, c.Updates, df.NextGC)
				got, err := attribution.DiffDocsToDelta(prev, next, nil)
				if err != nil {
					t.Fatalf("diff after %d (next gc %v): %v", df.PrevCount, df.NextGC, err)
				}
				if df.Err != "" {
					checkDivergent(t, fmt.Sprintf("%s|diff|%d|%v", c.Name, df.PrevCount, df.NextGC), got)
					continue
				}
				if ok, g, w := sameJSON(t, got, df.JSON); !ok {
					t.Errorf("diff after %d (next gc %v):\n go  %s\n yjs %s", df.PrevCount, df.NextGC, g, w)
				}
			}
		})
	}
}

// TestRender_SnapshotFixtures: the full document (garbage collection off)
// rendered with createAttributionManagerFromSnapshots(s1, s2) and (s1),
// s1 the snapshot after k updates, s2 after all.
func TestRender_SnapshotFixtures(t *testing.T) {
	for _, c := range loadRenderCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			full := applied(t, c.Updates, false)
			s2 := ygo.CreateSnapshot(full)
			for i, sn := range c.Snapshots {
				s1 := ygo.CreateSnapshot(applied(t, c.Updates[:sn.PrevCount], false))
				next := s2
				if !sn.Both {
					next = s1
				}
				got, err := attribution.Render(full, shared(full, sn.Root, sn.Type), attribution.SnapshotDiff(s1, next), attribution.Options{})
				if err != nil {
					t.Fatalf("snapshot %d: %v", i, err)
				}
				if sn.Err != "" {
					checkDivergent(t, fmt.Sprintf("%s|snapshot|%d", c.Name, i), got)
					continue
				}
				if ok, g, w := sameJSON(t, got, sn.JSON); !ok {
					t.Errorf("snapshot %d (after %d, both %v):\n go  %s\n yjs %s", i, sn.PrevCount, sn.Both, g, w)
				}
			}
		})
	}
}

var _ = fmt.Sprint
