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
// 14.0.0-16 (testdata/attribution-fixtures.json).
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
//   - Attribution: the JSON form a renderer gives an attributed range.
//
// Rendering a document with attributions (yjs 14's attribution managers
// and diffDocsToDelta) is not here yet.
//
// # Sender is not author
//
// An update carries items its sender did not make: a client that
// reconnects sends what others wrote while it was away. Stamp attributes
// only the IDs a record has not seen, so the record says who sent each
// item first, which is the author for a live edit and not for a client
// syncing old state. Deleted items keep their IDs after garbage
// collection, but not their content: to show deleted text with its author
// later, keep the updates or use a document without GC.
package attribution
