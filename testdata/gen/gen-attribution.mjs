// Generates testdata/attribution-fixtures.json: what yjs 14.0.0-16 (the
// npm "beta" tag, installed here as "yjs14") gives for its attribution
// primitives, for package attribution:
//   - "scripts": operation scripts (IdSet and IdMap built, added to,
//     deleted from, merged, inserted into, diffed, intersected, sliced,
//     encoded and decoded again) with yjs's result at each check: the V1
//     and V2 IdSet encodings, encodeIdMap, the sorted and merged ranges, the
//     slices. The Go test runs the same script and must give the same
//     bytes and ranges. Named scripts cover each quirk the plan lists;
//     300 more are random (seeded, so the file is stable).
//   - "decode": IdSet (V1, V2) and IdMap bytes, canonical and written by
//     hand (repeated clients, a client without ranges, repeated attribute
//     definitions, trailing bytes, truncation, intern references out of
//     order), with what yjs reads and writes back, or its error.
//   - "updates": readUpdateIdRanges(V2) of V1 and V2 updates, written by
//     yjs and by hand (GC structs, Item-GC-Item, Skips first, between and
//     last, repeated delete-client sections, zero-length delete ranges).
//   - "docs": createInsertSetFromStructStore(store, false and true) and
//     createDeleteSetFromStructStore of documents, with each document's
//     update for Go to apply.
//   - "fingerprints": AttributionItem.hash() of names and values (numbers
//     of each class, -0, NaN, nested objects in insertion order), with the
//     value's writeAny bytes.
//   - "projections": createAttributionFromAttributionItems.
//
// Run: node gen-attribution.mjs

import { writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, resolve } from "node:path";
import * as Y from "yjs14";
import * as I from "yjs14/internals";
import * as encoding from "lib0/encoding";
import * as decoding from "lib0/decoding";

const here = dirname(fileURLToPath(import.meta.url));
const outPath = process.env.OUT || resolve(here, "..", "attribution-fixtures.json");
const toHex = (u8) => Buffer.from(u8).toString("hex");
const fromHex = (h) => new Uint8Array(Buffer.from(h, "hex"));
const attempt = (f) => {
  try {
    return f();
  } catch (e) {
    return { err: String(e && e.message) || "error" };
  }
};

// Values as descriptors both sides build: "num" is a JavaScript number
// (Go builds a float64), "int" one Go builds as an int64.
const val = (d) => {
  switch (d.t) {
    case "num":
      return typeof d.v === "string" ? { "-0": -0, NaN: NaN, Inf: Infinity, "-Inf": -Infinity }[d.v] : d.v;
    case "int":
    case "str":
    case "bool":
      return d.v;
    case "null":
      return null;
    case "undef":
      return undefined;
    case "bigint":
      return BigInt(d.v);
    case "bytes":
      return fromHex(d.v);
    case "arr":
      return d.v.map(val);
    case "obj": {
      const o = {};
      for (const [k, v] of d.v) o[k] = val(v);
      return o;
    }
  }
  throw new Error("descriptor " + JSON.stringify(d));
};

const encSet = (s, v2) => {
  const e = v2 ? new I.IdSetEncoderV2() : new I.IdSetEncoderV1();
  I.writeIdSet(e, s);
  return e.toUint8Array();
};
const decSet = (bytes, v2) => I.readIdSet(v2 ? new I.DSDecoderV2(decoding.createDecoder(bytes)) : new I.DSDecoderV1(decoding.createDecoder(bytes)));

