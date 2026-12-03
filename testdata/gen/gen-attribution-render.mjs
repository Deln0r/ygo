// Generates testdata/attribution-render-fixtures.json: yjs 14.0.0-16's
// rendering with attributions (getContent with an attribution manager,
// diffDocsToDelta), for package attribution's Render and DiffDocsToDelta.
//
// Each case is an editing session of two authors (alice, client 1; bob,
// client 2) recorded as per-transaction updates. A fresh document that
// applied all the updates (with garbage collection on and off) is
// rendered:
//   - with TwosetAttributionManager over IdMaps built from the updates
//     (each update's readUpdateIdRanges stamped with its author and time:
//     insert/insertedAt, delete/deletedAt), plain and with retainInserts
//     and retainDeletes, shallow and deep;
//   - with noAttributionsManager;
// and diffDocsToDelta(prev, next) is taken between the document after the
// first k updates and the one after all of them.
// The Go test applies the same updates, builds the same IdMaps, renders,
// and compares the parsed JSON of lib0's toJSON.
//
// Run: node gen-attribution-render.mjs

import { writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, resolve } from "node:path";
import * as Y from "yjs14";
import * as I from "yjs14/internals";

const here = dirname(fileURLToPath(import.meta.url));
const outPath = process.env.OUT || resolve(here, "..", "attribution-render-fixtures.json");
const toHex = (u8) => Buffer.from(u8).toString("hex");

// A session: two documents, every transaction's update recorded with its
// author and a time, delivered to the other document when sync() is
// called (or at once with live = true).
const session = (v2 = false) => {
  const docs = { alice: new Y.Doc(), bob: new Y.Doc() };
  docs.alice.clientID = 1;
  docs.bob.clientID = 2;
  const log = [];
  const pending = { alice: [], bob: [] };
  let clock = 1000;
  for (const [who, d] of Object.entries(docs)) {
    d.on(v2 ? "updateV2" : "update", (u, origin) => {
      if (origin === "sync") return;
      log.push(Object.assign({ author: who, at: (clock += 10), hex: toHex(u) }, v2 ? { v2: true } : {}));
      pending[who === "alice" ? "bob" : "alice"].push(u);
    });
  }
  return {
    docs,
    log,
    sync () {
      for (const who of ["alice", "bob"]) {
        for (const u of pending[who]) (v2 ? Y.applyUpdateV2 : Y.applyUpdate)(docs[who], u, "sync");
        pending[who] = [];
      }
    },
    setTime (t) { clock = t; },
  };
};

const fresh = (log, n, gc) => {
  const d = new Y.Doc({ gc });
  for (const u of log.slice(0, n)) (u.v2 ? Y.applyUpdateV2 : Y.applyUpdate)(d, Buffer.from(u.hex, "hex"));
  return d;
};

const maps = (log) => {
  let inserts = I.createIdMap();
  let deletes = I.createIdMap();
  for (const u of log) {
    const ids = (u.v2 ? I.readUpdateIdRangesV2 : I.readUpdateIdRanges)(Buffer.from(u.hex, "hex"));
    inserts = I.mergeIdMaps([inserts, I.createIdMapFromIdSet(ids.inserts, [I.createAttributionItem("insert", u.author), I.createAttributionItem("insertedAt", u.at)])]);
    deletes = I.mergeIdMaps([deletes, I.createIdMapFromIdSet(ids.deletes, [I.createAttributionItem("delete", u.author), I.createAttributionItem("deletedAt", u.at)])]);
  }
  return { inserts, deletes };
};

const getRoot = (d, root, type) => ({ text: () => d.getText(root), array: () => d.getArray(root), map: () => d.getMap(root), xmlFragment: () => d.getXmlFragment(root) })[type]();

const json = (delta) => JSON.parse(JSON.stringify(delta.toJSON()));

