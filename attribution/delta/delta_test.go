package delta

import (
	"encoding/json"
	"math"
	"testing"
)

func js(t *testing.T, d *Delta) string {
	t.Helper()
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestBuilder: lib0's merging, done(), and toJSON's shape.
func TestBuilder(t *testing.T) {
	d := New(nil)
	if s := js(t, d); s != `{"type":"delta"}` {
		t.Fatalf("empty %s", s)
	}
	bold := map[string]any{"bold": true}
	d.InsertText("a", bold, nil)
	d.InsertText("b", map[string]any{"bold": true}, nil) // equal format: merged
	d.InsertValues([]any{1}, nil, nil)
	d.InsertValues([]any{2}, nil, nil) // array inserts merge too
	d.DeleteChildren(1)
	d.DeleteChildren(2) // deletes always merge
	d.RetainChildren(1, nil, map[string]any{"insert": []any{"x"}})
	d.RetainChildren(3, nil, nil) // kept: not trailing
	name := "p"
	sub := New(&name)
	sub.SetAttr("u", undefinedForTest{}, nil, nil, false)
	sub.SetAttr("v", 1, nil, undefinedForTest{}, true)
	sub.Done()
	d.ModifyChild(sub, nil, nil)
	d.ModifyChild(sub, nil, nil) // modifies never merge
	d.Done()
	want := `{"type":"delta","children":[{"type":"insert","insert":"ab","format":{"bold":true}},{"type":"insert","insert":[1,2]},{"delete":3},{"type":"retain","retain":1,"attribution":{"insert":["x"]}},{"type":"retain","retain":3},{"type":"modify","value":{"type":"delta","name":"p","attrs":{"u":{"type":"insert"},"v":{"type":"insert","value":1}}}},{"type":"modify","value":{"type":"delta","name":"p","attrs":{"u":{"type":"insert"},"v":{"type":"insert","value":1}}}}]}`
	if s := js(t, d); s != want {
		t.Fatalf("\n got  %s\n want %s", s, want)
	}
}

type undefinedForTest struct{}

func init() {
	prev := isUndefined
	SetUndefined(func(v any) bool { _, ok := v.(undefinedForTest); return ok || prev(v) })
}

// TestDoneIsFinal: a done delta cannot be changed (lib0 throws), and the
// trailing retains Done dropped stay dropped.
func TestDoneIsFinal(t *testing.T) {
	d := New(nil)
	d.InsertText("a", nil, nil)
	d.RetainChildren(2, nil, nil)
	d.Done()
	defer func() {
		if recover() == nil {
			t.Fatal("a done delta took a retain")
		}
		if s := js(t, d); s != `{"type":"delta","children":[{"type":"insert","insert":"a"}]}` {
			t.Fatalf("after the refused change: %s", s)
		}
	}()
	d.RetainChildren(1, nil, nil)
}

// TestNaNFormatMerges: the same format object holding NaN equals itself,
// as lib0's identity check makes it, so the inserts merge.
func TestNaNFormatMerges(t *testing.T) {
	f := map[string]any{"x": math.NaN()}
	d := New(nil)
	d.UsedAttributes = f
	d.InsertText("a", nil, nil)
	d.InsertText("b", nil, nil)
	if len(d.Children) != 1 || d.Children[0].Text != "ab" {
		t.Fatalf("children %+v", d.Children)
	}
	if Equal(map[string]any{"x": math.NaN()}, map[string]any{"x": math.NaN()}) {
		t.Fatal("two NaN-holding maps compared equal")
	}
}