// Script interpreter. Objects live in env by id; attributes are labelled
// by the id of the attr op that built them.
const run = (ops) => {
  const env = new Map();
  const label = new Map();
  // A decoded attribute is a new object: labelled by the attr op with the
  // same fingerprint, primed.
  const byHash = new Map();
  const attrLabel = (a) => (label.has(a) ? label.get(a) : (byHash.get(a.hash()) ?? "?") + "'");
  const setRanges = (s) => {
    const out = [];
    s.clients.forEach((r, c) => out.push([c, r.getIds().map((x) => [x.clock, x.len])]));
    return out;
  };
  const mapRanges = (m) => {
    const out = [];
    m.clients.forEach((r, c) => out.push([c, r.getIds().map((x) => [x.clock, x.len, x.attrs.map(attrLabel)])]));
    return out;
  };
  const results = [];
  for (const op of ops) {
    switch (op.op) {
      case "attr": {
        const a = I.createAttributionItem(op.name, val(op.value));
        env.set(op.id, a);
        label.set(a, op.id);
        if (!byHash.has(a.hash())) byHash.set(a.hash(), op.id);
        break;
      }
      case "set":
        env.set(op.id, I.createIdSet());
        break;
      case "map":
        env.set(op.id, I.createIdMap());
        break;
      case "add":
        env.get(op.id).add(op.c, op.k, op.n);
        break;
      case "madd":
        env.get(op.id).add(op.c, op.k, op.n, op.a.map((x) => env.get(x)));
        break;
      case "del":
      case "mdel":
        env.get(op.id).delete(op.c, op.k, op.n);
        break;
      case "fromSet":
        env.set(op.id, I.createIdMapFromIdSet(env.get(op.set), op.a.map((x) => env.get(x))));
        break;
      case "mergeSets":
        env.set(op.id, I.mergeIdSets(op.of.map((x) => env.get(x))));
        break;
      case "mergeMaps":
        env.set(op.id, I.mergeIdMaps(op.of.map((x) => env.get(x))));
        break;
      case "insertSet":
        I.insertIntoIdSet(env.get(op.dest), env.get(op.src));
        break;
      case "insertMap":
        I.insertIntoIdMap(env.get(op.dest), env.get(op.src));
        break;
      case "diffSet":
        env.set(op.id, I.diffIdSet(env.get(op.set), env.get(op.ex)));
        break;
      case "diffMap":
        env.set(op.id, I.diffIdMap(env.get(op.map), env.get(op.ex)));
        break;
      case "isectSet":
      case "isectMap":
        env.set(op.id, I.intersectSets(env.get(op.a), env.get(op.b)));
        break;
      case "decV1":
        env.set(op.id, decSet(fromHex(op.hex), false));
        break;
      case "decMap":
        env.set(op.id, I.decodeIdMap(fromHex(op.hex)));
        break;
      case "redecodeMap":
        env.set(op.id, I.decodeIdMap(I.encodeIdMap(env.get(op.src))));
        break;
      case "check": {
        const o = env.get(op.id);
        if (o instanceof I.IdSet) {
          results.push({
            v1: toHex(encSet(o, false)),
            v2: attempt(() => toHex(encSet(o, true))),
            ranges: setRanges(o),
          });
        } else {
          results.push({ bytes: toHex(I.encodeIdMap(o)), ranges: mapRanges(o) });
        }
        break;
      }
      case "slice": {
        const o = env.get(op.id);
        const sl = o.slice(op.c, op.k, op.n);
        results.push({
          slice: o instanceof I.IdSet ? sl.map((x) => [x.clock, x.len, x.exists]) : sl.map((x) => [x.clock, x.len, x.attrs == null ? null : x.attrs.map(attrLabel)]),
        });
        break;
      }
      case "has":
        results.push({ has: env.get(op.id).has(op.c, op.k) });
        break;
      case "equal":
        results.push({ equal: I.equalIdSets(env.get(op.a), env.get(op.b)) });
        break;
      default:
        throw new Error("op " + op.op);
    }
  }
  return results;
};

const scripts = [];
const script = (name, ops) => scripts.push({ name, ops, results: run(ops) });

const S = (v) => ({ t: "str", v });
const N = (v) => ({ t: "num", v });

