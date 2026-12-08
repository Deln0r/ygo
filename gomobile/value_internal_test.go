package gomobile

import (
	"errors"
	"fmt"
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
