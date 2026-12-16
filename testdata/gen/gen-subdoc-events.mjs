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
// Destroy (ids scenarios): the handle at a path of keys (the writer's map,
// then each subdocument's map "m"), a handle by its number, the root.
const destroy = (...path) => ({ destroy: path });
const destroyId = (label) => ({ destroyId: label });
const destroyRoot = { destroyRoot: true };
// A transaction on the map "m" of the subdocument at path.
const subTxn = (path, ...ops) => ({ subTxn: path, ops });
// Destroy the handle at path, with a one-shot 'subdocs' handler on the
// writer that loads every handle it reports added (the fresh one).
const destroyLoadingAdded = (...path) => ({ destroy: path, loadAdded: true });
// From the next step on, the 'destroy' of handle a calls load() on handle b.
const onDestroyLoad = (a, b) => ({ onDestroyLoad: [a, b] });
// The next call of a callback on the writer (cb: "observe" on the map,
// or a 'subdocs', 'update' or 'afterTransaction' handler) calls load()
// on the handle under key once, and logs its shouldLoad before and after.
const loadFrom = (cb, key) => ({ loadFrom: { cb, key } });
// load() on the handle under key, outside any transaction, with such a
// callback, which its own report's transaction calls first; this one
// loads and logs on every call (up to three), so a third report shows.
const loadAgain = (cb, key) => ({ loadAgain: { cb, key } });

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
  // Destroy (yjs Doc.destroy) and the cascade into a subdocument's own
  // subdocuments: handles numbered in the order first seen, every handle's
  // 'subdocs' and 'destroy' events in the order they ran.
  { name: "destroy-a-live-subdocument-with-its-own", local: true, ids: true, steps: [txn(setDoc("k", { guid: "S" })), subTxn(["k"], setDoc("g1", { guid: "G1" }), setDoc("g2", { guid: "G2" })), destroy("k"), destroyId("S#1")] },
  { name: "destroy-the-root", local: true, ids: true, steps: [txn(setDoc("k", { guid: "S" })), subTxn(["k"], setDoc("g", { guid: "G" })), destroyRoot] },
  { name: "remove-a-reference-whose-subdocument-has-its-own", local: true, ids: true, steps: [txn(setDoc("k", { guid: "S" })), subTxn(["k"], setDoc("g", { guid: "G" })), txn(del("k"))] },
  { name: "destroy-after-the-reference-was-deleted", local: true, ids: true, steps: [txn(setDoc("k", { guid: "S" })), txn(del("k")), destroyId("S#1")] },
  { name: "destroy-a-deferred-one-then-load-the-fresh-one", local: true, ids: true, steps: [txn(setDoc("k", { guid: "S", shouldLoad: false })), destroy("k"), load("k")] },
  { name: "load-the-fresh-handle-from-the-parents-subdocs", local: true, ids: true, steps: [txn(setDoc("k", { guid: "S" })), subTxn(["k"], setDoc("g", { guid: "G" })), destroyLoadingAdded("k")] },
  // A removal three levels deep, where a grandchild's 'destroy' loads a
  // deferred sibling of its parent: the Load is reported at once, before
  // the parent's own replacement report.
  { name: "load-from-a-destroy-handler-inside-a-cascade", local: true, ids: true, steps: [txn(setDoc("k", { guid: "S" })), subTxn(["k"], setDoc("c", { guid: "C" }), setDoc("d", { guid: "D", shouldLoad: false })), subTxn(["k", "c"], setDoc("g", { guid: "G" })), onDestroyLoad("G#4", "D#3"), txn(del("k"))] },
  // A load() from a callback of the parent's commit opens its transaction
  // at the call, so the report comes before the destroy echo of the
  // reference that commit removed, whichever callback calls it.
  ...["observe", "subdocs", "update", "afterTransaction"].map((cb) => ({
    name: `load-from-${{ observe: "an-observer", subdocs: "a-subdocs-handler", update: "an-update-handler", afterTransaction: "an-after-transaction-handler" }[cb]}-before-the-removal-echo`,
    local: true,
    ids: true,
    steps: [txn(setDoc("a", { guid: "A", shouldLoad: false }), setDoc("b", { guid: "B" })), loadFrom(cb, "a"), txn(del("b"))],
  })),
  // An outside load() sets shouldLoad after its transaction's cleanup: a
  // load() of the same handle from a callback of that cleanup reports it
  // again, and sets shouldLoad, so there is no third.
  { name: "load-again-from-the-subdocs-handler-of-its-report", local: true, ids: true, steps: [txn(setDoc("a", { guid: "A", shouldLoad: false })), loadAgain("subdocs", "a")] },
  { name: "load-again-from-an-after-transaction-handler-of-its-report", local: true, ids: true, steps: [txn(setDoc("a", { guid: "A", shouldLoad: false })), loadAgain("afterTransaction", "a")] },
  // A removed reference's destroy opens its echo before its 'destroy'
  // handlers run, so a load() from one is reported after the echo.
  { name: "load-from-the-destroy-handler-of-a-removed-reference", local: true, ids: true, steps: [txn(setDoc("a", { guid: "A", shouldLoad: false }), setDoc("b", { guid: "B" })), onDestroyLoad("B#2", "A#1"), txn(del("b"))] },
];
// setDoc's third argument (raw) replaces the options a reference is
// written with, to send keys yjs reads but never writes.

const mk = (opts) => {
  const o = { ...opts };
  return new Y.Doc(o);
};