// Named scripts: each quirk of the plan.
script("IdSet: out of order, overlapping, touching, zero-length add", [
  { op: "set", id: "s" },
  { op: "add", id: "s", c: 1, k: 10, n: 2 },
  { op: "add", id: "s", c: 1, k: 0, n: 3 },
  { op: "add", id: "s", c: 1, k: 3, n: 2 },
  { op: "add", id: "s", c: 1, k: 11, n: 4 },
  { op: "add", id: "s", c: 1, k: 20, n: 0 },
  { op: "add", id: "s", c: 7, k: 5, n: 1 },
  { op: "add", id: "s", c: 2 ** 40, k: 2 ** 33, n: 2 },
  { op: "check", id: "s" },
  { op: "add", id: "s", c: 1, k: 15, n: 1 },
  { op: "check", id: "s" },
  { op: "slice", id: "s", c: 1, k: 2, n: 15 },
  { op: "slice", id: "s", c: 1, k: 4, n: 0 },
  { op: "slice", id: "s", c: 9, k: 0, n: 3 },
  { op: "has", id: "s", c: 1, k: 14 },
  { op: "has", id: "s", c: 1, k: 16 },
]);
script("IdSet: delete inside, across and of the only range", [
  { op: "set", id: "s" },
  { op: "add", id: "s", c: 1, k: 0, n: 10 },
  { op: "add", id: "s", c: 1, k: 20, n: 5 },
  { op: "add", id: "s", c: 2, k: 0, n: 3 },
  { op: "del", id: "s", c: 1, k: 3, n: 2 },
  { op: "check", id: "s" },
  { op: "del", id: "s", c: 1, k: 8, n: 14 },
  { op: "check", id: "s" },
  { op: "del", id: "s", c: 2, k: 0, n: 3 },
  { op: "check", id: "s" },
]);
script("IdSet: merge, insert of an unsorted source, diff, intersect, equal", [
  { op: "set", id: "a" },
  { op: "add", id: "a", c: 1, k: 0, n: 5 },
  { op: "add", id: "a", c: 2, k: 4, n: 2 },
  { op: "set", id: "b" },
  { op: "add", id: "b", c: 1, k: 8, n: 2 },
  { op: "add", id: "b", c: 1, k: 3, n: 3 },
  { op: "add", id: "b", c: 3, k: 0, n: 1 },
  { op: "mergeSets", id: "m", of: ["a", "b"] },
  { op: "check", id: "m" },
  { op: "set", id: "d" },
  { op: "insertSet", dest: "d", src: "b" },
  { op: "check", id: "d" },
  { op: "insertSet", dest: "a", src: "b" },
  { op: "check", id: "a" },
  { op: "diffSet", id: "x", set: "m", ex: "b" },
  { op: "check", id: "x" },
  { op: "isectSet", id: "y", a: "m", b: "b" },
  { op: "check", id: "y" },
  { op: "equal", a: "m", b: "a" },
  { op: "equal", a: "x", b: "y" },
]);
script("IdMap: [a,b] next to [b,a], equal starts in insertion order", [
  { op: "attr", id: "a", name: "insert", value: S("alice") },
  { op: "attr", id: "b", name: "insertedAt", value: N(1700000000000) },
  { op: "map", id: "m" },
  { op: "madd", id: "m", c: 1, k: 0, n: 2, a: ["a", "b"] },
  { op: "madd", id: "m", c: 1, k: 2, n: 2, a: ["b", "a"] },
  { op: "check", id: "m" },
  { op: "map", id: "n" },
  { op: "madd", id: "n", c: 1, k: 0, n: 4, a: ["a"] },
  { op: "madd", id: "n", c: 1, k: 0, n: 2, a: ["b"] },
  { op: "madd", id: "n", c: 1, k: 1, n: 5, a: ["b"] },
  { op: "check", id: "n" },
  { op: "slice", id: "n", c: 1, k: 0, n: 9 },
  { op: "slice", id: "n", c: 1, k: 3, n: 0 },
]);
script("IdMap: equal-content attributes from separate maps merge into one", [
  { op: "attr", id: "a1", name: "insert", value: S("alice") },
  { op: "attr", id: "a2", name: "insert", value: S("alice") },
  { op: "attr", id: "t", name: "insertedAt", value: N(3) },
  { op: "attr", id: "t2", name: "insertedAt", value: { t: "int", v: 3 } },
  { op: "map", id: "x" },
  { op: "madd", id: "x", c: 1, k: 0, n: 3, a: ["a1", "t"] },
  { op: "map", id: "y" },
  { op: "madd", id: "y", c: 1, k: 3, n: 3, a: ["a2", "t2"] },
  { op: "madd", id: "y", c: 2, k: 0, n: 1, a: ["a2", "a2"] },
  { op: "mergeMaps", id: "m", of: ["x", "y"] },
  { op: "check", id: "m" },
  { op: "madd", id: "x", c: 1, k: 3, n: 1, a: ["a2"] },
  { op: "check", id: "x" },
]);
script("IdMap: fromSet drops repeats, insert keeps foreign attributes, A∩A doubles, diff by ID", [
  { op: "attr", id: "a", name: "insert", value: S("alice") },
  { op: "attr", id: "b", name: "insert", value: S("bob") },
  { op: "attr", id: "h", name: "_hidden", value: { t: "bool", v: true } },
  { op: "set", id: "s" },
  { op: "add", id: "s", c: 1, k: 0, n: 4 },
  { op: "add", id: "s", c: 5, k: 2, n: 2 },
  { op: "fromSet", id: "m", set: "s", a: ["a", "a", "h"] },
  { op: "check", id: "m" },
  { op: "map", id: "o" },
  { op: "madd", id: "o", c: 1, k: 2, n: 4, a: ["b"] },
  { op: "insertMap", dest: "m", src: "o" },
  { op: "check", id: "m" },
  { op: "isectMap", id: "aa", a: "m", b: "m" },
  { op: "check", id: "aa" },
  { op: "isectMap", id: "as", a: "m", b: "s" },
  { op: "check", id: "as" },
  { op: "isectSet", id: "sa", a: "s", b: "m" },
  { op: "check", id: "sa" },
  { op: "diffMap", id: "d", map: "m", ex: "o" },
  { op: "check", id: "d" },
  { op: "madd", id: "d", c: 9, k: 0, n: 1, a: ["b"] },
  { op: "check", id: "d" },
  { op: "mdel", id: "m", c: 1, k: 1, n: 2 },
  { op: "check", id: "m" },
]);
script("IdMap: values of every type, decoded and written back", [
  { op: "attr", id: "n1", name: "v", value: N(2 ** 31 - 1) },
  { op: "attr", id: "n2", name: "v", value: N(2 ** 31) },
  { op: "attr", id: "n3", name: "v", value: N(-(2 ** 31)) },
  { op: "attr", id: "n4", name: "v", value: N(0.5) },
  { op: "attr", id: "n5", name: "v", value: N(0.1) },
  { op: "attr", id: "n6", name: "v", value: N("-0") },
  { op: "attr", id: "n7", name: "v", value: N(2 ** 40) },
  { op: "attr", id: "n8", name: "v", value: N("Inf") },
  { op: "attr", id: "b", name: "v", value: { t: "bigint", v: "-9007199254740993" } },
  { op: "attr", id: "u", name: "v", value: { t: "undef" } },
  { op: "attr", id: "z", name: "v", value: { t: "null" } },
  { op: "attr", id: "y", name: "v", value: { t: "bytes", v: "00ff10" } },
  { op: "attr", id: "o", name: "w", value: { t: "obj", v: [["a", N(1)], ["b", { t: "arr", v: [S("x"), { t: "bool", v: false }] }]] } },
  { op: "attr", id: "e", name: "", value: S("") },
  { op: "map", id: "m" },
  { op: "madd", id: "m", c: 3, k: 0, n: 1, a: ["n1", "n2", "n3", "n4"] },
  { op: "madd", id: "m", c: 3, k: 1, n: 1, a: ["n5", "n6", "n7", "n8"] },
  { op: "madd", id: "m", c: 1, k: 0, n: 1, a: ["b", "u", "z", "y", "o", "e"] },
  { op: "check", id: "m" },
  { op: "redecodeMap", id: "r", src: "m" },
  { op: "check", id: "r" },
  { op: "attr", id: "n6b", name: "v", value: N("-0") },
  { op: "madd", id: "r", c: 4, k: 0, n: 1, a: ["n6b", "n1"] },
  { op: "check", id: "r" },
]);
script("IdSet: decoded V1 with zero-length ranges, inserted before it is read", [
  { op: "decV1", id: "z", hex: toHex((() => { const e = encoding.createEncoder(); encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 4); encoding.writeVarUint(e, 2); encoding.writeVarUint(e, 5); encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 2); return encoding.toUint8Array(e); })()) },
  { op: "set", id: "d" },
  { op: "insertSet", dest: "d", src: "z" },
  { op: "check", id: "d" },
  { op: "check", id: "z" },
]);

