package attribution

import (
	"strings"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/encoding"
	"github.com/Deln0r/ygo/internal/store"
)

// UpdateIdRanges is yjs 14's readUpdateIdRanges: the IDs a V1 update
// inserts and deletes, read without a document. Every struct but a Skip
// counts as inserted, GC structs included; the deletes are the update's
// delete set, a client's later section replacing an earlier one.
func UpdateIdRanges(update []byte) (ContentIds, error) { return updateIdRanges(update, false) }

// UpdateIdRangesV2 is UpdateIdRanges for a V2 update (readUpdateIdRangesV2).
func UpdateIdRangesV2(update []byte) (ContentIds, error) { return updateIdRanges(update, true) }

// A client past 2^53-1, which ygo's update decoder reads exactly, is
// refused here: the sets could be written but not read back (yjs rounds
// such a client). Clocks are already within 2^53.
func updateIdRanges(update []byte, v2 bool) (ContentIds, error) {
	ins, del := NewIdSet(), NewIdSet()
	var bad error
	err := encoding.UpdateIdRangesBytes(update, v2, encoding.V2StructFloor,
		func(c, clock, length uint64) {
			if err := client(c); err != nil && bad == nil {
				bad = err
			}
			ins.Add(c, clock, length)
		},
		func(c uint64, ranges []encoding.Range) {
			if err := client(c); err != nil && bad == nil {
				bad = err
			}
			rs := make([]Range, len(ranges))
			for i, r := range ranges {
				rs[i] = Range{r.Start, r.Length}
			}
			del.set(c, &idRanges{ids: rs})
		})
	if err == nil {
		err = bad
	}
	if err != nil {
		return ContentIds{}, err
	}
	return ContentIds{ins, del}, nil
}

// InsertSet is yjs 14's createInsertSetFromStructStore: the IDs of d's
// structs, deleted items and GC structs left out when filterDeleted is
// set.
func InsertSet(d *ygo.Doc, filterDeleted bool) *IdSet {
	return fromStore(d, func(cell store.BlockCell) bool { return !filterDeleted || !cell.IsDeleted() })
}

// DeleteSet is yjs 14's createDeleteSetFromStructStore: the IDs of d's
// deleted items and GC structs.
func DeleteSet(d *ygo.Doc) *IdSet {
	return fromStore(d, store.BlockCell.IsDeleted)
}

// fromStore takes each client's runs of consecutive structs that keep
// says to take, in the order the store met the clients.
func fromStore(d *ygo.Doc, keep func(store.BlockCell) bool) *IdSet {
	txn := d.ReadTxn()
	defer txn.Close()
	bs := txn.Store()
	s := NewIdSet()
	for _, c := range bs.ClientOrder() {
		l := bs.GetClient(c)
		if l == nil {
			continue
		}
		var ids []Range
		for i := 0; i < l.Len(); i++ {
			cell, _ := l.Get(i)
			if !keep(cell) {
				continue
			}
			clock, length := cell.ClockStart(), cell.Len()
			for i+1 < l.Len() {
				next, _ := l.Get(i + 1)
				if !keep(next) {
					break
				}
				length += next.Len()
				i++
			}
			ids = append(ids, Range{clock, length})
		}
		if len(ids) > 0 {
			s.set(c, &idRanges{ids: ids})
		}
	}
	return s
}

// ContentMapFromContentIds is the ContentMap of ids with insertAttrs on
// every insert and deleteAttrs on every delete (yjs main's
// createContentMapFromContentIds, IdMapFromIdSet on each half).
func ContentMapFromContentIds(ids ContentIds, insertAttrs, deleteAttrs []*Attribute) ContentMap {
	return ContentMap{IdMapFromIdSet(ids.Inserts, insertAttrs), IdMapFromIdSet(ids.Deletes, deleteAttrs)}
}

// MergeContentIds merges the inserts and the deletes of each (MergeIdSets
// on each half).
func MergeContentIds(cs ...ContentIds) ContentIds {
	ins, del := make([]*IdSet, len(cs)), make([]*IdSet, len(cs))
	for i, c := range cs {
		ins[i], del[i] = c.Inserts, c.Deletes
	}
	return ContentIds{MergeIdSets(ins...), MergeIdSets(del...)}
}

