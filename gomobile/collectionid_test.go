package gomobile_test

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Deln0r/ygo/gomobile"
)

// CollectionIDJSON gives a subdocument's collection ID as a peer wrote it,
// of any type; CollectionID reads one that is not a string as "".
func TestCollectionIDJSON(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "testdata", "subdoc-event-fixtures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Scenarios []struct {
			Name    string
			Updates []struct{ V1 string }
		}
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	d := gomobile.NewDoc()
	for _, sc := range f.Scenarios {
		if sc.Name != "decoded-shouldload-and-collectionid" {
			continue
		}
		for _, u := range sc.Updates {
			b, _ := hex.DecodeString(u.V1)
			if err := d.ApplyUpdate(b); err != nil {
				t.Fatal(err)
			}
		}
	}
	m := d.Map("m")
	for _, c := range []struct {
		key, json, str string
		has            bool
	}{
		{"a", `"col"`, "col", true},
		{"b", `null`, "", false},
		{"g", `42`, "", true},
		{"i", `{"x":[1,"y"]}`, "", true},
		{"j", `[1,"z"]`, "", true},
	} {
		sub := m.GetSubdoc(c.key)
		if sub == nil {
			t.Fatalf("no subdocument under %q", c.key)
		}
		if got := string(sub.CollectionIDJSON()); got != c.json {
			t.Errorf("%s: CollectionIDJSON = %s, want %s", c.key, got, c.json)
		}
		if sub.CollectionID() != c.str || sub.HasCollectionID() != c.has {
			t.Errorf("%s: CollectionID %q / %v, want %q / %v", c.key, sub.CollectionID(), sub.HasCollectionID(), c.str, c.has)
		}
	}
}