// Random scripts.
let seed = 0x5eed1234;
const rnd = () => {
  seed |= 0;
  seed = (seed + 0x6d2b79f5) | 0;
  let t = Math.imul(seed ^ (seed >>> 15), 1 | seed);
  t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
  return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
};
const pick = (xs) => xs[Math.floor(rnd() * xs.length)];
const int = (n) => Math.floor(rnd() * n);
const clients = [1, 2, 3, 2 ** 32 + 1];
const attrValues = [S("alice"), S("bob"), N(1), N(2.5), { t: "int", v: 7 }, { t: "bool", v: true }];
const attrNames = ["insert", "delete", "insertedAt", "_x"];
for (let s = 0; s < 300; s++) {
  const ops = [];
  const attrs = [];
  for (let i = 0; i < 4; i++) {
    const id = `a${i}`;
    attrs.push(id);
    ops.push({ op: "attr", id, name: pick(attrNames), value: pick(attrValues) });
  }
  const sets = [];
  const maps = [];
  const fresh = (kind) => {
    const id = `${kind}${sets.length + maps.length}`;
    (kind === "s" ? sets : maps).push(id);
    return id;
  };
  ops.push({ op: "set", id: fresh("s") });
  ops.push({ op: "map", id: fresh("m") });
  const n = 8 + int(16);
  for (let i = 0; i < n; i++) {
    const r = rnd();
    const c = pick(clients);
    const k = int(30);
    const len = int(7);
    const someAttrs = () => Array.from({ length: int(3) }, () => pick(attrs));
    if (r < 0.25) ops.push({ op: "add", id: pick(sets), c, k, n: len });
    else if (r < 0.5) ops.push({ op: "madd", id: pick(maps), c, k, n: len, a: someAttrs() });
    else if (r < 0.55) ops.push({ op: "del", id: pick(sets), c, k, n: len });
    else if (r < 0.6) ops.push({ op: "mdel", id: pick(maps), c, k, n: len });
    else if (r < 0.65) { const of = [pick(sets), pick(sets)]; ops.push({ op: "mergeSets", id: fresh("s"), of }); }
    else if (r < 0.7) { const of = [pick(maps), pick(maps)]; ops.push({ op: "mergeMaps", id: fresh("m"), of }); }
    // Not into itself: yjs's appendTo then pushes onto the array it reads
    // until the array is too long.
    else if (r < 0.74) { const dest = pick(sets), src = pick(sets); if (dest !== src) ops.push({ op: "insertSet", dest, src }); }
    else if (r < 0.78) { const dest = pick(maps), src = pick(maps); if (dest !== src) ops.push({ op: "insertMap", dest, src }); }
    else if (r < 0.82) { const set = pick(sets), ex = pick([...sets, ...maps]); ops.push({ op: "diffSet", id: fresh("s"), set, ex }); }
    else if (r < 0.86) { const map = pick(maps), ex = pick([...sets, ...maps]); ops.push({ op: "diffMap", id: fresh("m"), map, ex }); }
    else if (r < 0.89) { const a = pick(sets), b = pick([...sets, ...maps]); ops.push({ op: "isectSet", id: fresh("s"), a, b }); }
    else if (r < 0.92) { const a = pick(maps), b = pick([...sets, ...maps]); ops.push({ op: "isectMap", id: fresh("m"), a, b }); }
    else if (r < 0.94) { const set = pick(sets), a = someAttrs(); ops.push({ op: "fromSet", id: fresh("m"), set, a }); }
    else if (r < 0.96) { const src = pick(maps); ops.push({ op: "redecodeMap", id: fresh("m"), src }); }
    else ops.push({ op: "slice", id: pick([...sets, ...maps]), c, k, n: len });
    if (rnd() < 0.3) ops.push({ op: "check", id: pick([...sets, ...maps]) });
  }
  for (const id of [...sets, ...maps]) ops.push({ op: "check", id });
  script(`random ${s}`, ops);
}

