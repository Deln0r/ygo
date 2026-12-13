// Command gen writes the tapes of the cross-implementation benchmark: the
// crdt-benchmarks workloads B1-B4 as the Go benchmarks in ../../ build them
// (same seeds, same order of random draws, same client IDs, the same
// exchanges between documents), as steps both players replay.
//
// usage: gen OUTDIR [TRACE]
//
// TRACE is testdata/b4-trace.json (testdata/gen/fetch-b4-trace.mjs); without
// it the B4 tapes are not written.
package main

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"unicode/utf16"

	"github.com/Deln0r/ygo/benchmarks/cross/tape"
)

// The scales of ../../helpers.go.
const (
	n  = 6000
	n2 = n / 2
	n3 = 489
)

type builder struct {
	t tape.Tape
}

// sizes are the batch sizes of a tape: replays, encodings, parses (see
// tape.Tape.KApply). From the Go benchmarks' times in BENCHMARKS.md, for a
// batch of about 10 ms or more.
type sizes struct{ apply, encode, parse int }

func newTape(id, title string, k sizes, roots ...tape.Root) *builder {
	return &builder{t: tape.Tape{Schema: tape.Schema, ID: id, Title: title,
		KApply: k.apply, KEncode: k.encode, KParse: k.parse, Roots: roots}}
}

func text(name string) tape.Root  { return tape.Root{Name: name, Kind: "text"} }
func array(name string) tape.Root { return tape.Root{Name: name, Kind: "array"} }
func mapr(name string) tape.Root  { return tape.Root{Name: name, Kind: "map"} }

func (b *builder) doc(client uint64) int {
	b.t.Clients = append(b.t.Clients, client)
	d := len(b.t.Clients) - 1
	b.step(tape.Step{T: "new", D: d})
	return d
}

func (b *builder) step(s tape.Step)  { b.t.Steps = append(b.t.Steps, s) }
func (b *builder) begin(d int)       { b.step(tape.Step{T: "begin", D: d}) }
func (b *builder) commit(d int)      { b.step(tape.Step{T: "commit", D: d}) }
func (b *builder) sync(from, to int) { b.step(tape.Step{T: "sync", From: from, To: to}) }
func (b *builder) ins(d int, r string, i uint64, s string) {
	b.step(tape.Step{T: "ti", D: d, R: r, I: i, S: s})
}
func (b *builder) del(d int, r string, i, n uint64) {
	b.step(tape.Step{T: "td", D: d, R: r, I: i, N: n})
}
func (b *builder) ains(d int, r string, i uint64, vals ...any) {
	b.step(tape.Step{T: "ai", D: d, R: r, I: i, V: raw(vals)})
}
func (b *builder) push(d int, r string, vals ...any) {
	b.step(tape.Step{T: "ap", D: d, R: r, V: raw(vals)})
}
func (b *builder) set(d int, r, k string, v any) {
	b.step(tape.Step{T: "ms", D: d, R: r, K: k, V: raw(v)})
}

func raw(v any) json.RawMessage {
	out, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return out
}

// randString and randWord are ../../helpers.go's.
func randString(seed int64, n int) string {
	r := rand.New(rand.NewSource(seed))
	buf := make([]byte, n)
	for i := range buf {
		buf[i] = byte('a' + r.Intn(26))
	}
	return string(buf)
}

func randWord(r *rand.Rand) string {
	n := 4 + r.Intn(7)
	buf := make([]byte, n)
	for i := range buf {
		buf[i] = byte('a' + r.Intn(26))
	}
	return string(buf)
}

// The text mutations of B1 and B2, on document d, inside its transaction.
// Lengths are counted here: every workload of B1-B3 writes ASCII, one
// UTF-16 unit per byte.

func appendChars(b *builder, d, count int) {
	for j := 0; j < count; j++ {
		b.ins(d, "doc", uint64(j), "a")
	}
}

func prependChars(b *builder, d, count int, ch string) {
	for j := 0; j < count; j++ {
		b.ins(d, "doc", 0, ch)
	}
}

