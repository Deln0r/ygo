package attribution_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/attribution"
)

func docWith(t *testing.T, client uint64) *ygo.Doc {
	t.Helper()
	return ygo.NewDocWithOptions(ygo.Options{ClientID: client})
}

func insert(t *testing.T, d *ygo.Doc, index uint64, s string) []byte {
	t.Helper()
	var update []byte
	unsub := d.OnUpdate(func(u []byte, _ any) { update = append([]byte(nil), u...) })
	defer unsub()
	text := ygo.NewText(d, "t")
	txn := d.WriteTxn()
	text.Insert(txn, index, s)
	txn.Commit()
	return update
}

func remove(t *testing.T, d *ygo.Doc, index, n uint64) []byte {
	t.Helper()
	var update []byte
	unsub := d.OnUpdate(func(u []byte, _ any) { update = append([]byte(nil), u...) })
	defer unsub()
	text := ygo.NewText(d, "t")
	txn := d.WriteTxn()
	text.Delete(txn, index, n)
	txn.Commit()
	return update
}

func names(attrs []*attribution.Attribute) string {
	var out []string
	for _, a := range attrs {
		out = append(out, a.Name+"="+a.Value.(string))
	}
	return strings.Join(out, ",")
}

// TestStamp_FirstReceivedFrom: a record stamped from each change keeps
// the first sender of each item. A client that reconnects with others'
// items, or an update sent twice, stamps nothing new; deletes are stamped
// with whoever sent them first.
func TestStamp_FirstReceivedFrom(t *testing.T) {
	alice, bob := docWith(t, 1), docWith(t, 2)
	ua := attribution.MustAttribute("insert", "alice")
	ub := attribution.MustAttribute("insert", "bob")
	da := attribution.MustAttribute("delete", "alice")
	db := attribution.MustAttribute("delete", "bob")
	var seen attribution.ContentMap
	stamp := func(update []byte, ins, del *attribution.Attribute) attribution.ContentMap {
		t.Helper()
		s, err := attribution.Stamp(seen, update, []*attribution.Attribute{ins}, []*attribution.Attribute{del})
		if err != nil {
			t.Fatal(err)
		}
		seen = attribution.MergeContentMaps(seen, s)
		return s
	}

	u1 := insert(t, alice, 0, "abc")
	stamp(u1, ua, da)
	// Bob syncs with alice, types, and sends his whole state on reconnect.
	if err := ygo.ApplyUpdate(bob, ygo.EncodeStateAsUpdate(alice)); err != nil {
		t.Fatal(err)
	}
	insert(t, bob, 3, "xy")
	s := stamp(ygo.EncodeStateAsUpdate(bob), ub, db)
	if got := s.Inserts.Clients(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("bob's reconnect stamped clients %v, want only his own (2)", got)
	}
	if again := stamp(u1, ub, db); !again.Inserts.IsEmpty() || !again.Deletes.IsEmpty() {
		t.Fatal("an update sent again stamped something")
	}
	// Bob deletes one of alice's characters; the delete is bob's.
	stamp(remove(t, bob, 1, 1), ub, db)
	for _, c := range []struct {
		m           *attribution.IdMap
		client, clk uint64
		want        string
	}{
		{seen.Inserts, 1, 0, "insert=alice"},
		{seen.Inserts, 1, 2, "insert=alice"},
		{seen.Inserts, 2, 0, "insert=bob"},
		{seen.Deletes, 1, 1, "delete=bob"},
	} {
		got := c.m.Slice(c.client, c.clk, 1)
		if len(got) != 1 || names(got[0].Attrs) != c.want {
			t.Errorf("(%d, %d): %+v, want %s", c.client, c.clk, got, c.want)
		}
	}
	if seen.Deletes.Has(1, 0) || seen.Deletes.Has(2, 0) {
		t.Error("a delete stamped for an item nobody deleted")
	}

	// The record survives its encoding, attribute for attribute.
	back, err := attribution.DecodeContentMap(attribution.EncodeContentMap(seen))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(attribution.EncodeContentMap(back), attribution.EncodeContentMap(seen)) {
		t.Fatal("a decoded record writes other bytes")
	}
}