// Decoding: what yjs reads and writes back.
const decode = [];
const w = (f) => {
  const e = encoding.createEncoder();
  f(e);
  return encoding.toUint8Array(e);
};
const decodeCase = (name, kind, bytes, extra = {}) => {
  const r = attempt(() => {
    if (kind === "map") {
      const m = I.decodeIdMap(bytes);
      return { out: toHex(I.encodeIdMap(m)), ranges: (() => { const o = []; m.clients.forEach((rr, c) => o.push([c, rr.getIds().map((x) => [x.clock, x.len, x.attrs.map((a) => (a === undefined ? null : a.name))])])); return o; })() };
    }
    const s = decSet(bytes, kind === "setV2");
    return { v1: toHex(encSet(s, false)), v2: attempt(() => toHex(encSet(s, true))) };
  });
  decode.push({ name, kind, input: toHex(bytes), ...extra, ...r });
};
{
  const m = I.createIdMap();
  const a = I.createAttributionItem("insert", "alice");
  m.add(1, 0, 3, [a]);
  m.add(1, 5, 2, [a, I.createAttributionItem("insertedAt", 17)]);
  m.add(2 ** 33, 1, 1, [I.createAttributionItem("insert", { b: 1, a: [2, "x"], 1: null })]);
  decodeCase("canonical encodeIdMap", "map", I.encodeIdMap(m));
  decodeCase("trailing bytes", "map", new Uint8Array([...I.encodeIdMap(m), 1, 2, 3]));
  decodeCase("truncated", "map", I.encodeIdMap(m).slice(0, 9));
}
// Hand-written IdMap bytes (V2 delete-set encoding of clocks and lengths).
decodeCase("a repeated definition, a repeated client, a client without ranges", "map", w((e) => {
  encoding.writeVarUint(e, 4); // clients
  encoding.writeVarUint(e, 1); // client 1
  encoding.writeVarUint(e, 1); // one range
  encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 1); // clock 0, len 2
  encoding.writeVarUint(e, 2); // two attrs
  encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 0); encoding.writeVarString(e, "insert"); encoding.writeAny(e, "alice");
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 0); encoding.writeAny(e, "alice"); // same content, new definition
  encoding.writeVarUint(e, 0); // client 1 again: replaces
  encoding.writeVarUint(e, 1);
  encoding.writeVarUint(e, 4); encoding.writeVarUint(e, 0);
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 1);
  encoding.writeVarUint(e, 2); // client 3, no ranges
  encoding.writeVarUint(e, 0);
  encoding.writeVarUint(e, 1); // client 4
  encoding.writeVarUint(e, 2);
  encoding.writeVarUint(e, 3); encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 0);
  encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 0); // a range with no attrs
}));
decodeCase("an attribute ID past the next one", "map", w((e) => {
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 1);
  encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 0);
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 2); encoding.writeVarUint(e, 0); encoding.writeVarString(e, "x"); encoding.writeAny(e, 1);
}), { goErr: true });
decodeCase("a name ID past the next one", "map", w((e) => {
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 1);
  encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 0);
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 3); encoding.writeVarString(e, "x"); encoding.writeAny(e, 1);
}), { goErr: true });
decodeCase("an object value with keys out of order and an index key", "map", w((e) => {
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 1);
  encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 0);
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 0); encoding.writeVarString(e, "o");
  encoding.writeAny(e, { z: 1, b: { y: 2, a: 3 }, 7: "seven" });
}));
decodeCase("a float32 tag holding an integer", "map", w((e) => {
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 1);
  encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 0);
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 0); encoding.writeVarString(e, "n");
  encoding.write(e, 124); encoding.writeFloat32(e, 3);
}));
const setBytes = (sections) => w((e) => {
  encoding.writeVarUint(e, sections.length);
  for (const [c, ranges] of sections) {
    encoding.writeVarUint(e, c);
    encoding.writeVarUint(e, ranges.length);
    for (const [k, n] of ranges) { encoding.writeVarUint(e, k); encoding.writeVarUint(e, n); }
  }
});
decodeCase("IdSet V1: a repeated client, an empty client, zero-length ranges", "setV1", setBytes([[1, [[0, 2], [5, 0]]], [2, []], [1, [[9, 1], [3, 3]]], [4, [[7, 0]]]]));
decodeCase("IdSet V1: truncated", "setV1", setBytes([[1, [[0, 2], [5, 1]]]]).slice(0, 4));
decodeCase("IdSet V2: repeated client", "setV2", setBytes([[1, [[0, 1], [2, 0]]], [3, [[1, 1]]], [1, [[4, 0]]]]));