const cases = [];
const record = (name, s, roots, diffAt = []) => {
  // Every rendering on a fresh document: yjs 14.0.0-16's rendering can
  // change a document's item content (a snapshot rendering, then another
  // rendering of the same document, repeats values).
  const renders = [];
  for (const gc of [false, true]) {
    const { inserts, deletes } = maps(s.log);
    for (const [root, type] of roots) {
      for (const opts of [{}, { retainInserts: true }, { retainDeletes: true }, { deep: true }]) {
        const t = getRoot(fresh(s.log, s.log.length, gc), root, type);
        const am = new I.TwosetAttributionManager(inserts, deletes);
        renders.push({ gc, root, type, am: "twoset", opts, json: json(t.getContent(am, opts)) });
      }
      const t = getRoot(fresh(s.log, s.log.length, gc), root, type);
      renders.push({ gc, root, type, am: "none", opts: {}, json: json(t.getContent(I.noAttributionsManager, {})) });
      // itemsToRender: only the last update's IDs render as changes, the
      // rest retained with their attributions (formats among them).
      {
        const d = fresh(s.log, s.log.length, gc);
        const lastU = s.log[s.log.length - 1];
        const ids = (lastU.v2 ? I.readUpdateIdRangesV2 : I.readUpdateIdRanges)(Buffer.from(lastU.hex, "hex"));
        const am = new I.TwosetAttributionManager(inserts, deletes);
        renders.push({ gc, root, type, am: "twoset", opts: { itemsToRender: "last" }, json: json(getRoot(d, root, type).getContent(am, { itemsToRender: I.mergeIdSets([ids.inserts, ids.deletes]) })) });
      }
      // itemsToRender: the delete set, with deletes unattributed: deleted
      // content renders as deletions (one per packed piece, yjs's quirk).
      {
        const d = fresh(s.log, s.log.length, gc);
        const am = new I.TwosetAttributionManager(inserts, I.createIdMap());
        renders.push({ gc, root, type, am: "twosetInsertsOnly", opts: { itemsToRender: "deleteSet" }, json: json(getRoot(d, root, type).getContent(am, { itemsToRender: I.createDeleteSetFromStructStore(d.store) })) });
      }
    }
  }
  const diffs = [];
  const snapshots = [];
  for (const k of diffAt) {
    for (const nextGC of [false, true]) {
      const prev = fresh(s.log, k, false);
      const next = fresh(s.log, s.log.length, nextGC);
      // yjs throws for a map key whose deleted value next has collected
      // and prev never had (renderAttrs reads an empty piece list).
      try {
        diffs.push({ prevCount: k, nextGC, json: json(I.diffDocsToDelta(prev, next)) });
      } catch (e) {
        diffs.push({ prevCount: k, nextGC, err: String(e.message) });
      }
    }
    // Snapshots of the document after k updates and after all, rendered
    // from the full document (garbage collection off).
    const s1 = Y.snapshot(fresh(s.log, k, false));
    const s2 = Y.snapshot(fresh(s.log, s.log.length, false));
    for (const [root, type] of roots) {
      // yjs throws for a map key whose item is past the snapshot (the
      // manager gives renderAttrs no piece), as in diffDocsToDelta above.
      for (const both of [true, false]) {
        const t = getRoot(fresh(s.log, s.log.length, false), root, type);
        try {
          snapshots.push({ prevCount: k, root, type, both, json: json(t.getContent(both ? I.createAttributionManagerFromSnapshots(s1, s2) : I.createAttributionManagerFromSnapshots(s1))) });
        } catch (e) {
          snapshots.push({ prevCount: k, root, type, both, err: String(e.message) });
        }
      }
    }
  }
  cases.push({ name, updates: s.log, renders, diffs, snapshots });
};

