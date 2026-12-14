package types

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/doc"
)

// TestCheckValuesScalars keeps checkValues' scalar switch in step with
// anyval: every kind it lets through without anyval.CheckWritable must pass
// that check, and every kind it lets through without anyval.NeedsFix must
// need no fix (a string only when it is valid UTF-8).
func TestCheckValuesScalars(t *testing.T) {
	scalars := []any{nil, true, int(-1), int32(-1), int64(1 << 40), float32(0.5), float64(-0.5), block.Undefined{}, block.BigInt(-7), "ok", []byte{1, 2}, []byte{}}
	for _, v := range scalars {
		if err := anyval.CheckWritable(v); err != nil {
			t.Errorf("%T %v: CheckWritable = %v", v, v, err)
		}
		if anyval.NeedsFix(v) {
			t.Errorf("%T %v: NeedsFix", v, v)
		}
	}
	bad := "a\xffb"
	if !anyval.NeedsFix(bad) {
		t.Fatalf("NeedsFix(%q) = false", bad)
	}
	cases := []struct {
		values []any
		want   valuesShape
	}{
		{[]any{1, "x", nil}, valuesShape{}},
		{[]any{1, []byte{1}}, valuesShape{bytes: true}},
		{[]any{1, bad}, valuesShape{fix: true}},
		{[]any{[]any{1, bad}}, valuesShape{fix: true}},
		{[]any{map[string]any{"k\xff": 1}}, valuesShape{fix: true}},
		{[]any{[]byte{}, map[string]any{"a": []any{"b\xff"}}}, valuesShape{bytes: true, fix: true}},
	}
	for _, c := range cases {
		if got := checkValues("test", c.values); got != c.want {
			t.Errorf("checkValues(%#v) = %+v, want %+v", c.values, got, c.want)
		}
	}
}

// TestCheckValuesNamesFirstUnwritable: the panic names the first value
// that fails, in order, and comes before the document changes.
func TestCheckValuesNamesFirstUnwritable(t *testing.T) {
	type a struct{}
	type b struct{}
	d := doc.NewDoc()
	arr := NewArray(d.Branch("x"))
	txn := d.WriteTxn()
	err := func() (err error) {
		defer func() { err, _ = recover().(error) }()
		arr.InsertRange(txn, 0, []any{1, "s", []byte{1}, []any{2, a{}}, b{}})
		return nil
	}()
	txn.Commit()
	if !errors.Is(err, anyval.ErrUnsupported) || !strings.Contains(err.Error(), fmt.Sprintf("%T", a{})) {
		t.Fatalf("err = %v, want ErrUnsupported naming %T", err, a{})
	}
	if arr.Len() != 0 {
		t.Fatalf("Len = %d after a refused insert, want 0", arr.Len())
	}
}

// TestInsertRangeAllocations: one InsertRange of plain numbers allocates
// a fixed number of objects, not one per value (anyval.firstUnwritable
// once moved its parameter to the heap on every call).
func TestInsertRangeAllocations(t *testing.T) {
	vals := make([]any, 1000)
	for i := range vals {
		vals[i] = int64(i + 1000)
	}
	allocs := testing.AllocsPerRun(20, func() {
		d := doc.NewDoc()
		arr := NewArray(d.Branch("x"))
		txn := d.WriteTxn()
		arr.InsertRange(txn, 0, vals)
		txn.Commit()
	})
	if allocs > 100 {
		t.Fatalf("InsertRange of %d numbers: %.0f allocations, want a fixed number (under 100)", len(vals), allocs)
	}
	// Inside a container every value goes through anyval.CheckWritable.
	nested := []any{vals, map[string]any{"v": vals}}
	allocs = testing.AllocsPerRun(20, func() {
		d := doc.NewDoc()
		arr := NewArray(d.Branch("x"))
		m := NewMap(d.Branch("m"))
		txn := d.WriteTxn()
		arr.InsertRange(txn, 0, nested)
		m.Set(txn, "k", vals)
		txn.Commit()
	})
	if allocs > 150 {
		t.Fatalf("containers of %d numbers: %.0f allocations, want a fixed number (under 150)", len(vals), allocs)
	}
}

// TestCheckValuesValidatesBeforeNormalizing: two keys that become equal
// once made valid UTF-8 keep only one value, so normalizing first could
// drop the unsupported one; the check runs on the caller's value first.
func TestCheckValuesValidatesBeforeNormalizing(t *testing.T) {
	d := doc.NewDoc()
	arr := NewArray(d.Branch("x"))
	txn := d.WriteTxn()
	err := func() (err error) {
		defer func() { err, _ = recover().(error) }()
		arr.Push(txn, "a", map[string]any{"\xfe": []string{}, "\xff": 0})
		return nil
	}()
	txn.Commit()
	if !errors.Is(err, anyval.ErrUnsupported) || !strings.Contains(err.Error(), "[]string") {
		t.Fatalf("err = %v, want ErrUnsupported naming []string", err)
	}
	if arr.Len() != 0 {
		t.Fatalf("Len = %d after a refused push, want 0", arr.Len())
	}
}
