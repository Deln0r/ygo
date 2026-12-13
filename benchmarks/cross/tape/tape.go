// Package tape is the operation file both players of the cross-
// implementation benchmark replay (BENCHMARKS.md, "Same-machine comparison
// with yrs"): the ygo player in ../player and the yrs player in ../yrs read
// the same steps, so both engines do the same work.
package tape

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
)

// Schema is the tape format's version; a player refuses another.
const Schema = 2

// Root is a shared type every document of the tape opens, typed, before
// it reads or writes: text, array or map.
type Root struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// Step is one step of a tape. T says which:
//
//	new     create document D (client Clients[D]) and open the roots
//	begin   open a write transaction on document D
//	commit  commit document D's transaction
//	ti      insert string S at index I of text R on document D
//	td      delete N units from index I of text R
//	ai      insert the values V (a JSON array) at index I of array R
//	ap      push the values V at the end of array R
//	ms      set key K of map R to the JSON value V
//	sync    apply the full state of document From (V1, empty state
//	        vector) to document To
//
// Indexes and lengths count UTF-16 code units, as yjs does.
type Step struct {
	T    string          `json:"t"`
	D    int             `json:"d,omitempty"`
	R    string          `json:"r,omitempty"`
	I    uint64          `json:"i,omitempty"`
	N    uint64          `json:"n,omitempty"`
	S    string          `json:"s,omitempty"`
	K    string          `json:"k,omitempty"`
	V    json.RawMessage `json:"v,omitempty"`
	From int             `json:"from,omitempty"`
	To   int             `json:"to,omitempty"`
}

// Tape is one workload.
type Tape struct {
	Schema int    `json:"schema"`
	ID     string `json:"id"`
	Title  string `json:"title"`
	// KApply, KEncode and KParse are how many replays, encodings and
	// parses one timed batch covers (the batch is timed as a whole and
	// reports the mean), chosen so a batch takes about 10 ms or more on
	// the machine the table was made on; the same for both engines.
	// Encodings cycle through the KApply replayed documents (neither
	// engine caches a full-state encoding).
	KApply  int      `json:"k_apply"`
	KEncode int      `json:"k_encode"`
	KParse  int      `json:"k_parse"`
	Roots   []Root   `json:"roots"`
	Clients []uint64 `json:"clients"`
	// Check lists the documents validated at the end, which must all hold
	// the same state (B2's two peers after their exchanges); Result is the
	// one
	// the encode and parse spans use.
	Check  []int `json:"check"`
	Result int   `json:"result"`
	// Observe counts the updates document Result emits (count and bytes
	// in the timed pass; captured in the check pass).
	Observe bool `json:"observe"`
	// Expect, when set, is the content the checked documents must hold,
	// per root (B4: the trace's final text).
	Expect map[string]any `json:"expect,omitempty"`
	Steps  []Step         `json:"steps"`
}

// Load reads a tape and returns it with the SHA-256 of its bytes.
func Load(path string) (*Tape, string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	var t Tape
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, "", fmt.Errorf("%s: %w", path, err)
	}
	if t.Schema != Schema {
		return nil, "", fmt.Errorf("%s: schema %d, this player reads %d", path, t.Schema, Schema)
	}
	if t.KApply < 1 || t.KEncode < 1 || t.KParse < 1 || len(t.Clients) == 0 || t.Result < 0 || t.Result >= len(t.Clients) {
		return nil, "", fmt.Errorf("%s: malformed header", path)
	}
	sum := sha256.Sum256(b)
	return &t, hex.EncodeToString(sum[:]), nil
}

// Canonical is a document's state in a form both engines produce alike:
// the content of each declared root (text as a string, array as a list,
// map as an object; objects compare with their keys in any order), the
// state vector, and the delete set as half-open [start, end) intervals per
// client, sorted and merged. Client IDs are decimal strings (JSON object
// keys).
type Canonical struct {
	Content map[string]any         `json:"content"`
	SV      map[string]uint64      `json:"sv"`
	DS      map[string][][2]uint64 `json:"ds"`
}

// Intervals sorts and merges half-open intervals, dropping empty ones.
func Intervals(in [][2]uint64) [][2]uint64 {
	var xs [][2]uint64
	for _, r := range in {
		if r[1] > r[0] {
			xs = append(xs, r)
		}
	}
	sort.Slice(xs, func(i, j int) bool { return xs[i][0] < xs[j][0] })
	var out [][2]uint64
	for _, r := range xs {
		if n := len(out); n > 0 && r[0] <= out[n-1][1] {
			if r[1] > out[n-1][1] {
				out[n-1][1] = r[1]
			}
			continue
		}
		out = append(out, r)
	}
	return out
}