// 1. Text: inserts and deletes by two authors.
{
  const s = session();
  const a = s.docs.alice.getText("t");
  const b = s.docs.bob.getText("t");
  a.insert(0, "hello world");
  s.sync();
  b.delete(6, 5);
  b.insert(6, "there");
  s.sync();
  a.insert(0, ">> ");
  s.sync();
  record("text: inserts and deletes by two authors", s, [["t", "text"]], [0, 1, 3]);
}
// 2. Formatting by two authors, a removal, a deletion of formatted text.
{
  const s = session();
  const a = s.docs.alice.getText("t");
  const b = s.docs.bob.getText("t");
  a.insert(0, "abcdefgh");
  s.sync();
  b.format(1, 4, { bold: true });
  s.sync();
  a.format(2, 2, { italic: true });
  s.sync();
  b.format(3, 2, { bold: null });
  s.sync();
  a.delete(0, 1);
  s.sync();
  record("text: formatting by two authors, removed and deleted", s, [["t", "text"]], [1, 2, 4]);
}
// 3. Formatting edge cases: an author formatting twice, an object value,
// a format set back to its previous value, a zero time.
{
  const s = session();
  const a = s.docs.alice.getText("t");
  const b = s.docs.bob.getText("t");
  a.insert(0, "link here and there");
  s.sync();
  s.setTime(-10);
  b.format(0, 4, { link: { href: "https://example.com", rel: "x" } });
  s.sync();
  b.format(0, 4, { bold: true });
  b.format(0, 4, { bold: true });
  s.sync();
  a.format(5, 4, { bold: true });
  s.sync();
  a.format(5, 4, { bold: null });
  s.sync();
  s.setTime(5000);
  a.format(10, 3, { color: "red" });
  s.sync();
  s.setTime(100);
  b.format(10, 3, { color: "blue" });
  s.sync();
  record("text: formatting edge cases", s, [["t", "text"]], [1, 4]);
}
// 3b. A link changed and set back to an equal object: in the diff from
// before the change, setting it back clears the authorship.
{
  const s = session();
  const a = s.docs.alice.getText("t");
  const b = s.docs.bob.getText("t");
  a.insert(0, "see the docs");
  a.format(8, 4, { link: { href: "https://a.example" } });
  s.sync();
  b.format(8, 4, { link: { href: "https://b.example" } });
  s.sync();
  a.format(8, 4, { link: { href: "https://a.example" } });
  s.sync();
  b.format(0, 3, { link: { href: "https://c.example" } });
  b.format(0, 3, { link: { href: "https://c.example" } });
  s.sync();
  record("text: a link changed and set back", s, [["t", "text"]], [1, 2]);
}
// 4. Embeds in text, one deleted.
{
  const s = session();
  const a = s.docs.alice.getText("t");
  const b = s.docs.bob.getText("t");
  a.insert(0, "ab");
  a.insertEmbed(1, { image: "cat.png" });
  s.sync();
  b.insertEmbed(3, { image: "dog.png" }, { width: 3 });
  s.sync();
  a.delete(1, 1);
  s.sync();
  record("text: embeds, one deleted", s, [["t", "text"]], [1]);
}
// 5. Arrays: a packed insert, its last value deleted, nested types.
{
  const s = session();
  const a = s.docs.alice.getArray("a");
  const b = s.docs.bob.getArray("a");
  a.insert(0, [1, 2, 3, 4]);
  s.sync();
  b.delete(3, 1);
  const m = new Y.Map();
  b.insert(1, [m]);
  m.set("k", "v");
  s.sync();
  const txt = new Y.Text();
  a.push([txt]);
  txt.insert(0, "nested");
  s.sync();
  record("array: packed values, the last deleted, nested types", s, [["a", "array"]], [1, 2]);
}
// 6. Maps: set, overwrite, delete, nested.
{
  const s = session();
  const a = s.docs.alice.getMap("m");
  const b = s.docs.bob.getMap("m");
  a.set("a", 1);
  a.set("b", "two");
  s.sync();
  b.set("a", 3);
  b.delete("b");
  s.sync();
  const arr = new Y.Array();
  a.set("c", arr);
  arr.push(["x"]);
  s.sync();
  b.get("c").push(["y"]);
  s.sync();
  record("map: set, overwrite, delete, nested", s, [["m", "map"]], [1, 2, 3]);
}
// 7. XML: an element with attributes and a text child.
{
  const s = session();
  const a = s.docs.alice.getXmlFragment("x");
  const el = new Y.XmlElement("p");
  a.insert(0, [el]);
  el.setAttribute("class", "intro");
  const tx = new Y.XmlText();
  el.insert(0, [tx]);
  tx.insert(0, "Hello");
  s.sync();
  const bel = s.docs.bob.getXmlFragment("x").get(0);
  bel.setAttribute("class", "lead");
  bel.get(0).insert(5, " world");
  s.sync();
  record("xml: an element's attribute and text", s, [["x", "xmlFragment"]], [1]);
}
// 7b. Undefined map values set, replaced and deleted; a subdocument set,
// overwritten and deleted.
{
  const s = session();
  const a = s.docs.alice.getMap("m");
  const b = s.docs.bob.getMap("m");
  a.set("u", undefined);
  a.set("v", 1);
  a.set("d", new Y.Doc({ guid: "subdoc-a" })); // fixed GUIDs: the file stays the same
  s.sync();
  b.set("u", 2);
  b.set("v", undefined);
  b.set("d", new Y.Doc({ guid: "subdoc-b" }));
  s.sync();
  a.delete("v");
  a.delete("d");
  s.sync();
  record("map: undefined values and subdocuments", s, [["m", "map"]], [1, 2]);
}
// 7c. XML: a numeric attribute from a peer, a hook, an element without a
// name, shallow and deep.
{
  const s = session();
  const f = s.docs.alice.getXmlFragment("x");
  const el = new Y.XmlElement("P");
  f.insert(0, [el]);
  el.setAttribute("n", 1);
  el.setAttribute("ok", true);
  const hook = new Y.XmlHook("embed");
  f.insert(1, [hook]);
  hook.set("count", 1);
  f.insert(2, [new Y.XmlElement("")]);
  s.sync();
  s.docs.bob.getXmlFragment("x").get(0).setAttribute("n", 2);
  s.sync();
  record("xml: non-string attributes, a hook, an element without a name", s, [["x", "xmlFragment"]], [1]);
}
// 7d. A format value holding NaN (V2 updates: V1 writes NaN as null): the
// text around a deletion still merges, as the format object is the same.
{
  const s = session(true);
  const a = s.docs.alice.getText("t");
  a.insert(0, "axb", { x: NaN });
  s.sync();
  s.docs.bob.getText("t").delete(1, 1);
  s.sync();
  record("text: a NaN format value around a deletion (V2)", s, [["t", "text"]], [1]);
}
// 8. More than 50 pieces: typed one character at a time, every other one
// formatted by the other author.
{
  const s = session();
  const a = s.docs.alice.getText("t");
  for (let i = 0; i < 60; i++) {
    a.insert(i, String.fromCharCode(97 + (i % 26)));
    s.sync();
  }
  const b = s.docs.bob.getText("t");
  for (let i = 0; i < 60; i += 2) {
    b.format(i, 1, { bold: true });
  }
  s.sync();
  record("text: more than 50 pieces", s, [["t", "text"]], [30]);
}
// 9. Random sessions (seeded): text edits and formats by both authors.
let seed = 0x9b17;
const rnd = () => {
  seed |= 0;
  seed = (seed + 0x6d2b79f5) | 0;
  let t = Math.imul(seed ^ (seed >>> 15), 1 | seed);
  t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
  return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
};
const int = (n) => Math.floor(rnd() * n);
const formats = [{ bold: true }, { bold: null }, { italic: true }, { color: "red" }, { color: null }];
for (let k = 0; k < 30; k++) {
  const s = session();
  const steps = 6 + int(10);
  for (let i = 0; i < steps; i++) {
    const who = rnd() < 0.5 ? "alice" : "bob";
    const t = s.docs[who].getText("t");
    const len = t.length;
    const r = rnd();
    if (r < 0.45 || len === 0) {
      t.insert(int(len + 1), "xyzw".slice(0, 1 + int(4)), rnd() < 0.3 ? formats[int(3)] : undefined);
    } else if (r < 0.7) {
      const at = int(len);
      t.delete(at, 1 + int(Math.min(3, len - at)));
    } else {
      const at = int(len);
      t.format(at, 1 + int(Math.min(4, len - at)), formats[int(formats.length)]);
    }
    if (rnd() < 0.6) s.sync();
  }
  s.sync();
  record(`random text session ${k}`, s, [["t", "text"]], [int(s.log.length + 1)]);
}

