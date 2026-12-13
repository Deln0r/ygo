// Command player is the ygo player of the cross-implementation benchmark;
// ../yrs is the yrs one. Both take the same arguments and write the same
// files.
//
//	player run TAPE        time the tape; one JSON line on stdout
//	player check TAPE OUT  replay once, untimed; write OUT/ygo.check.json
//	                       (the checked documents in canonical form), the
//	                       result document as OUT/ygo.v1 and OUT/ygo.v2 and,
//	                       when the tape observes, the updates it emitted as
//	                       OUT/ygo.updates (each: 4-byte little-endian length,
//	                       bytes)
//	player apply TAPE OUT FROM
//	                       apply another engine's FROM.v1, FROM.v2 and
//	                       FROM.updates to fresh documents; write the
//	                       canonical results to OUT/ygo-from-<base>.json
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/benchmarks/cross/tape"
)

type replica struct {
	doc   *ygo.Doc
	roots map[string]any
	txn   *ygo.TransactionMut
}

// counter adds up the updates a document emits; capture keeps them too.
type counter struct {
	events, bytes int
	capture       bool
	updates       [][]byte
}

func openRoots(d *ygo.Doc, roots []tape.Root) map[string]any {
	m := make(map[string]any, len(roots))
	for _, r := range roots {
		switch r.Kind {
		case "text":
			m[r.Name] = ygo.NewText(d, r.Name)
		case "array":
			m[r.Name] = ygo.NewArray(d, r.Name)
		case "map":
			m[r.Name] = ygo.NewMap(d, r.Name)
		default:
			panic("unknown root kind " + r.Kind)
		}
	}
	return m
}

// value turns a tape JSON value (decoded with UseNumber) into what ygo
// stores: integers as int64, as the Go benchmarks write them.
func value(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = value(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = value(e)
		}
		return out
	default:
		return v
	}
}

func decode(raw json.RawMessage) any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		panic(err)
	}
	return value(v)
}

// prepared holds the steps' decoded values, so the timed replay does not
// parse JSON.
type prepared struct {
	t    *tape.Tape
	vals []any
}

func prepare(t *tape.Tape) *prepared {
	p := &prepared{t: t, vals: make([]any, len(t.Steps))}
	for i, s := range t.Steps {
		if len(s.V) > 0 {
			p.vals[i] = decode(s.V)
		}
	}
	return p
}

// replay runs the tape from empty documents and returns them.
func replay(p *prepared, c *counter) ([]*replica, error) {
	t := p.t
	docs := make([]*replica, len(t.Clients))
	for i, s := range t.Steps {
		var r *replica
		if s.T != "sync" && s.T != "new" {
			r = docs[s.D]
		}
		switch s.T {
		case "new":
			d := ygo.NewDocWithOptions(ygo.Options{ClientID: t.Clients[s.D]})
			r := &replica{doc: d, roots: openRoots(d, t.Roots)}
			if c != nil && t.Observe && s.D == t.Result {
				d.OnUpdate(func(u []byte, _ any) {
					c.events++
					c.bytes += len(u)
					if c.capture {
						c.updates = append(c.updates, append([]byte(nil), u...))
					}
				})
			}
			docs[s.D] = r
		case "begin":
			r.txn = r.doc.WriteTxn()
		case "commit":
			r.txn.Commit()
			r.txn = nil
		case "ti":
			if err := r.roots[s.R].(*ygo.Text).Insert(r.txn, s.I, s.S); err != nil {
				return nil, fmt.Errorf("step %d: %w", i, err)
			}
		case "td":
			if err := r.roots[s.R].(*ygo.Text).Delete(r.txn, s.I, s.N); err != nil {
				return nil, fmt.Errorf("step %d: %w", i, err)
			}
		case "ai":
			r.roots[s.R].(*ygo.Array).InsertRange(r.txn, s.I, p.vals[i].([]any))
		case "ap":
			r.roots[s.R].(*ygo.Array).Push(r.txn, p.vals[i].([]any)...)
		case "ms":
			r.roots[s.R].(*ygo.Map).Set(r.txn, s.K, p.vals[i])
		case "sync":
			if err := ygo.ApplyUpdate(docs[s.To].doc, ygo.EncodeStateAsUpdate(docs[s.From].doc)); err != nil {
				return nil, fmt.Errorf("step %d: %w", i, err)
			}
		default:
			return nil, fmt.Errorf("step %d: unknown step %q", i, s.T)
		}
	}
	return docs, nil
}

