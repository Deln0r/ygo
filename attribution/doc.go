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
//
// Rendering a document with attributions (yjs 14's attribution managers
// and diffDocsToDelta) is not here yet.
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
