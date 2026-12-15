// Generates testdata/subdoc-event-fixtures.json - what yjs@13.6.33 does with
// subdocuments: the 'subdocs' events (added, removed, loaded, in order, the
// destroy of a removed subdocument's echo included), the subdocuments a
// document holds afterwards with their options (shouldLoad, autoLoad, gc,
// meta, collectionid, and whether a subdocument has its parent's client
// ID), and the bytes of a reference's options.
//
// A writer (client 7) runs each scenario's steps: a transaction of ops, a
// load() outside any transaction, or an undo/redo of an UndoManager on the
// map. A receiver gets every step's update (V1 and V2 runs); a second
// receiver gets them in reverse order, so references wait in the pending
// queue first. The Go test (subdoc_event_fixture_test.go) replays the
// steps on a ygo writer where its API covers them (local: true) and
// applies the yjs updates to ygo receivers, and compares the logs, and the
// writer's state bytes with yjs's.
//
// Run: node gen-subdoc-events.mjs (after npm install in this directory).

import { writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, resolve } from "node:path";
import * as Y from "yjs";

const here = dirname(fileURLToPath(import.meta.url));
const outPath = resolve(here, "..", "subdoc-event-fixtures.json");
const toHex = (u8) => Array.from(u8, (b) => b.toString(16).padStart(2, "0")).join("");

// canon writes a value so undefined, NaN, -0, BigInt and bytes stay apart.
const canon = (v) => {
  if (v === undefined) return { $undefined: true };
  if (typeof v === "bigint") return { $bigint: v.toString() };
  if (typeof v === "number") {
    if (Number.isNaN(v)) return { $nan: true };
    if (Object.is(v, -0)) return { $negzero: true };
    if (!Number.isFinite(v)) return { $inf: v > 0 ? 1 : -1 };
    return v;
  }
  if (v instanceof Uint8Array) return { $bytes: toHex(v) };
  if (Array.isArray(v)) return v.map(canon);
  // Objects with their keys sorted: the key order is checked through the
  // bytes, which a handle's Meta (a Go map) cannot show.
  if (v !== null && typeof v === "object") return { $obj: Object.keys(v).sort().map((k) => [k, canon(v[k])]) };
  return v;
};

// Ops in a transaction.
const setDoc = (key, opts = {}, raw) => ({ op: "setDoc", key, opts, ...(raw === undefined ? {} : { raw }) });
const insertDoc = (index, opts = {}) => ({ op: "insertDoc", index, opts });
const del = (key) => ({ op: "delete", key });
const arrDel = (index, length) => ({ op: "arrayDelete", index, length });
const set = (key, value) => ({ op: "set", key, value });
const loadIn = (key) => ({ op: "load", key });
// Steps.
const txn = (...ops) => ({ txn: ops });
const load = (key) => ({ load: key });
const undo = { undo: true };
const redo = { redo: true };