// Listener drops per document (ObservableV2.destroy, which Doc.destroy
// ends with): ygo's ListenerDrops.
const drops = new WeakMap();
{
  const proto = Object.getPrototypeOf(Y.Doc.prototype);
  const orig = proto.destroy;
  proto.destroy = function () {
    drops.set(this, (drops.get(this) ?? 0) + 1);
    return orig.call(this);
  };
}
const dropsLine = () =>
  "drops " +
  [...byLabel.entries()]
    .sort((a, b) => Number(a[0].split("#").pop()) - Number(b[0].split("#").pop()))
    .map(([l, d]) => `${l}=${drops.get(d) ?? 0}`)
    .join(" ");

// Handle numbers for ids scenarios: the order a handle is first seen.
let ids = null;
let nextId = 0;
const byLabel = new Map();
const label = (d) => {
  if (ids === null) return d.guid;
  if (!ids.has(d)) {
    ids.set(d, ++nextId);
    byLabel.set(`${d.guid}#${nextId}`, d);
  }
  return `${d.guid}#${ids.get(d)}`;
};

const describe = (doc) =>
  [...doc.getSubdocs()].map((s) =>
    // The collection ID as written, of any type (ygo: CollectionIDValue).
    JSON.stringify([label(s), !!s.shouldLoad, !!s.autoLoad, !!s.gc, s.meta === null ? null : canon(s.meta), s.collectionid == null ? { $null: true } : canon(s.collectionid), s.clientID === doc.clientID, s.isDestroyed]),
  );

const watched = new WeakSet();
// watch logs doc's 'subdocs' events; in ids scenarios also its 'destroy'
// event, and those of every handle an event reports, as they are seen.
const watch = (doc, log, name = "") => {
  if (watched.has(doc)) return;
  watched.add(doc);
  const prefix = name === "" ? "" : `${name} `;
  doc.on("subdocs", ({ added, removed, loaded }) => {
    const g = (set) => [...set].map(label);
    log.push(`${prefix}subdocs added=${JSON.stringify(g(added))} removed=${JSON.stringify(g(removed))} loaded=${JSON.stringify(g(loaded))} guids=${JSON.stringify([...doc.getSubdocGuids()])}`);
    if (ids !== null) for (const set of [added, removed, loaded]) for (const d of set) watch(d, log, label(d));
  });
  if (ids !== null) doc.on("destroy", (d) => log.push(`destroy ${label(d)}`));
};

const out = scenarios.map((sc) => {
  ids = sc.ids ? new WeakMap() : null;
  nextId = 0;
  byLabel.clear();
  // The writer's GUID is fixed where its handle is numbered (a root's
  // 'destroy' names it).
  const w = new Y.Doc(sc.ids ? { guid: "root", ...(sc.parent ?? {}) } : (sc.parent ?? {}));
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
    const runOps = (doc, mm, aa, ops) =>
      doc.transact(() => {
        for (const o of ops) {
          switch (o.op) {
            case "setDoc": {
              const sub = mk(o.opts);
              label(sub);
              mm.set(o.key, sub);
              if (o.raw) mm._map.get(o.key).content.opts = o.raw;
              break;
            }
            case "insertDoc": aa.insert(o.index, [mk(o.opts)]); break;
            case "delete": mm.delete(o.key); break;
            case "arrayDelete": aa.delete(o.index, o.length); break;
            case "set": mm.set(o.key, o.value); break;
            case "load": mm._map.get(o.key).content.doc.load(); break;
            default: throw new Error(o.op);
          }
        }
      });
    const resolve = (path) => {
      let d = m.get(path[0]);
      for (const k of path.slice(1)) d = d.getMap("m").get(k);
      return d;
    };
    if (st.txn) {
      runOps(w, m, a, st.txn);
    } else if (st.subTxn) {
      const sd = resolve(st.subTxn);
      runOps(sd, sd.getMap("m"), sd.getArray("a"), st.ops);
    } else if (st.destroy) {
      if (st.loadAdded) {
        const once = ({ added }) => {
          w.off("subdocs", once);
          for (const d of added) d.load();
        };
        w.on("subdocs", once);
      }
      resolve(st.destroy).destroy();
    } else if (st.destroyId) {
      byLabel.get(st.destroyId).destroy();
    } else if (st.destroyRoot) {
      w.destroy();
    } else if (st.onDestroyLoad) {
      const [a, b] = st.onDestroyLoad;
      byLabel.get(a).on("destroy", () => byLabel.get(b).load());
    } else if (st.loadFrom || st.loadAgain) {
      const { cb, key } = st.loadFrom ?? st.loadAgain;
      const h = m.get(key);
      let calls = 0;
      const fire = () => {
        if (calls === (st.loadAgain ? 3 : 1)) return;
        calls++;
        const before = h.shouldLoad;
        h.load();
        local.push(`load ${label(h)} shouldLoad ${before}->${h.shouldLoad}`);
      };
      if (cb === "observe") m.observe(fire);
      else w.on(cb, fire);
      if (st.loadAgain) h.load();
    } else if (st.load !== undefined) {
      m.get(st.load).load();
    } else if (st.undo) {
      um.undo();
    } else if (st.redo) {
      um.redo();
    }
    local.push(...describe(w).map((s) => "doc " + s));
    if (sc.ids) local.push(dropsLine());
    updates.push({ v1: toHex(Y.encodeStateAsUpdate(w, before)), v2: toHex(Y.encodeStateAsUpdateV2(w, before)) });
  }
  const receive = (order, v2) => {
    // Each receiver numbers its own handles.
    if (sc.ids) {
      ids = new WeakMap();
      nextId = 0;
      byLabel.clear();
    }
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
      if (sc.ids) log.push(dropsLine());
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
    ids: !!sc.ids,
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
