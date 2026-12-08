// pendingOf: what a yjs document holds that it cannot integrate yet, as
// ygo's PendingUpdate / Pending report it (pending_export_test.go): its
// pending structs and pending delete set merged into one update with an
// empty update first, which makes mergeUpdatesV2 merge even a single
// input (Skips dropped, each gap one Skip, delete ranges sorted and
// joined), V2 and V1; the non-Skip structs and the delete ranges of that
// update; and the clients pendingStructs.missing waits on. Null when
// nothing is pending.
export function pendingOf(Y, d, toHex) {
  const parts = [];
  if (d.store.pendingStructs) parts.push(d.store.pendingStructs.update);
  if (d.store.pendingDs) parts.push(d.store.pendingDs);
  if (parts.length === 0) return null;
  const v2 = Y.mergeUpdatesV2([Y.encodeStateAsUpdateV2(new Y.Doc()), ...parts]);
  const dec = Y.decodeUpdateV2(v2);
  let deleteRanges = 0;
  for (const ranges of dec.ds.clients.values()) deleteRanges += ranges.length;
  const missing = d.store.pendingStructs ? [...d.store.pendingStructs.missing.keys()] : [];
  return {
    v1: toHex(Y.convertUpdateFormatV2ToV1(v2)),
    v2: toHex(v2),
    structs: dec.structs.filter((s) => !(s instanceof Y.Skip)).length,
    deleteRanges,
    missingFor: missing.sort((a, b) => a - b),
  };
}