// randomChars is B1.4 and B2.2: idx = r.Intn(j), j > 0.
func randomChars(b *builder, d, count int, seed int64, ch string) {
	r := rand.New(rand.NewSource(seed))
	for j := 0; j < count; j++ {
		idx := uint64(0)
		if j > 0 {
			idx = uint64(r.Intn(j))
		}
		b.ins(d, "doc", idx, ch)
	}
}

// randomWords is B1.5 and B2.3.
func randomWords(b *builder, d, count int, seed int64) {
	r := rand.New(rand.NewSource(seed))
	length := uint64(0)
	for j := 0; j < count; j++ {
		w := randWord(r) + " "
		idx := uint64(0)
		if length > 0 {
			idx = uint64(r.Int63n(int64(length)))
		}
		b.ins(d, "doc", idx, w)
		length += uint64(len(w))
	}
}

// insertDelete is B1.7 and B2.4.
func insertDelete(b *builder, d, count int, seed int64, ch string) {
	r := rand.New(rand.NewSource(seed))
	length := uint64(0)
	for j := 0; j < count; j++ {
		if r.Intn(10) < 3 && length > 0 {
			delLen := uint64(1 + r.Intn(3))
			if delLen > length {
				delLen = length
			}
			idx := uint64(r.Int63n(int64(length - delLen + 1)))
			b.del(d, "doc", idx, delLen)
			length -= delLen
		} else {
			idx := uint64(0)
			if length > 0 {
				idx = uint64(r.Int63n(int64(length)))
			}
			b.ins(d, "doc", idx, ch)
			length++
		}
	}
}

// single is one document, client 1, one transaction.
func single(id, title string, k sizes, root tape.Root, body func(b *builder, d int)) *tape.Tape {
	b := newTape(id, title, k, root)
	d := b.doc(1)
	b.begin(d)
	body(b, d)
	b.commit(d)
	b.t.Check, b.t.Result = []int{d}, d
	return &b.t
}

// twoPeers is ../../b2_test.go's buildTwoPeerMerged: A (client 1) and B
// (client 2) edit in a transaction each, then B's full state goes to A and
// the merged A's full state goes to B. Both peers are checked.
func twoPeers(id, title string, k sizes, mutA, mutB func(b *builder, d int)) *tape.Tape {
	b := newTape(id, title, k, text("doc"))
	a := b.doc(1)
	p := b.doc(2)
	b.begin(a)
	mutA(b, a)
	b.commit(a)
	b.begin(p)
	mutB(b, p)
	b.commit(p)
	b.sync(p, a)
	b.sync(a, p)
	b.t.Check, b.t.Result = []int{a, p}, a
	return &b.t
}

// manyClientsMap is ../../b3_test.go's buildManyClientsMap.
func manyClientsMap(id, title string, k sizes, value func(i int) any) *tape.Tape {
	b := newTape(id, title, k, mapr("m"))
	m := b.doc(1)
	for i := 0; i < n3; i++ {
		c := b.doc(uint64(1000 + i))
		b.begin(c)
		b.set(c, "m", "k"+strconv.Itoa(i), value(i))
		b.commit(c)
		b.sync(c, m)
	}
	b.t.Check, b.t.Result = []int{m}, m
	return &b.t
}

func b34() *tape.Tape {
	b := newTape("B3.4", "489 clients insert into a shared Array", sizes{1, 300, 35}, array("a"))
	r := rand.New(rand.NewSource(34))
	m := b.doc(1)
	for i := 0; i < n3; i++ {
		c := b.doc(uint64(1000 + i))
		if i > 0 {
			b.sync(m, c)
		}
		length := uint64(i) // the merger's elements, one per client so far
		idx := uint64(0)
		if length > 0 {
			idx = uint64(r.Int63n(int64(length)))
		}
		b.begin(c)
		b.ains(c, "a", idx, "x")
		b.commit(c)
		b.sync(c, m)
	}
	b.t.Check, b.t.Result = []int{m}, m
	return &b.t
}