// A map read with two definitions of one fact hands out the last one:
// an equal attribute added after takes its ID.
script("IdMap: decoded repeated definitions, then an equal attribute added", [
  { op: "decMap", id: "m", hex: decode.find((c) => c.name.startsWith("a repeated definition")).input },
  { op: "attr", id: "a", name: "insert", value: S("alice") },
  { op: "madd", id: "m", c: 9, k: 0, n: 1, a: ["a"] },
  { op: "madd", id: "m", c: 1, k: 0, n: 1, a: ["a"] },
  { op: "check", id: "m" },
]);

// readUpdateIdRanges.
const updates = [];
const idsOf = (r) => ({
  inserts: { v1: toHex(encSet(r.inserts, false)), clients: (() => { const o = []; r.inserts.clients.forEach((x, c) => o.push([c, x.getIds().map((y) => [y.clock, y.len])])); return o; })() },
  deletes: { v1: toHex(encSet(r.deletes, false)), clients: (() => { const o = []; r.deletes.clients.forEach((x, c) => o.push([c, x.getIds().map((y) => [y.clock, y.len])])); return o; })() },
});
const updateCase = (name, v1) => {
  updates.push({ name, v2: false, update: toHex(v1), ...attempt(() => idsOf(I.readUpdateIdRanges(v1))) });
  const v2 = attempt(() => Y.convertUpdateFormatV1ToV2(v1));
  if (v2 instanceof Uint8Array) updates.push({ name: name + " (V2)", v2: true, update: toHex(v2), ...attempt(() => idsOf(I.readUpdateIdRangesV2(v2))) });
};
{
  const d1 = new Y.Doc({ gc: true });
  d1.clientID = 1;
  const d2 = new Y.Doc({ gc: true });
  d2.clientID = 2;
  d1.get("t", Y.Text).insert(0, "hello");
  Y.applyUpdate(d2, Y.encodeStateAsUpdate(d1));
  d2.get("t", Y.Text).insert(5, " world");
  d2.get("t", Y.Text).delete(1, 3);
  Y.applyUpdate(d1, Y.encodeStateAsUpdate(d2));
  updateCase("two clients, text with deletes", Y.encodeStateAsUpdate(d1));
  const arr = d1.get("a", Y.Array);
  const inner = new Y.Map();
  arr.insert(0, [inner]);
  inner.set("k", "v");
  inner.set("j", "w");
  arr.delete(0, 1);
  updateCase("a deleted map garbage-collected (GC structs)", Y.encodeStateAsUpdate(d1));
  const u1 = (() => { const d = new Y.Doc(); d.clientID = 9; let u; d.on("update", (x) => { u = u ? Y.mergeUpdates([u, x]) : x; }); d.get("t", Y.Text).insert(0, "ab"); return u; })();
  const d3 = new Y.Doc();
  d3.clientID = 9;
  const ups = [];
  d3.on("update", (x) => ups.push(x));
  const t3 = d3.get("t", Y.Text);
  t3.insert(0, "a");
  t3.insert(1, "b");
  t3.insert(2, "c");
  t3.insert(3, "d");
  updateCase("merged updates with a gap (Skip between)", Y.mergeUpdates([ups[0], ups[2]]));
  updateCase("merged updates with gaps (Skip between, twice)", Y.mergeUpdates([ups[0], ups[2], ups[3].length ? ups[3] : u1]));
}
// Hand-written V1 updates.
const strItem = (e, s) => { encoding.writeUint8(e, 4); encoding.writeVarUint(e, 1); encoding.writeVarString(e, "t"); encoding.writeVarString(e, s); };
updateCase("Item-GC-Item, leading and trailing Skips, repeated delete sections", w((e) => {
  encoding.writeVarUint(e, 2); // two client sections
  encoding.writeVarUint(e, 5); encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 0);
  encoding.writeUint8(e, 10); encoding.writeVarUint(e, 2); // Skip first
  strItem(e, "ab");
  encoding.writeUint8(e, 0); encoding.writeVarUint(e, 3); // GC
  strItem(e, "c");
  encoding.writeUint8(e, 10); encoding.writeVarUint(e, 4); // Skip last
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 2); encoding.writeVarUint(e, 7);
  encoding.writeUint8(e, 0); encoding.writeVarUint(e, 0); // a zero-length GC
  // delete set: client 1 twice (the second replaces), client 3 empty, a zero-length range
  encoding.writeVarUint(e, 4);
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 2); encoding.writeVarUint(e, 0); encoding.writeVarUint(e, 2); encoding.writeVarUint(e, 6); encoding.writeVarUint(e, 1);
  encoding.writeVarUint(e, 3); encoding.writeVarUint(e, 0);
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 9); encoding.writeVarUint(e, 2);
  encoding.writeVarUint(e, 8); encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 4); encoding.writeVarUint(e, 0);
}));
updateCase("only a GC struct", w((e) => {
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 3); encoding.writeVarUint(e, 4);
  encoding.writeUint8(e, 0); encoding.writeVarUint(e, 6);
  encoding.writeVarUint(e, 0);
}));
updateCase("one client in two sections that touch", w((e) => {
  encoding.writeVarUint(e, 2);
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 4); encoding.writeVarUint(e, 0); strItem(e, "xy");
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 4); encoding.writeVarUint(e, 2); strItem(e, "z");
  encoding.writeVarUint(e, 0);
}));
updateCase("no delete set (truncated)", w((e) => {
  encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 1); encoding.writeVarUint(e, 3); encoding.writeVarUint(e, 0); strItem(e, "q");
}));

