package attribution_test

import (
	"slices"
	"testing"

	"github.com/Deln0r/ygo/attribution"
)

func set(ranges ...[3]uint64) *attribution.IdSet {
	s := attribution.NewIdSet()
	for _, r := range ranges {
		s.Add(r[0], r[1], r[2])
	}
	return s
}

func ranges(s *attribution.IdSet, client uint64) []attribution.Range { return s.Ranges(client) }

// TestContentPairs: the pair operations apply the IdSet and IdMap ones to
// each half, inserts with inserts and deletes with deletes.
func TestContentPairs(t *testing.T) {
	alice := attribution.MustAttribute("insert", "alice")
	bob := attribution.MustAttribute("insert", "bob")
	gone := attribution.MustAttribute("delete", "carol")

	a := attribution.ContentIds{Inserts: set([3]uint64{1, 0, 4}), Deletes: set([3]uint64{1, 1, 1})}
	b := attribution.ContentIds{Inserts: set([3]uint64{1, 4, 2}, [3]uint64{2, 0, 1}), Deletes: set([3]uint64{2, 0, 1})}
	m := attribution.MergeContentIds(a, b)
	if got := ranges(m.Inserts, 1); !slices.Equal(got, []attribution.Range{{Clock: 0, Len: 6}}) {
		t.Errorf("merged inserts of client 1: %v", got)
	}
	if !m.Deletes.Has(1, 1) || !m.Deletes.Has(2, 0) || m.Deletes.Has(1, 0) {
		t.Error("merged deletes")
	}

	cm := attribution.ContentMapFromContentIds(m, []*attribution.Attribute{alice}, []*attribution.Attribute{gone})
	diff := attribution.DiffContentMap(cm, b)
	if diff.Inserts.Has(1, 4) || !diff.Inserts.Has(1, 3) || diff.Inserts.Has(2, 0) || diff.Deletes.Has(2, 0) || !diff.Deletes.Has(1, 1) {
		t.Error("diff removed the wrong IDs")
	}

	other := attribution.ContentMap{Inserts: attribution.IdMapFromIdSet(set([3]uint64{1, 2, 2}), []*attribution.Attribute{bob}), Deletes: attribution.NewIdMap()}
	isect := attribution.IntersectContentMaps(cm, other)
	if got := isect.Inserts.Ranges(1); len(got) != 1 || got[0].Clock != 2 || got[0].Len != 2 || !slices.Equal(got[0].Attrs, []*attribution.Attribute{alice, bob}) {
		t.Errorf("intersected inserts %+v", got)
	}
	if !isect.Deletes.IsEmpty() {
		t.Error("intersected deletes with an empty half")
	}

	byAlice := func(attrs []*attribution.Attribute) bool { return slices.Contains(attrs, alice) }
	keepAll := func([]*attribution.Attribute) bool { return true }
	mixed := attribution.MergeContentMaps(cm, other)
	f := attribution.FilterContentMap(mixed, func(attrs []*attribution.Attribute) bool {
		return len(attrs) == 1 && attrs[0].Value == "bob"
	}, keepAll)
	if f.Inserts.Has(1, 0) || f.Inserts.Has(1, 2) || !f.Deletes.Has(1, 1) {
		t.Errorf("filter kept the wrong inserts: %+v", f.Inserts.Ranges(1))
	}
	fa := attribution.FilterIdMap(cm.Inserts, byAlice)
	if !fa.Has(1, 0) || len(fa.Attributes()) != 1 || fa.Attributes()[0] != alice {
		t.Error("FilterIdMap of alice's ranges")
	}

	ids := attribution.ContentIdsOf(cm)
	if !ids.Inserts.Equal(m.Inserts) || !ids.Deletes.Equal(m.Deletes) {
		t.Error("ContentIdsOf does not give back the IDs")
	}
}

// TestNilAndEmpty: reads of nil sets and maps give nothing rather than
// panicking, and the pair operations take zero ContentIds and ContentMaps.
func TestNilAndEmpty(t *testing.T) {
	var s *attribution.IdSet
	var m *attribution.IdMap
	if !s.IsEmpty() || s.Has(1, 0) || s.Ranges(1) != nil || s.Clients() != nil || !m.IsEmpty() || m.Has(1, 0) || m.Ranges(1) != nil || m.Clients() != nil || m.Attributes() != nil {
		t.Error("nil set or map reads something")
	}
	if got := m.Slice(1, 2, 3); len(got) != 1 || got[0].Attrs != nil || got[0].Len != 3 {
		t.Errorf("nil map slice %+v", got)
	}
	z := attribution.MergeContentMaps(attribution.ContentMap{}, attribution.ContentMap{})
	if !z.Inserts.IsEmpty() || !attribution.DiffContentMap(z, attribution.ContentIds{}).Inserts.IsEmpty() || !attribution.IntersectContentMaps(z, attribution.ContentMap{}).Deletes.IsEmpty() {
		t.Error("operations on zero values")
	}
	if b, err := attribution.EncodeContentIds(attribution.ContentIds{}); err != nil || len(b) != 2 {
		t.Errorf("empty ContentIds %x %v", b, err)
	}
}