// unicodeOffsets is a check-only tape (not timed): inserts and deletes
// around characters outside ASCII and outside the BMP, at UTF-16 indexes,
// so a player that counts another unit (bytes, code points) fails the
// check. The crdt-benchmarks workloads are ASCII. The expected text is
// computed here on UTF-16 units.
func unicodeOffsets() *tape.Tape {
	b := newTape("U.1", "Unicode offsets (check only)", sizes{1, 1, 1}, text("doc"))
	d := b.doc(7)
	var units []uint16
	ins := func(i int, s string) {
		b.ins(d, "doc", uint64(i), s)
		units = append(units[:i], append(utf16.Encode([]rune(s)), units[i:]...)...)
	}
	del := func(i, n int) {
		b.del(d, "doc", uint64(i), uint64(n))
		units = append(units[:i], units[i+n:]...)
	}
	b.begin(d)
	ins(0, "héllo wörld")
	ins(6, "👋🏽 ")
	ins(0, "∑ ")
	del(8, 2) // the 👋, a surrogate pair
	ins(len(utf16.Encode([]rune("∑ héllo "))), "𝄞")
	del(2, 1) // the h
	ins(3, "ß")
	b.commit(d)
	b.begin(d)
	del(0, 2)
	ins(1, "日本")
	b.commit(d)
	b.t.Check, b.t.Result = []int{d}, d
	b.t.Expect = map[string]any{"doc": string(utf16.Decode(units))}
	return &b.t
}

type trace struct {
	Edits     [][3]any `json:"edits"`
	FinalText string   `json:"finalText"`
}