// Updates ygo refuses where yjs reads them (as the core's update utilities
// do): legacy ContentJSON, and a V2 string column cut inside a surrogate
// pair. yjs's result is recorded; the Go test requires an error.
updates.push({ name: "legacy ContentJSON (yjs reads it, ygo refuses)", v2: false, goErr: true, update: "010101000201016101013000", ...attempt(() => idsOf(I.readUpdateIdRanges(fromHex("010101000201016101013000")))) });
{
  const d = new Y.Doc();
  d.clientID = 5;
  d.get("\ud83d", Y.Text).insert(0, "\ude00");
  const u = Y.encodeStateAsUpdateV2(d);
  updates.push({ name: "a V2 string column cut inside a surrogate pair (yjs reads it, ygo refuses)", v2: true, goErr: true, update: toHex(u), ...attempt(() => idsOf(I.readUpdateIdRangesV2(u))) });
}
// A V2 update written directly, not converted from V1 (a conversion
// already merges a client's sections): a client's delete sections
// repeated, the last one empty.
{
  const e = new I.UpdateEncoderV2();
  encoding.writeVarUint(e.restEncoder, 0);
  const sections = [[1, [[0, 2], [5, 1]]], [2, [[3, 1]]], [1, [[9, 2], [20, 1]]], [3, [[1, 1]]], [1, []]];
  encoding.writeVarUint(e.restEncoder, sections.length);
  for (const [c, ranges] of sections) {
    e.resetIdSetCurVal();
    encoding.writeVarUint(e.restEncoder, c);
    encoding.writeVarUint(e.restEncoder, ranges.length);
    for (const [k, n] of ranges) {
      e.writeIdSetClock(k);
      e.writeIdSetLen(n);
    }
  }
  const u = e.toUint8Array();
  updates.push({ name: "V2 written directly: repeated delete sections, the last empty", v2: true, update: toHex(u), ...attempt(() => idsOf(I.readUpdateIdRangesV2(u))) });
}