const scenarios = [
  { name: "local-add-default", local: true, steps: [txn(setDoc("k", { guid: "s1" }))] },
  { name: "local-add-deferred-then-load", local: true, steps: [txn(setDoc("k", { guid: "s1", shouldLoad: false })), load("k"), load("k")] },
  { name: "load-inside-the-adding-transaction", local: true, steps: [txn(setDoc("a", { guid: "A", shouldLoad: false }), setDoc("b", { guid: "B" }), loadIn("a"), setDoc("c", { guid: "C" }))] },
  { name: "load-in-a-later-transaction-body", local: true, steps: [txn(setDoc("a", { guid: "A", shouldLoad: false })), txn(set("x", 1), loadIn("a"))] },
  { name: "autoload-meta-gc", local: true, steps: [txn(setDoc("k", { guid: "s2", autoLoad: true, meta: { a: [2, { b: 4, y: 3 }], z: 1 }, gc: false, shouldLoad: false }))] },
  { name: "meta-kinds", local: true, steps: [txn(setDoc("a", { guid: "m1", meta: "text" }), setDoc("b", { guid: "m2", meta: 1.5 }), setDoc("c", { guid: "m3", meta: true }), setDoc("d", { guid: "m4", meta: [1, "x", null] }), setDoc("e", { guid: "m5", meta: new Uint8Array([1, 2]) }), setDoc("f", { guid: "m6", meta: { "2": "n", a: null, b: { c: 2, d: 1 } } }))] },
  // Go maps have no key order, so a writer replaying this would sort the
  // keys: the order goes through the receivers (their state bytes).
  { name: "meta-key-order", local: false, steps: [txn(setDoc("k", { guid: "o1", meta: { z: 1, a: [2, { y: 3, b: 4 }], "1": { q: 0, c: 1 } } }))] },
  // yjs allows an empty GUID; a ygo writer cannot ask for one (the
  // option's zero value draws a random GUID), so receivers only.
  { name: "empty-guid", local: false, undo: true, steps: [txn(setDoc("e", { guid: "" })), txn(del("e")), undo] },
  { name: "add-and-delete-in-one-transaction", local: true, steps: [txn(setDoc("a", { guid: "A", autoLoad: true }), del("a"), setDoc("b", { guid: "B", shouldLoad: false }), del("b"))] },
  { name: "deferred-add-delete-then-load", local: true, steps: [txn(setDoc("a", { guid: "A", shouldLoad: false }), del("a"), loadIn("a"))] },
  { name: "delete-a-reference", local: true, steps: [txn(setDoc("k", { guid: "s1" })), txn(del("k"))] },
  { name: "overwrite-a-key", local: true, steps: [txn(setDoc("k", { guid: "old" })), txn(setDoc("k", { guid: "new" }))] },
  { name: "delete-and-readd-one-guid", local: true, steps: [txn(setDoc("k", { guid: "g" })), txn(del("k"), setDoc("k2", { guid: "g" }))] },
  { name: "two-references-one-guid", local: true, steps: [txn(setDoc("x", { guid: "same" })), txn(setDoc("y", { guid: "same" })), txn(del("x"))] },
  { name: "array-references", local: true, steps: [txn(insertDoc(0, { guid: "arr1" }), insertDoc(1, { guid: "arr2", autoLoad: true })), txn(arrDel(0, 1))] },
  { name: "collection-inherited", local: true, parent: { collectionid: "pc" }, steps: [txn(setDoc("a", { guid: "A" }), setDoc("b", { guid: "B", collectionid: "own" }))] },
  { name: "undo-and-redo-a-deletion", local: true, undo: true, steps: [txn(setDoc("k", { guid: "u", autoLoad: true, meta: { a: 2, b: 1 } })), txn(del("k")), undo, redo] },
  { name: "undo-an-insertion", local: true, undo: true, steps: [txn(setDoc("k", { guid: "u2" })), undo] },
  { name: "receiver-shares-the-writers-id", local: true, receiverClient: 7, steps: [txn(setDoc("k", { guid: "c1" })), txn(setDoc("j", { guid: "c2", autoLoad: true }))] },
  {
    name: "decoded-shouldload-and-collectionid",
    local: false,
    // The first step makes the references wait in the reversed receivers'
    // pending queue, where yjs drops the keys it never writes.
    steps: [txn(set("pre", 1)), txn(setDoc("a", { guid: "h1" }, { shouldLoad: true, collectionid: "col" }), setDoc("b", { guid: "h2" }, { collectionid: null }), setDoc("c", { guid: "h3" }, { collectionid: "" }), setDoc("d", { guid: "h4" }, { collectionid: false }), setDoc("e", { guid: "h5" }, { collectionid: 0 }), setDoc("f", { guid: "h6" }, { shouldLoad: 0, autoLoad: "yes" }), setDoc("g", { guid: "h7" }, { collectionid: 42 }), setDoc("i", { guid: "h8" }, { collectionid: { x: [1, "y"] } }), setDoc("j", { guid: "h9" }, { collectionid: [1, "z"] }), setDoc("l", { guid: "h10" }, { collectionid: 1.5 }), setDoc("n", { guid: "h11" }, { collectionid: new Uint8Array([1, 2]) }), setDoc("o", { guid: "h12" }, { collectionid: undefined }))],
    parentReceiver: { collectionid: "pc" },
  },
];
// setDoc's third argument (raw) replaces the options a reference is
// written with, to send keys yjs reads but never writes.

const mk = (opts) => {
  const o = { ...opts };
  return new Y.Doc(o);
};

