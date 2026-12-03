// Package attribution keeps track of who inserted and deleted what in a
// document, as yjs 14 does: maps from item IDs to attributes (an author,
// a time, anything of the lib0 Any domain), kept beside the document
// instead of inside it.
//
// # Experimental
//
// Everything in this package is Experimental. It follows yjs 14.0.0-16,
// a beta (yjs's npm "beta" tag; its "latest" is still 13.6.x), and
// ContentIds and ContentMap follow yjs's main branch, where they are not
// published at all. When yjs 14 is final this package changes to match
// it, in a minor release of ygo: the v1 compatibility promise does not
// cover it. The wire formats are checked byte for byte against yjs
// 14.0.0-16 in both directions (testdata/attribution-fixtures.json, and
// testdata/go-attribution-fixtures.json read by yjs).
//
// Where it departs from yjs 14.0.0-16:
//
//   - IDs are JavaScript numbers in yjs: as ygo's update decoder, the
//     decoders refuse a clock, a length or a range end past 2^53 and a
//     client past 2^53-1 (UpdateIdRanges refuses such a client too), and
//     operations on larger IDs are not yjs's (yjs rounds them).
//   - UpdateIdRanges refuses legacy ContentJSON and a V2 string cut inside
//     a surrogate pair, as ygo's other update utilities do; yjs reads them.
//   - A "__proto__" key in a decoded object value stays a key; yjs makes it
//     the object's prototype and drops it, so such a value fingerprints and
//     encodes differently.
//   - A decoded IdMap whose attribute or name ID skips ahead is an error;
//     yjs reads an undefined entry.
//
// Decoding is bounded by its input (counts against the bytes left, each
// name hashed once). The first read of a decoded map sorts and joins its
// ranges as yjs does, which for many overlapping ranges with different
// attributes takes time and memory quadratic in their number: decode only
// maps from a source you trust, or bound their size.
//
// # What is here
//
//   - IdSet: item IDs, as ranges of clocks per client (yjs's IdSet), with
//     MergeIdSets, InsertIntoIdSet, DiffIdSet, IntersectIdSets and Equal.
//   - Attribute and IdMap: IDs with attribute lists (yjs's
//     AttributionItem and IdMap), with IdMapFromIdSet, MergeIdMaps,
//     InsertIntoIdMap, DiffIdMap, IntersectIdMaps and FilterIdMap. Each
//     operation keeps yjs's quirks, which its documentation names.
//   - Encodings: IdSet.EncodeV1 and EncodeV2, EncodeIdMap (yjs's
//     encodeIdMap), EncodeContentIds and EncodeContentMap, each with its
//     decoder.
//   - UpdateIdRanges (yjs's readUpdateIdRanges): what an update inserts
//     and deletes, read without a document; InsertSet and DeleteSet of a
//     document.
//   - Stamp: attributes for what an update adds to a record, for a server
//     that stamps each change with its sender (server.Options.OnChangeFrom).
//   - Attribute values are held as JavaScript holds them (an integer within
//     31 bits as an int64, any other number as a float64), so a value reads
//     the same before and after it is encoded.
//   - Attribution: the JSON form a renderer gives an attributed range.
//   - Rendering (since 1.61.0): Render is yjs 14's getContent(am, opts) of a
//     shared type, its content as a delta (package delta, lib0's) with each
//     insert, delete and format marked by its attribution; managers
//     NoAttributions, Twoset (two IdMaps), StaticDiff (two documents) and
//     SnapshotDiff (two snapshots); DiffDocsToDelta is yjs's
//     diffDocsToDelta, what changed between two documents. Checked against
//     yjs 14.0.0-16's JSON on 72 editing sessions
//     (testdata/attribution-render-fixtures.json).
//
// A manager renders from several goroutines at once (it sorts its maps
// when built; do not change them while it is in use). An IdSet or IdMap is
// not safe for concurrent use, reads included: a read sorts it lazily.
// Render reads the document under its read lock and gives nested types by
// their JSON, computed then. Plain values (maps, slices, binary) are the
// document's own, as values read elsewhere in ygo are: do not change them.
// Subdocuments are read after the document's lock is released, each under
// its own lock alone, so a render never holds two documents' locks. A
// subdocument's roots are rendered by their content (a text when they hold
// strings, a map when they hold keys only, an array otherwise; an empty
// one left out): ygo does not record which kind an application asked a
// root to be, and yjs renders a root nobody asked for as nothing.
//
// Where rendering departs from yjs 14.0.0-16:
//
//   - Where yjs throws (a map key with no piece to render: a key whose
//     deleted value the next document collected and the previous never
//     had, in diffDocsToDelta; a key whose current value is past a
//     snapshot), Render leaves the key out. For the snapshot that hides the
//     key's value at the snapshot too, since yjs's renderer looks only at a
//     key's current item. ygo's output for these cases is pinned in
//     testdata/attribution-render-divergent.json.
//   - yjs's rendering can change a document's item content (after a
//     snapshot rendering, another rendering of the same document repeats
//     values) and its diff manager can change its own ranges while it
//     reads; ygo's rendering writes neither.
//   - A map value held as string content (which yjs's API does not write)
//     renders its last character; yjs renders its last UTF-16 unit, half a
//     surrogate pair for a character outside the BMP, which a Go string
//     cannot hold.
//   - StaticDiff is computed once; yjs's DiffAttributionManager follows
//     both documents and supports suggestions (accept, reject), which are
//     not ported.
//   - A packed run of values renders as one retain or delete per piece in
//     yjs, so its output depends on how yjs split its items; ygo renders
//     from its own items, which split at the same places in every fixture
//     (edits, deletions and attribution boundaries split both stores
//     alike), but a store that squashed a run yjs keeps split would
//     render it with fewer pieces.
//
// # Sender is not author
//
// An update carries items its sender did not make: a client that
// reconnects sends what others wrote while it was away. Stamp attributes
// only the IDs a record has not seen, so the record says whose change
// carrying each item was stamped first. For a live edit that is its
// author; but the server calls OnChangeFrom only after it has broadcast,
// stored and published an update and called OnChange, so if any of that is
// slow for one connection, another connection's change carrying the same
// items can be stamped first. Deleted items keep their IDs after garbage
// collection, but not their content: to show deleted text with its author
// later, keep the updates or use a document without GC.
package attribution