// TestContentMap_Encoding: a ContentMap is its two IdMaps one after the
// other, each with its own attribute table; ContentIds likewise with V2
// IdSets; nil halves are empty.
func TestContentMap_Encoding(t *testing.T) {
	a := attribution.MustAttribute("insert", "alice")
	ins := attribution.NewIdMap()
	ins.Add(1, 0, 3, []*attribution.Attribute{a})
	del := attribution.NewIdMap()
	del.Add(1, 1, 1, []*attribution.Attribute{a})
	m := attribution.ContentMap{Inserts: ins, Deletes: del}
	want := append(attribution.EncodeIdMap(ins), attribution.EncodeIdMap(del)...)
	if got := attribution.EncodeContentMap(m); !bytes.Equal(got, want) {
		t.Fatalf("%x, want %x", got, want)
	}
	empty := attribution.EncodeContentMap(attribution.ContentMap{})
	if !bytes.Equal(empty, []byte{0, 0}) {
		t.Fatalf("empty map %x", empty)
	}
	ids := attribution.ContentIdsOf(m)
	b, err := attribution.EncodeContentIds(ids)
	if err != nil {
		t.Fatal(err)
	}
	i2, _ := ids.Inserts.EncodeV2()
	d2, _ := ids.Deletes.EncodeV2()
	if !bytes.Equal(b, append(i2, d2...)) {
		t.Fatalf("ContentIds %x", b)
	}
	back, err := attribution.DecodeContentIds(b)
	if err != nil || !back.Inserts.Equal(ids.Inserts) || !back.Deletes.Equal(ids.Deletes) {
		t.Fatalf("ContentIds round trip: %v", err)
	}
	if _, err := attribution.DecodeContentMap(want[:len(want)-1]); err == nil {
		t.Fatal("a truncated second half decoded")
	}
}

// TestAttribute_Values: the Any domain is checked, strings are fixed,
// numbers are JavaScript's (3.0 is 3, a float32 is the double it holds,
// -0 is not 0).
func TestAttribute_Values(t *testing.T) {
	if _, err := attribution.NewAttribute("x", struct{}{}); err == nil {
		t.Error("a struct value accepted")
	}
	if _, err := attribution.NewAttribute("x", []any{map[string]any{"k": uint8(1)}}); err == nil {
		t.Error("a nested uint8 accepted")
	}
	deep := any(nil)
	for i := 0; i < 10001; i++ {
		deep = []any{deep}
	}
	if _, err := attribution.NewAttribute("x", deep); err == nil {
		t.Error("a value nested past MaxNesting accepted")
	}
	if a := attribution.MustAttribute("a\xffb", "c\xffd"); a.Name != "a�b" || a.Value != "c�d" {
		t.Errorf("not fixed: %q %q", a.Name, a.Value)
	}
	fp := func(v any) [16]byte { return attribution.MustAttribute("n", v).Fingerprint() }
	if fp(3.0) != fp(3) || fp(int64(3)) != fp(int32(3)) || fp(float32(0.5)) != fp(0.5) || fp(float32(3)) != fp(3) {
		t.Error("equal JavaScript numbers fingerprint apart")
	}
	if fp(math.Copysign(0, -1)) == fp(0) || fp(3.5) == fp(3) || fp("3") == fp(3) {
		t.Error("different values fingerprint alike")
	}
	if fp(map[string]any{"b": 1, "a": 2.0}) != fp(map[string]any{"a": 2, "b": 1.0}) {
		t.Error("a Go map's fingerprint depends on more than its content")
	}
}