// canonical is d's state as tape.Canonical describes it, the roots opened
// typed.
func canonical(d *ygo.Doc, roots []tape.Root) tape.Canonical {
	c := tape.Canonical{Content: map[string]any{}, SV: map[string]uint64{}, DS: map[string][][2]uint64{}}
	for name, h := range openRoots(d, roots) {
		switch x := h.(type) {
		case *ygo.Text:
			c.Content[name] = x.String()
		case *ygo.Array:
			c.Content[name] = x.ToSlice()
		case *ygo.Map:
			m := map[string]any{}
			x.Range(func(k string, v any) bool { m[k] = v; return true })
			c.Content[name] = m
		}
	}
	snap := ygo.CreateSnapshot(d)
	for client, clock := range snap.SV {
		c.SV[strconv.FormatUint(client, 10)] = clock
	}
	for _, client := range snap.DS.ClientsInOrder() {
		var rs [][2]uint64
		for _, r := range snap.DS.ClientRanges(client) {
			rs = append(rs, [2]uint64{r.Start, r.Start + r.Length})
		}
		if rs = tape.Intervals(rs); len(rs) > 0 {
			c.DS[strconv.FormatUint(client, 10)] = rs
		}
	}
	return c
}

func writeJSON(path string, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

type result struct {
	Impl        string  `json:"impl"`
	Version     string  `json:"version"`
	ID          string  `json:"id"`
	Tape        string  `json:"tape"`
	KApply      int     `json:"k_apply"`
	KEncode     int     `json:"k_encode"`
	KParse      int     `json:"k_parse"`
	ApplyNs     float64 `json:"apply_ns"`
	EncodeV1Ns  float64 `json:"encode_v1_ns"`
	EncodeV2Ns  float64 `json:"encode_v2_ns"`
	ParseV1Ns   float64 `json:"parse_v1_ns"`
	ParseV2Ns   float64 `json:"parse_v2_ns"`
	V1Bytes     int     `json:"v1_bytes"`
	V2Bytes     int     `json:"v2_bytes"`
	UpdateCount int     `json:"update_events"`
	UpdateBytes int     `json:"update_bytes"`
}

// settle collects what earlier batches left, outside every timed batch:
// the yrs player drops it there too, so neither engine's later batch pays
// for an earlier one's garbage. What a batch allocates itself stays its
// cost (Go's GC during the batch, yrs's allocator).
func settle() { runtime.GC() }

// batchSizes overrides the tape's batch sizes with YGO_CROSS_K
// ("apply,encode,parse"), which run.py sets after calibrating both engines.
func batchSizes(t *tape.Tape) error {
	v := os.Getenv("YGO_CROSS_K")
	if v == "" {
		return nil
	}
	var a, e, p int
	if n, err := fmt.Sscanf(v, "%d,%d,%d", &a, &e, &p); err != nil || n != 3 || a < 1 || e < 1 || p < 1 {
		return fmt.Errorf("YGO_CROSS_K=%q: want apply,encode,parse", v)
	}
	t.KApply, t.KEncode, t.KParse = a, e, p
	return nil
}

func run(path string) error {
	t, sum, err := tape.Load(path)
	if err != nil {
		return err
	}
	if err := batchSizes(t); err != nil {
		return err
	}
	p := prepare(t)
	res := result{Impl: "ygo", Version: ygo.Version, ID: t.ID, Tape: sum,
		KApply: t.KApply, KEncode: t.KEncode, KParse: t.KParse}
	// Warm-up: one replay, encoding and parse of each kind, unmeasured.
	warm, err := replay(p, &counter{})
	if err != nil {
		return err
	}
	_ = ygo.ApplyUpdate(ygo.NewDoc(), ygo.EncodeStateAsUpdate(warm[t.Result].doc))
	_ = ygo.ApplyUpdateV2(ygo.NewDoc(), ygo.EncodeStateAsUpdateV2(warm[t.Result].doc))
	warm = nil
	settle()

	// apply: KApply replays, every replica kept until the batch ends.
	batches := make([][]*replica, t.KApply)
	counters := make([]counter, t.KApply)
	start := time.Now()
	for i := range batches {
		docs, err := replay(p, &counters[i])
		if err != nil {
			return err
		}
		batches[i] = docs
	}
	res.ApplyNs = float64(time.Since(start).Nanoseconds()) / float64(t.KApply)
	res.UpdateCount, res.UpdateBytes = counters[0].events, counters[0].bytes
	results := make([]*ygo.Doc, t.KApply)
	for i, docs := range batches {
		results[i] = docs[t.Result].doc
	}
	batches = nil
	settle()

	// encode: KEncode encodings cycling through the replayed documents:
	// mostly repeated encodings of a document (neither engine caches a
	// full-state encoding), reported as such.
	enc := func(f func(*ygo.Doc) []byte) (float64, []byte) {
		out := make([][]byte, t.KEncode)
		start := time.Now()
		for i := range out {
			out[i] = f(results[i%len(results)])
		}
		ns := float64(time.Since(start).Nanoseconds()) / float64(t.KEncode)
		first := out[0]
		out = nil
		settle()
		return ns, first
	}
	var v1, v2 []byte
	res.EncodeV1Ns, v1 = enc(ygo.EncodeStateAsUpdate)
	res.EncodeV2Ns, v2 = enc(ygo.EncodeStateAsUpdateV2)
	res.V1Bytes, res.V2Bytes = len(v1), len(v2)
	results = nil
	settle()

	// parse: KParse fresh documents, each applying the bytes.
	parse := func(f func(*ygo.Doc, []byte) error, b []byte) (float64, error) {
		docs := make([]*ygo.Doc, t.KParse)
		start := time.Now()
		for i := range docs {
			docs[i] = ygo.NewDoc()
			if err := f(docs[i], b); err != nil {
				return 0, err
			}
		}
		ns := float64(time.Since(start).Nanoseconds()) / float64(t.KParse)
		docs = nil
		settle()
		return ns, nil
	}
	if res.ParseV1Ns, err = parse(ygo.ApplyUpdate, v1); err != nil {
		return err
	}
	if res.ParseV2Ns, err = parse(ygo.ApplyUpdateV2, v2); err != nil {
		return err
	}
	out, _ := json.Marshal(res)
	fmt.Println(string(out))
	return nil
}

func check(path, out string) error {
	t, sum, err := tape.Load(path)
	if err != nil {
		return err
	}
	c := &counter{capture: true}
	docs, err := replay(prepare(t), c)
	if err != nil {
		return err
	}
	checked := map[string]tape.Canonical{}
	for _, i := range t.Check {
		checked[strconv.Itoa(i)] = canonical(docs[i].doc, t.Roots)
	}
	d := docs[t.Result].doc
	v1 := ygo.EncodeStateAsUpdate(d)
	if err := os.WriteFile(filepath.Join(out, "ygo.v1"), v1, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "ygo.v2"), ygo.EncodeStateAsUpdateV2(d), 0o644); err != nil {
		return err
	}
	if t.Observe {
		var buf bytes.Buffer
		for _, u := range c.updates {
			_ = binary.Write(&buf, binary.LittleEndian, uint32(len(u)))
			buf.Write(u)
		}
		if err := os.WriteFile(filepath.Join(out, "ygo.updates"), buf.Bytes(), 0o644); err != nil {
			return err
		}
	}
	h := sha256.Sum256(v1)
	return writeJSON(filepath.Join(out, "ygo.check.json"), map[string]any{
		"impl": "ygo", "tape": sum, "docs": checked, "result": strconv.Itoa(t.Result),
		"v1_sha256": hex.EncodeToString(h[:]), "update_events": c.events, "update_bytes": c.bytes,
	})
}