// Document ID sets.
const docs = [];
{
  const d = new Y.Doc({ gc: true });
  d.clientID = 11;
  const t = d.get("t", Y.Text);
  t.insert(0, "abcdefgh");
  t.delete(2, 3);
  const e = new Y.Doc();
  e.clientID = 12;
  Y.applyUpdate(e, Y.encodeStateAsUpdate(d));
  e.get("t", Y.Text).insert(1, "XY");
  e.get("t", Y.Text).delete(0, 1);
  const arr = e.get("a", Y.Array);
  const m = new Y.Map();
  arr.insert(0, [m, "x"]);
  m.set("k", 1);
  arr.delete(0, 1);
  Y.applyUpdate(d, Y.encodeStateAsUpdate(e));
  for (const [name, doc] of [["edited with GC", d], ["the other side", e]]) {
    const ranges = (s) => { const o = []; s.clients.forEach((x, c) => o.push([c, x.getIds().map((y) => [y.clock, y.len])])); return o; };
    docs.push({
      name,
      update: toHex(Y.encodeStateAsUpdate(doc)),
      insertsAll: ranges(I.createInsertSetFromStructStore(doc.store, false)),
      insertsLive: ranges(I.createInsertSetFromStructStore(doc.store, true)),
      deletes: ranges(I.createDeleteSetFromStructStore(doc.store)),
    });
  }
}

// Fingerprints.
const fingerprints = [];
const fp = (name, d) => {
  const a = I.createAttributionItem(name, val(d));
  const e = encoding.createEncoder();
  encoding.writeAny(e, a.val);
  fingerprints.push({ name, value: d, valueBytes: toHex(encoding.toUint8Array(e)), hash: a.hash() });
};
for (const d of [S("alice"), S(""), S("ü€😀"), N(0), N(3), N(-3), N(2 ** 31 - 1), N(2 ** 31), N(-(2 ** 31 - 1)), N(-(2 ** 31)), N(0.5), N(0.1), N(1e300), N("-0"), N("NaN"), N("Inf"), N("-Inf"), N(2 ** 53), { t: "int", v: 42 },
  { t: "bigint", v: "123" }, { t: "bool", v: true }, { t: "bool", v: false }, { t: "null" }, { t: "undef" }, { t: "bytes", v: "" }, { t: "bytes", v: "deadbeef" },
  { t: "arr", v: [] }, { t: "arr", v: [N(1), S("a"), { t: "arr", v: [N(2.5)] }] }, { t: "obj", v: [] }, { t: "obj", v: [["a", N(1)], ["b", N(2)]] }, { t: "obj", v: [["b", N(2)], ["a", N(1)]] }, { t: "obj", v: [["x", { t: "obj", v: [["1", S("one")], ["0", S("zero")]] }]] }]) {
  fp("insert", d);
}
fp("insertedAt", N(1700000000000));
fp("_meta", S("x"));

// Projections.
const projections = [];
const proj = (attrs, deleted) => {
  const items = attrs.map(([n, d]) => I.createAttributionItem(n, val(d)));
  projections.push({ attrs, deleted, out: I.createAttributionFromAttributionItems(items, deleted) });
};
proj([["insert", S("alice")], ["insertedAt", N(5)]], false);
proj([["insert", S("alice")], ["insert", S("bob")], ["delete", S("carol")]], false);
proj([["delete", S("carol")], ["deletedAt", N(9)], ["_hidden", S("x")], ["x", S("first")], ["x", S("last")], ["", N(1)]], true);
proj([], false);
proj([], true);

const fixtures = { generator: "gen-attribution.mjs (yjs 14.0.0-16, lib0 " + JSON.parse((await import("node:fs")).readFileSync(resolve(here, "node_modules/lib0/package.json"), "utf8")).version + ")", scripts, decode, updates, docs, fingerprints, projections };
writeFileSync(outPath, JSON.stringify(fixtures, (k, v) => (typeof v === "bigint" ? v.toString() : v), 1) + "\n");
console.log(`wrote ${scripts.length} scripts, ${decode.length} decode, ${updates.length} update, ${docs.length} doc, ${fingerprints.length} fingerprint and ${projections.length} projection cases to ${outPath}`);