// TestDecode_Bounds: counts larger than the bytes left, clocks that would
// wrap, and attribute references out of order are errors, not
// allocations or panics.
func TestDecode_Bounds(t *testing.T) {
	for name, b := range map[string][]byte{
		"client count":   {0xff, 0xff, 0xff, 0xff, 0x0f},
		"range count":    {1, 1, 0xff, 0xff, 0x7f},
		"attr count":     {1, 1, 1, 0, 0, 0xff, 0x7f},
		"clock overflow": {1, 1, 2, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01, 0, 0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01, 0, 0},
		"attr ahead":     {1, 1, 1, 0, 0, 1, 1},
		"bad utf-8 name": {1, 1, 1, 0, 0, 1, 0, 0, 1, 0xff, 0x7e},
	} {
		if _, err := attribution.DecodeIdMap(b); !errors.Is(err, attribution.ErrMalformed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := attribution.DecodeIdSetV1([]byte{0xff, 0xff, 0x03}); !errors.Is(err, attribution.ErrMalformed) {
		t.Errorf("IdSet client count: %v", err)
	}
	if _, err := attribution.UpdateIdRanges([]byte{1, 0xff, 0xff, 0x7f}); err == nil {
		t.Error("a malformed update read")
	}
}

// TestIdSet_ZeroValue: an IdSet and an IdMap are usable as zero values.
func TestIdSet_ZeroValue(t *testing.T) {
	var s attribution.IdSet
	s.Add(1, 0, 2)
	if !s.Has(1, 1) {
		t.Error("zero IdSet lost an add")
	}
	var m attribution.IdMap
	m.Add(1, 0, 2, []*attribution.Attribute{attribution.MustAttribute("a", 1)})
	if !m.Has(1, 1) || len(m.Attributes()) != 1 {
		t.Error("zero IdMap lost an add")
	}
}

// TestDecode_SafeIntegers: as ygo's update decoder, the decoders take
// clocks, lengths and range ends up to 2^53 and clients up to 2^53-1, and
// refuse more rather than wrap or round; an update at that edge stamps a
// record that reads back.
func TestDecode_SafeIntegers(t *testing.T) {
	v1 := func(c, clock, length uint64) []byte {
		s := attribution.NewIdSet()
		s.Add(c, clock, length)
		return s.EncodeV1()
	}
	const space = 1 << 53
	for name, b := range map[string][]byte{
		"a range ending at 2^53": v1(1, space-1, 1),
		"client 2^53-1":          v1(space-1, 0, 1),
	} {
		if _, err := attribution.DecodeIdSetV1(b); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, b := range map[string][]byte{
		"clock 2^64-1":       {1, 1, 1, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01, 1},
		"end past 2^53":      v1(1, space-1, 2),
		"clock past 2^53":    v1(1, space+1, 1),
		"client 2^53":        v1(space, 0, 1),
		"V2 end past 2^53":   {1, 1, 1, 0xfe, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x0f, 2},
		"client past 2^53-1": {1, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x10, 0},
	} {
		dec := attribution.DecodeIdSetV1
		if strings.HasPrefix(name, "V2") {
			dec = attribution.DecodeIdSetV2
		}
		if _, err := dec(b); !errors.Is(err, attribution.ErrMalformed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	m := attribution.NewIdMap()
	m.Add(1, space-1, 1, nil)
	if _, err := attribution.DecodeIdMap(attribution.EncodeIdMap(m)); err != nil {
		t.Errorf("an IdMap range ending at 2^53: %v", err)
	}
	m.Add(1, space, 1, nil)
	if _, err := attribution.DecodeIdMap(attribution.EncodeIdMap(m)); !errors.Is(err, attribution.ErrMalformed) {
		t.Errorf("an IdMap range past 2^53: %v", err)
	}

	// An update deleting [2^53-1, 2^53), which ygo's decoder and yjs read:
	// its IDs and its stamp are written and read back.
	edge, _ := hex.DecodeString("00010101ffffffffffffff0f01")
	ids, err := attribution.UpdateIdRanges(edge)
	if err != nil || !ids.Deletes.Has(1, space-1) {
		t.Fatalf("edge update: %v", err)
	}
	b, err := attribution.EncodeContentIds(ids)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := attribution.DecodeContentIds(b); err != nil {
		t.Errorf("edge ContentIds read back: %v", err)
	}
	stamp, err := attribution.Stamp(attribution.ContentMap{}, edge, nil, []*attribution.Attribute{attribution.MustAttribute("delete", "x")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := attribution.DecodeContentMap(attribution.EncodeContentMap(stamp)); err != nil {
		t.Errorf("edge stamp read back: %v", err)
	}
	// A client past 2^53-1, which ygo's update decoder reads exactly, is
	// refused before anything is stamped.
	big, _ := hex.DecodeString("0001808080808080801001000001")
	if _, err := attribution.UpdateIdRanges(big); !errors.Is(err, attribution.ErrMalformed) {
		t.Errorf("an update with client 2^53: %v", err)
	}
}

// TestAttribute_DeepAndPersisted: a value is refused where its strings
// could not be fixed, and reads the same after it is encoded and decoded
// (a float32 is the double JavaScript holds, an integer past 31 bits the
// double it rounds to).
func TestAttribute_DeepAndPersisted(t *testing.T) {
	deep := func(n int) any {
		v := any("\xff")
		for i := 0; i < n; i++ {
			v = []any{v}
		}
		return v
	}
	if _, err := attribution.NewAttribute("x", deep(1001)); err == nil {
		t.Error("a string below 1000 levels accepted unfixed")
	}
	a, err := attribution.NewAttribute("x", deep(999))
	if err != nil {
		t.Fatal(err)
	}
	m := attribution.NewIdMap()
	m.Add(1, 0, 1, []*attribution.Attribute{a})
	if _, err := attribution.DecodeIdMap(attribution.EncodeIdMap(m)); err != nil {
		t.Fatalf("a deep value written as its decoder refuses: %v", err)
	}
	for _, v := range []any{float32(0.1), int64(1<<53 + 1), 3.0, int32(-7), int32(math.MinInt32), int(math.MinInt32), map[string]any{"n": float32(2.5), "m": []any{int64(1 << 40), int32(math.MinInt32)}}} {
		built := attribution.MustAttribute("v", v)
		m := attribution.NewIdMap()
		m.Add(1, 0, 1, []*attribution.Attribute{built})
		back, err := attribution.DecodeIdMap(attribution.EncodeIdMap(m))
		if err != nil {
			t.Fatal(err)
		}
		read := back.Ranges(1)[0].Attrs[0]
		bj, _ := json.Marshal(attribution.Attribution([]*attribution.Attribute{built}, false))
		rj, _ := json.Marshal(attribution.Attribution([]*attribution.Attribute{read}, false))
		if string(bj) != string(rj) || !reflect.DeepEqual(built.Value, read.Value) {
			t.Errorf("%T %v: built %s %#v, read back %s %#v", v, v, bj, built.Value, rj, read.Value)
		}
	}
}