func apply(path, out, from string) error {
	t, _, err := tape.Load(path)
	if err != nil {
		return err
	}
	res := map[string]any{}
	for _, f := range []struct {
		name string
		fn   func(*ygo.Doc, []byte) error
	}{{"v1", ygo.ApplyUpdate}, {"v2", ygo.ApplyUpdateV2}} {
		b, err := os.ReadFile(from + "." + f.name)
		if err != nil {
			return err
		}
		d := ygo.NewDoc()
		if err := f.fn(d, b); err != nil {
			return fmt.Errorf("%s.%s: %w", from, f.name, err)
		}
		res[f.name] = canonical(d, t.Roots)
	}
	if b, err := os.ReadFile(from + ".updates"); err == nil {
		d := ygo.NewDoc()
		events, total := 0, 0
		for len(b) > 0 {
			if len(b) < 4 {
				return errors.New("truncated updates file")
			}
			n := int(binary.LittleEndian.Uint32(b))
			if len(b) < 4+n {
				return errors.New("truncated updates file")
			}
			if err := ygo.ApplyUpdate(d, b[4:4+n]); err != nil {
				return fmt.Errorf("update %d: %w", events, err)
			}
			events++
			total += n
			b = b[4+n:]
		}
		res["updates"] = canonical(d, t.Roots)
		res["update_events"], res["update_bytes"] = events, total
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeJSON(filepath.Join(out, "ygo-from-"+filepath.Base(from)+".json"), res)
}

func main() {
	var err error
	switch {
	case len(os.Args) == 3 && os.Args[1] == "run":
		err = run(os.Args[2])
	case len(os.Args) == 4 && os.Args[1] == "check":
		err = check(os.Args[2], os.Args[3])
	case len(os.Args) == 5 && os.Args[1] == "apply":
		err = apply(os.Args[2], os.Args[3], os.Args[4])
	default:
		err = errors.New("usage: player run TAPE | check TAPE OUT | apply TAPE OUT FROM")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "player (ygo):", err)
		os.Exit(1)
	}
}