const describe = (doc) =>
  [...doc.getSubdocs()].map((s) =>
    // The collection ID as written, of any type (ygo: CollectionIDValue).
    JSON.stringify([s.guid, !!s.shouldLoad, !!s.autoLoad, !!s.gc, s.meta === null ? null : canon(s.meta), s.collectionid == null ? { $null: true } : canon(s.collectionid), s.clientID === doc.clientID, s.isDestroyed]),
  );

const watch = (doc, log) => {
  doc.on("subdocs", ({ added, removed, loaded }) => {
    const g = (set) => [...set].map((d) => d.guid);
    log.push(`subdocs added=${JSON.stringify(g(added))} removed=${JSON.stringify(g(removed))} loaded=${JSON.stringify(g(loaded))} guids=${JSON.stringify([...doc.getSubdocGuids()])}`);
  });
};

const out = scenarios.map((sc) => {
  const w = new Y.Doc(sc.parent ?? {});
  w.clientID = 7;
  const m = w.getMap("m");
  const a = w.getArray("a");
  const um = sc.undo ? new Y.UndoManager([m, a], { captureTimeout: 0 }) : null;
  const local = [];
  watch(w, local);
  const updates = [];
  for (const st of sc.steps) {
    local.push("--");
    const before = Y.encodeStateVector(w);
    if (st.txn) {
      w.transact(() => {
        for (const o of st.txn) {
          switch (o.op) {
            case "setDoc": {
              const sub = mk(o.opts);
              m.set(o.key, sub);
              if (o.raw) m._map.get(o.key).content.opts = o.raw;
              break;
            }
            case "insertDoc": a.insert(o.index, [mk(o.opts)]); break;
            case "delete": m.delete(o.key); break;
            case "arrayDelete": a.delete(o.index, o.length); break;
            case "set": m.set(o.key, o.value); break;
            case "load": m._map.get(o.key).content.doc.load(); break;
            default: throw new Error(o.op);
          }
        }
      });
    } else if (st.load !== undefined) {
      m.get(st.load).load();
    } else if (st.undo) {
      um.undo();
    } else if (st.redo) {
      um.redo();
    }
    local.push(...describe(w).map((s) => "doc " + s));
    updates.push({ v1: toHex(Y.encodeStateAsUpdate(w, before)), v2: toHex(Y.encodeStateAsUpdateV2(w, before)) });
  }
  const receive = (order, v2) => {
    const r = new Y.Doc(sc.parentReceiver ?? {});
    r.clientID = sc.receiverClient ?? 9;
    const log = [];
    watch(r, log);
    for (const i of order) {
      log.push("--");
      const u = Uint8Array.from(Buffer.from(v2 ? updates[i].v2 : updates[i].v1, "hex"));
      if (v2) Y.applyUpdateV2(r, u);
      else Y.applyUpdate(r, u);
      log.push(...describe(r).map((s) => "doc " + s));
    }
    log.push("state " + toHex(Y.encodeStateAsUpdate(r)) + " " + toHex(Y.encodeStateAsUpdateV2(r)));
    return log;
  };
  const inOrder = updates.map((_, i) => i);
  const reversed = inOrder.slice().reverse();
  const remote = receive(inOrder, false);
  if (JSON.stringify(receive(inOrder, true)) !== JSON.stringify(remote)) throw new Error(`${sc.name}: V1 and V2 receivers differ`);
  const late = receive(reversed, false);
  if (JSON.stringify(receive(reversed, true)) !== JSON.stringify(late)) throw new Error(`${sc.name}: V1 and V2 late receivers differ`);
  return {
    name: sc.name,
    local: sc.local,
    parent: sc.parent ?? {},
    parent_receiver: sc.parentReceiver ?? {},
    receiver_client: sc.receiverClient ?? 9,
    undo: !!sc.undo,
    steps: sc.steps,
    updates,
    state_v1: toHex(Y.encodeStateAsUpdate(w)),
    state_v2: toHex(Y.encodeStateAsUpdateV2(w)),
    expected_local: sc.local ? local : [],
    expected_remote: remote,
    expected_reversed: late,
  };
});

const names = new Set();
for (const sc of out) {
  if (names.has(sc.name)) throw new Error(`duplicate scenario name ${sc.name}`);
  names.add(sc.name);
}
writeFileSync(outPath, JSON.stringify({ generator: "gen-subdoc-events.mjs (yjs@13.6.33)", scenarios: out }, null, 1) + "\n");
console.log(`wrote ${out.length} scenarios to ${outPath}`);