// MergeContentMaps merges the inserts and the deletes of each (MergeIdMaps
// on each half).
func MergeContentMaps(cs ...ContentMap) ContentMap {
	ins, del := make([]*IdMap, len(cs)), make([]*IdMap, len(cs))
	for i, c := range cs {
		ins[i], del[i] = c.Inserts, c.Deletes
	}
	return ContentMap{MergeIdMaps(ins...), MergeIdMaps(del...)}
}

// DiffContentMap removes from m's inserts the IDs exclude inserts and from
// its deletes those it deletes (DiffIdMap on each half).
func DiffContentMap(m ContentMap, exclude ContentIds) ContentMap {
	return ContentMap{DiffIdMap(m.Inserts, idsOrNil(exclude.Inserts)), DiffIdMap(m.Deletes, idsOrNil(exclude.Deletes))}
}

// IntersectContentMaps keeps the inserts both insert and the deletes both
// delete, with a's attributes followed by b's (IntersectIdMaps on each
// half).
func IntersectContentMaps(a, b ContentMap) ContentMap {
	return ContentMap{IntersectIdMaps(a.Inserts, mapOrNil(b.Inserts)), IntersectIdMaps(a.Deletes, mapOrNil(b.Deletes))}
}

// FilterContentMap keeps the ranges whose attributes the predicates keep
// (FilterIdMap on each half).
func FilterContentMap(m ContentMap, keepInsert, keepDelete func([]*Attribute) bool) ContentMap {
	return ContentMap{FilterIdMap(m.Inserts, keepInsert), FilterIdMap(m.Deletes, keepDelete)}
}

// ContentIdsOf returns the IDs a ContentMap covers.
func ContentIdsOf(m ContentMap) ContentIds {
	return ContentIds{idsOfMap(m.Inserts), idsOfMap(m.Deletes)}
}

func idsOfMap(m *IdMap) *IdSet {
	s := NewIdSet()
	m.ForEach(func(client uint64, r AttrRange) { s.Add(client, r.Clock, r.Len) })
	return s
}

// idsOrNil and mapOrNil keep a nil pointer a nil interface, which the
// operations read as "no ranges".
func idsOrNil(s *IdSet) Ids {
	if s == nil {
		return nil
	}
	return s
}

func mapOrNil(m *IdMap) Ids {
	if m == nil {
		return nil
	}
	return m
}

// Stamp attributes what update adds to what seen has stamped already: the
// IDs it inserts that seen.Inserts does not cover get insertAttrs, the IDs
// it deletes that seen.Deletes does not cover get deleteAttrs. Merge the
// result into seen (MergeContentMaps) to keep the record.
//
// An update names the IDs it carries, not who made them: a client that
// reconnects sends items others made while it was away, and a replayed
// update sends them all again. Stamping only what is not stamped yet makes
// the record "first stamped", and stamping the same update twice changes
// nothing. Which change is stamped first is the order of the calls (see
// the package documentation on the server's order). An update with a
// client past 2^53-1 is refused (UpdateIdRanges).
func Stamp(seen ContentMap, update []byte, insertAttrs, deleteAttrs []*Attribute) (ContentMap, error) {
	ids, err := UpdateIdRanges(update)
	if err != nil {
		return ContentMap{}, err
	}
	fresh := ContentIds{DiffIdSet(ids.Inserts, mapOrNil(seen.Inserts)), DiffIdSet(ids.Deletes, mapOrNil(seen.Deletes))}
	return ContentMapFromContentIds(fresh, insertAttrs, deleteAttrs), nil
}

// Attribution is yjs 14's createAttributionFromAttributionItems: the JSON
// form a renderer gives an attributed range. "insert" and "delete" collect
// the values of the attributes with those names (with an empty "delete"
// list for deleted content, else an empty "insert" list, to start from),
// any other name gives its value (the last one of that name wins), and a
// name starting with "_" is left out. nil attrs (an unattributed range)
// give nil. yjs plans to rename these keys.
func Attribution(attrs []*Attribute, deleted bool) map[string]any {
	if attrs == nil {
		return nil
	}
	out := map[string]any{}
	if deleted {
		out["delete"] = []any{}
	} else {
		out["insert"] = []any{}
	}
	for _, a := range attrs {
		switch {
		case a.Name == "insert" || a.Name == "delete":
			list, _ := out[a.Name].([]any)
			out[a.Name] = append(list, a.Value)
		case !strings.HasPrefix(a.Name, "_"):
			out[a.Name] = a.Value
		}
	}
	return out
}
