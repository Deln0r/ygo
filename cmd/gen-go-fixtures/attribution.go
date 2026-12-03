package main

import (
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"slices"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/attribution"
	"github.com/Deln0r/ygo/internal/encoding"
)

// The reverse direction for package attribution: maps, sets and records
// ygo builds and encodes, for testdata/gen/validate-go-attribution.mjs to
// decode with yjs 14.0.0-16 and compare.

type attrValue struct {
	Name  string `json:"name"`
	Value string `json:"value"` // the value as lib0 Any, hex
}

type attrRange struct {
	Client uint64      `json:"client"`
	Clock  uint64      `json:"clock"`
	Len    uint64      `json:"len"`
	Attrs  []attrValue `json:"attrs"`
}

type attributionCase struct {
	Name string `json:"name"`
	Kind string `json:"kind"` // "map", "setV1", "setV2", "contentMap", "contentIds"
	Hex  string `json:"hex"`
	// Ranges of a map or a set (each half of a content map or ids in
	// order, Half 0 then 1).
	Ranges [][]attrRange `json:"ranges"`
}

func mapRanges(m *attribution.IdMap) []attrRange {
	var out []attrRange
	clients := m.Clients()
	slices.Sort(clients)
	for _, c := range clients {
		for _, r := range m.Ranges(c) {
			ar := attrRange{Client: c, Clock: r.Clock, Len: r.Len, Attrs: []attrValue{}}
			for _, a := range r.Attrs {
				ar.Attrs = append(ar.Attrs, attrValue{a.Name, hex.EncodeToString(encoding.EncodeAnyJS(nil, a.Value, nil))})
			}
			out = append(out, ar)
		}
	}
	return out
}

func setRanges(s *attribution.IdSet) []attrRange {
	var out []attrRange
	clients := s.Clients()
	slices.Sort(clients)
	for _, c := range clients {
		for _, r := range s.Ranges(c) {
			out = append(out, attrRange{Client: c, Clock: r.Clock, Len: r.Len, Attrs: []attrValue{}})
		}
	}
	return out
}

func attributionCases() []attributionCase {
	at := attribution.MustAttribute
	var cases []attributionCase
	addMap := func(name string, m *attribution.IdMap) {
		cases = append(cases, attributionCase{name, "map", hex.EncodeToString(attribution.EncodeIdMap(m)), [][]attrRange{mapRanges(m)}})
	}

	values := attribution.NewIdMap()
	values.Add(1, 0, 1, []*attribution.Attribute{
		at("s", "ü€😀"), at("i", 7), at("f", 2.5), at("f32", float32(0.1)), at("whole", 3.0), at("big", int64(1<<40)),
		at("huge", int64(1<<53+1)), at("negzero", math.Copysign(0, -1)), at("b", true), at("nil", nil),
	})
	values.Add(1, 1, 1, []*attribution.Attribute{
		at("bytes", []byte{0, 0xff}), at("arr", []any{1, "a", []any{2.5}}), at("obj", map[string]any{"b": 1, "a": []any{true}, "10": "ten", "2": "two"}),
		at("undef", ygo.Undefined{}), at("bigint", ygo.BigInt(-5)), at("", ""), at("_hidden", "x"),
	})
	addMap("attribute values of every kind, built in Go", values)

	alice, bob := at("insert", "alice"), at("insert", "bob")
	over := attribution.NewIdMap()
	over.Add(1<<40, 5, 10, []*attribution.Attribute{alice})
	over.Add(1<<40, 0, 8, []*attribution.Attribute{bob, alice})
	over.Add(1<<40, 7, 1, []*attribution.Attribute{at("insert", "alice")})
	over.Add(3, 0, 2, nil)
	over.Add(3, 2, 2, []*attribution.Attribute{})
	addMap("overlapping ranges split and joined, an equal attribute built twice", over)

	x := attribution.NewIdMap()
	x.Add(1, 0, 3, []*attribution.Attribute{at("insert", "carol"), at("insertedAt", int64(1700000000000))})
	y := attribution.NewIdMap()
	y.Add(1, 3, 3, []*attribution.Attribute{at("insert", "carol"), at("insertedAt", 1700000000000.0)})
	addMap("merged maps with equal facts from each", attribution.MergeIdMaps(x, y))
	addMap("an intersection that doubles the lists", attribution.IntersectIdMaps(x, x))

	// A record stamped from two documents' changes.
	a := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
	b := ygo.NewDocWithOptions(ygo.Options{ClientID: 2})
	var last []byte
	a.OnUpdate(func(u []byte, _ any) { last = append([]byte(nil), u...) })
	ta := ygo.NewText(a, "t")
	txn := a.WriteTxn()
	must(ta.Insert(txn, 0, "hello"))
	txn.Commit()
	var record attribution.ContentMap
	stamp := func(update []byte, who string) {
		s, err := attribution.Stamp(record, update, []*attribution.Attribute{at("insert", who)}, []*attribution.Attribute{at("delete", who)})
		must(err)
		record = attribution.MergeContentMaps(record, s)
	}
	stamp(last, "alice")
	must(ygo.ApplyUpdate(b, ygo.EncodeStateAsUpdate(a)))
	tb := ygo.NewText(b, "t")
	txn = b.WriteTxn()
	must(tb.Insert(txn, 5, "!"))
	must(tb.Delete(txn, 0, 2))
	txn.Commit()
	stamp(ygo.EncodeStateAsUpdate(b), "bob")
	cases = append(cases, attributionCase{"a record stamped from two documents", "contentMap", hex.EncodeToString(attribution.EncodeContentMap(record)), [][]attrRange{mapRanges(record.Inserts), mapRanges(record.Deletes)}})

	set := attribution.NewIdSet()
	for _, r := range [][3]uint64{{1, 0, 3}, {1, 10, 2}, {1 << 40, 1 << 33, 5}, {7, 4, 1}, {7, 5, 3}, {2, 0, 1}} {
		set.Add(r[0], r[1], r[2])
	}
	cases = append(cases, attributionCase{"an IdSet of several clients", "setV1", hex.EncodeToString(set.EncodeV1()), [][]attrRange{setRanges(set)}})
	v2, err := set.EncodeV2()
	must(err)
	cases = append(cases, attributionCase{"an IdSet of several clients", "setV2", hex.EncodeToString(v2), [][]attrRange{setRanges(set)}})
	ids := attribution.ContentIdsOf(record)
	ci, err := attribution.EncodeContentIds(ids)
	must(err)
	cases = append(cases, attributionCase{"the IDs of the record", "contentIds", hex.EncodeToString(ci), [][]attrRange{setRanges(ids.Inserts), setRanges(ids.Deletes)}})
	return cases
}

func writeAttributionFixture(path string) (int, error) {
	cases := attributionCases()
	data, err := json.MarshalIndent(map[string]any{"generator": "ygo package attribution", "cases": cases}, "", "  ")
	if err != nil {
		return 0, err
	}
	return len(cases), os.WriteFile(path, append(data, '\n'), 0o644)
}
