package gomobile

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Deln0r/ygo"
)

// TestSetValue_UnsupportedValueIsAnError: the core's refusal of a value
// (a panic wrapping ygo.ErrUnsupportedValue) reaches the app as an error;
// any other panic is not swallowed.
func TestSetValue_UnsupportedValueIsAnError(t *testing.T) {
	err := setValue(func() { panic(fmt.Errorf("ygo: Map.Set: %w", ygo.ErrUnsupportedValue)) })
	if !errors.Is(err, ygo.ErrUnsupportedValue) {
		t.Errorf("setValue = %v, want an error wrapping ErrUnsupportedValue", err)
	}
	defer func() {
		if recover() == nil {
			t.Error("an unrelated panic was swallowed")
		}
	}()
	_ = setValue(func() { panic("something else") })
}

// An undefined embed (V1 cannot carry one) keeps its place as
// {"insert":null} in both text listeners' deltas, as a null embed and an
// embedded shared type do; an undefined attribute is left out.
func TestTextDelta_UndefinedEmbedKeepsItsPlace(t *testing.T) {
	ops := []ygo.DeltaOp{
		{Insert: "a"},
		{Embed: ygo.Undefined{}},
		{Embed: nil},
		{Embed: &ygo.Map{}},
		{Embed: map[string]any{"x": ygo.Undefined{}, "y": 1}},
		{Insert: "b", Attributes: ygo.Attrs{"bold": true, "gone": ygo.Undefined{}}},
	}
	const want = `[{"insert":"a"},{"insert":null},{"insert":null},{"insert":null},{"insert":{"y":1}},{"attributes":{"bold":true},"insert":"b"}]`
	if got := string(marshalTextDelta(ops)); got != want {
		t.Errorf("shallow delta\n got %s\nwant %s", got, want)
	}
	if got := deepEventsJSON([]any{&ygo.TextEvent{Delta: ops}}); !strings.Contains(string(got), `"delta":`+want) {
		t.Errorf("deep event %s, want the delta %s", got, want)
	}
}