// 10. Random array sessions: packed inserts, deletes inside and at the
// ends of packed runs, nested maps; random map sessions: sets, overwrites,
// deletes, nested arrays.
for (let k = 0; k < 20; k++) {
  const s = session();
  const steps = 5 + int(8);
  for (let i = 0; i < steps; i++) {
    const who = rnd() < 0.5 ? "alice" : "bob";
    const a = s.docs[who].getArray("a");
    const len = a.length;
    const r = rnd();
    if (r < 0.5 || len === 0) {
      const vals = Array.from({ length: 1 + int(4) }, () => int(100));
      a.insert(int(len + 1), vals);
    } else if (r < 0.85) {
      const at = int(len);
      a.delete(at, 1 + int(Math.min(3, len - at)));
    } else {
      const m = new Y.Map();
      a.insert(int(len + 1), [m]);
      m.set("v", int(10));
    }
    if (rnd() < 0.6) s.sync();
  }
  s.sync();
  record(`random array session ${k}`, s, [["a", "array"]], [int(s.log.length + 1)]);
}
for (let k = 0; k < 10; k++) {
  const s = session();
  const steps = 5 + int(8);
  for (let i = 0; i < steps; i++) {
    const who = rnd() < 0.5 ? "alice" : "bob";
    const m = s.docs[who].getMap("m");
    const key = "k" + int(4);
    const r = rnd();
    if (r < 0.55) m.set(key, int(100));
    else if (r < 0.8) m.delete(key);
    else {
      const arr = new Y.Array();
      m.set(key, arr);
      arr.push([int(10)]);
    }
    if (rnd() < 0.6) s.sync();
  }
  s.sync();
  record(`random map session ${k}`, s, [["m", "map"]], [int(s.log.length + 1)]);
}

writeFileSync(outPath, JSON.stringify({ generator: "gen-attribution-render.mjs (yjs 14.0.0-16)", cases }, null, 1) + "\n");
console.log(`wrote ${cases.length} cases to ${outPath}`);