// b4 is ../../b4_test.go's BenchmarkB4_RealWorldTrace (client 1, all edits
// in one transaction) or, perEdit, the closer-to-use form of BENCHMARKS.md:
// a transaction per edit, a random 32-bit client ID (drawn once here), and
// the emitted updates counted.
func b4(tr *trace, perEdit bool) *tape.Tape {
	id, title, client := "B4", "Real-world editing trace, one transaction", uint64(1)
	if perEdit {
		r := rand.New(rand.NewSource(4))
		id, title, client = "B4x", "Real-world editing trace, a transaction per edit", uint64(r.Uint32()|1)
	}
	k := sizes{1, 20, 3}
	if perEdit {
		k = sizes{1, 10, 2}
	}
	b := newTape(id, title, k, text("text"))
	d := b.doc(client)
	if !perEdit {
		b.begin(d)
	}
	for _, e := range tr.Edits {
		pos, _ := e[0].(float64)
		delLen, _ := e[1].(float64)
		ins, _ := e[2].(string)
		if perEdit {
			b.begin(d)
		}
		if delLen > 0 {
			b.del(d, "text", uint64(pos), uint64(delLen))
		}
		if ins != "" {
			b.ins(d, "text", uint64(pos), ins)
		}
		if perEdit {
			b.commit(d)
		}
	}
	if !perEdit {
		b.commit(d)
	}
	b.t.Check, b.t.Result, b.t.Observe = []int{d}, d, perEdit
	b.t.Expect = map[string]any{"text": tr.FinalText}
	return &b.t
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: gen OUTDIR [TRACE]")
		os.Exit(2)
	}
	out := os.Args[1]
	nums := func(count int) []any {
		v := make([]any, count)
		for i := range v {
			v[i] = i
		}
		return v
	}
	tapes := []*tape.Tape{
		single("B1.1", "Append N chars", sizes{2, 2000, 1000}, text("doc"), func(b *builder, d int) { appendChars(b, d, n) }),
		single("B1.2", "Insert an N-char string", sizes{1000, 10000, 1000}, text("doc"), func(b *builder, d int) {
			b.ins(d, "doc", 0, randString(12, n))
		}),
		single("B1.3", "Prepend N chars", sizes{20, 100, 10}, text("doc"), func(b *builder, d int) { prependChars(b, d, n, "a") }),
		single("B1.4", "Insert N chars at random positions", sizes{3, 80, 4}, text("doc"), func(b *builder, d int) { randomChars(b, d, n, 14, "a") }),
		single("B1.5", "Insert N words at random positions", sizes{1, 30, 3}, text("doc"), func(b *builder, d int) { randomWords(b, d, n, 15) }),
		single("B1.6", "Insert N chars, then delete all", sizes{3, 10000, 2000}, text("doc"), func(b *builder, d int) {
			appendChars(b, d, n)
			b.del(d, "doc", 0, n)
		}),
		single("B1.7", "Insert and delete at random", sizes{3, 80, 5}, text("doc"), func(b *builder, d int) { insertDelete(b, d, n, 17, "a") }),
		single("B1.8", "Append N numbers", sizes{4, 300, 100}, array("doc"), func(b *builder, d int) {
			for j := 0; j < n; j++ {
				b.push(d, "doc", j)
			}
		}),
		single("B1.9", "Insert an array of N numbers", sizes{250, 300, 150}, array("doc"), func(b *builder, d int) {
			b.ains(d, "doc", 0, nums(n)...)
		}),
		single("B1.10", "Prepend N numbers", sizes{12, 70, 10}, array("doc"), func(b *builder, d int) {
			for j := 0; j < n; j++ {
				b.ains(d, "doc", 0, j)
			}
		}),
		single("B1.11", "Insert N numbers at random positions", sizes{3, 70, 4}, array("doc"), func(b *builder, d int) {
			r := rand.New(rand.NewSource(111))
			for j := 0; j < n; j++ {
				idx := uint64(0)
				if j > 0 {
					idx = uint64(r.Intn(j))
				}
				b.ains(d, "doc", idx, j)
			}
		}),
		twoPeers("B2.1", "Concurrently insert at index 0", sizes{1, 50, 10},
			func(b *builder, d int) { prependChars(b, d, n2, "a") },
			func(b *builder, d int) { prependChars(b, d, n2, "b") }),
		twoPeers("B2.2", "Concurrently insert at random positions", sizes{1, 50, 4},
			func(b *builder, d int) { randomChars(b, d, n2, 221, "a") },
			func(b *builder, d int) { randomChars(b, d, n2, 222, "b") }),
		twoPeers("B2.3", "Concurrently insert words at random positions", sizes{1, 30, 3},
			func(b *builder, d int) { randomWords(b, d, n2, 231) },
			func(b *builder, d int) { randomWords(b, d, n2, 232) }),
		twoPeers("B2.4", "Concurrently insert and delete", sizes{2, 80, 6},
			func(b *builder, d int) { insertDelete(b, d, n2, 241, "a") },
			func(b *builder, d int) { insertDelete(b, d, n2, 242, "b") }),
		manyClientsMap("B3.1", "489 clients set a number in a shared Map", sizes{2, 300, 30}, func(i int) any { return i }),
		manyClientsMap("B3.2", "489 clients set an object in a shared Map", sizes{2, 300, 20}, func(int) any { return map[string]any{"a": 1, "b": "x"} }),
		manyClientsMap("B3.3", "489 clients set a string in a shared Map", sizes{2, 300, 30}, func(i int) any { return "val-" + strconv.Itoa(i) }),
		b34(),
		unicodeOffsets(),
	}
	if len(os.Args) > 2 {
		raw, err := os.ReadFile(os.Args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, "gen:", err)
			os.Exit(1)
		}
		var tr trace
		if err := json.Unmarshal(raw, &tr); err != nil {
			fmt.Fprintln(os.Stderr, "gen: trace:", err)
			os.Exit(1)
		}
		tapes = append(tapes, b4(&tr, false), b4(&tr, true))
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "gen:", err)
		os.Exit(1)
	}
	for _, t := range tapes {
		b, err := json.Marshal(t)
		if err != nil {
			panic(err)
		}
		if err := os.WriteFile(filepath.Join(out, t.ID+".json"), b, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "gen:", err)
			os.Exit(1)
		}
		fmt.Println(t.ID)
	}
}
