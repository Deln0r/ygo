// Generates testdata/typed-attrs-fixtures.json: documents built in yjs
// 13.6.33 from an op list that the Go test replays through ygo's API.
//
// Covers what v1.64.0 changes:
//   - a Uint8Array value goes in its own ContentBinary item (typeMapSet,
//     typeListInsertGenericsAfter), not in a ContentAny;
//   - XmlElement attributes of any type (setAttribute, getAttribute,
//     getAttributes, hasAttribute);
//   - toString of XML types: typed attribute values as JS strings, keys
//     sorted by UTF-16 code units, XmlText rendered with format tags.
//
// Each scenario records the ops (values tagged so that undefined, -0, NaN,
// Infinity, BigInt and bytes survive JSON), yjs's V1 and V2 state updates
// (V1 is null when JSON.stringify throws on a BigInt), every map value,
// every element's attributes and hasAttribute answers, and the toString of
// every XML root.
//
// Objects use sorted keys: a Go map is written in sorted order.
//
// Run: node gen-typed-attrs.mjs (after npm install in this directory).
import { writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, resolve } from "node:path";
import * as Y from "yjs";

const here = dirname(fileURLToPath(import.meta.url));
const outPath = resolve(here, "..", "typed-attrs-fixtures.json");
const toHex = (u8) => Array.from(u8, (b) => b.toString(16).padStart(2, "0")).join("");

function tag(v) {
  if (v === undefined) return { $: "undefined" };
  if (v === null) return null;
  if (typeof v === "bigint") return { $: "bigint", v: v.toString() };
  if (typeof v === "number") return { $: "number", v: Object.is(v, -0) ? "-0" : String(v) };
  if (typeof v === "string" || typeof v === "boolean") return v;
  // ArrayBuffer.isView and Array.isArray look at the value itself: an
  // object whose prototype a __proto__ attribute set to bytes or an array
  // passes instanceof, and is tagged as the object it is.
  if (ArrayBuffer.isView(v)) return { $: "bytes", v: toHex(v) };
  if (Array.isArray(v)) return { $: "array", v: v.map(tag) };
  if (v instanceof Y.Doc) return { $: "doc", v: v.guid };
  if (Object.prototype.hasOwnProperty.call(v, "_item") && v instanceof Y.AbstractType) return { $: "type", v: v.constructor.name };
  if (typeof v === "object") {
    // No prototype, so an own "__proto__" key stays a key.
    const o = Object.create(null);
    for (const k of Object.keys(v)) o[k] = tag(v[k]);
    return { $: "object", v: o };
  }
  throw new Error(`cannot tag ${typeof v}`);
}

function at(doc, root, path) {
  let node = doc.getXmlFragment(root);
  for (const i of path) node = node.get(i);
  return node;
}

// apply runs one op in its own transaction, as the Go replay does.
function apply(doc, op) {
  switch (op.op) {
    case "mapSet": doc.getMap(op.root).set(op.key, op.value); break;
    case "mapDelete": doc.getMap(op.root).delete(op.key); break;
    case "arrayInsert": doc.getArray(op.root).insert(op.index, op.values); break;
    case "arrayPush": doc.getArray(op.root).push(op.values); break;
    case "arrayDelete": doc.getArray(op.root).delete(op.index, op.length); break;
    case "xmlElement": at(doc, op.root, op.path).insert(op.index, [new Y.XmlElement(op.tag)]); break;
    case "xmlText": at(doc, op.root, op.path).insert(op.index, [new Y.XmlText()]); break;
    case "setAttr": at(doc, op.root, op.path).setAttribute(op.key, op.value); break;
    case "removeAttr": at(doc, op.root, op.path).removeAttribute(op.key); break;
    case "textInsert": at(doc, op.root, op.path).insert(op.index, op.text, op.attrs ?? undefined); break;
    case "textFormat": at(doc, op.root, op.path).format(op.index, op.length, op.attrs); break;
    case "textEmbed": at(doc, op.root, op.path).insertEmbed(op.index, op.embed, op.attrs ?? undefined); break;
    // JS-only ops (scenarios with replay false): values ygo's setters do
    // not take, read back from yjs's bytes.
    case "setAttrElement": at(doc, op.root, op.path).setAttribute(op.key, new Y.XmlElement(op.tag)); break;
    case "setAttrDoc": at(doc, op.root, op.path).setAttribute(op.key, new Y.Doc({ guid: op.guid })); break;
    case "fragmentInsertAny": at(doc, op.root, op.path).insert(op.index, op.values); break;
    default: throw new Error(`unknown op ${op.op}`);
  }
}

function tagOp(op) {
  const out = { ...op };
  for (const k of ["value", "embed"]) if (k in op) out[k] = tag(op[k]);
  if ("values" in op) out.values = op.values.map(tag);
  if ("attrs" in op && op.attrs != null) out.attrs = tag(op.attrs);
  return out;
}

// elements walks every XmlElement under a root with its path.
function str(node) {
  try {
    return { to_string: node.toString() };
  } catch (e) {
    return { to_string: null, to_string_throws: String(e.message) };
  }
}

function elements(node, path, out) {
  node.toArray().forEach((child, i) => {
    if (child instanceof Y.XmlElement) {
      const attrs = child.getAttributes();
      out.push({
        path: [...path, i],
        attributes: tag(attrs),
        has: Object.fromEntries(Object.keys(attrs).map((k) => [k, child.hasAttribute(k)])),
        ...str(child),
      });
      elements(child, [...path, i], out);
    }
  });
  return out;
}

// capture builds the document and records what it holds. With decoded,
// the values and strings are those of a document read from the V2 bytes
// (what a peer holds) rather than of the one the ops built: lib0's readAny
// assigns object keys, so an own "__proto__" key of a value written from
// JSON.parse becomes a prototype in the reader.
function capture(name, ops, clientID = 7, replay = true, decoded = false) {
  const built = new Y.Doc();
  built.clientID = clientID;
  for (const op of ops) apply(built, op);
  let doc = built;
  if (decoded) {
    doc = new Y.Doc();
    Y.applyUpdateV2(doc, Y.encodeStateAsUpdateV2(built));
    for (const root of built.share.keys()) {
      const t = built.share.get(root);
      if (t instanceof Y.XmlFragment) doc.getXmlFragment(root);
      else if (t instanceof Y.Map) doc.getMap(root);
      else if (t instanceof Y.Array) doc.getArray(root);
    }
  }
  let v1 = null;
  try {
    v1 = toHex(Y.encodeStateAsUpdate(built));
  } catch (e) {
    if (!String(e).includes("BigInt")) throw e;
  }
  const maps = {}, xml = {};
  for (const [root, type] of doc.share) {
    if (type instanceof Y.Map || ops.some((o) => o.root === root && o.op.startsWith("map"))) {
      const m = doc.getMap(root);
      maps[root] = tag(Object.fromEntries(m.entries()));
    }
    if (ops.some((o) => o.root === root && (o.op.startsWith("xml") || o.op.startsWith("setAttr") || o.op.endsWith("Attr") || o.op.startsWith("text") || o.op.startsWith("fragment")))) {
      const f = doc.getXmlFragment(root);
      xml[root] = { ...str(f), elements: elements(f, [], []) };
    }
  }
  // V1 writes format values and embeds as JSON, so a document read from
  // it can hold other values than the one written (bytes become an
  // object): its V2 is recorded for the reader of V1.
  // (Not for a decoded scenario: there yjs's reader itself writes back
  // less than it read, the own "__proto__" key gone, where ygo keeps it.)
  let v2FromV1 = null;
  if (v1 !== null && !decoded) {
    const r = new Y.Doc();
    Y.applyUpdate(r, Y.encodeStateAsUpdate(built));
    v2FromV1 = toHex(Y.encodeStateAsUpdateV2(r));
  }
  // The toString of each XML root in documents yjs reads from each format:
  // V1 carries format values as JSON and V2 as lib0 Any, whose readers
  // build objects differently (an own "__proto__" key).
  const readers = {};
  for (const [fmt, bytes, read] of [["v1", v1 && Y.encodeStateAsUpdate(built), Y.applyUpdate], ["v2", Y.encodeStateAsUpdateV2(built), Y.applyUpdateV2]]) {
    if (!bytes) continue;
    const r = new Y.Doc();
    read(r, bytes);
    readers[fmt] = Object.fromEntries(Object.keys(xml).map((root) => [root, str(r.getXmlFragment(root)).to_string]));
  }
  return {
    name,
    client_id: clientID,
    replay,
    decoded,
    readers,
    ops: ops.map(tagOp),
    v1,
    v2: toHex(Y.encodeStateAsUpdateV2(built)),
    v2_from_v1: v2FromV1,
    maps,
    arrays: Object.fromEntries([...doc.share].filter(([r]) => ops.some((o) => o.root === r && o.op.startsWith("array")))
      .map(([r]) => [r, tag(doc.getArray(r).toArray())])),
    xml,
  };
}

const b = (...xs) => new Uint8Array(xs);
const big = new Uint8Array(16384).map((_, i) => (i * 31) & 0xff);

const fixtures = [];
const add = (name, ops, clientID, replay) => fixtures.push(capture(name, ops, clientID, replay));
const readOnly = (name, ops) => add(name, ops, 7, false);
const readOnlyDecoded = (name, ops) => fixtures.push(capture(name, ops, 7, false, true));

// Binary values (Б23).
add("map set bytes", [{ op: "mapSet", root: "m", key: "k", value: b(1, 2) }]);
add("map set empty bytes", [{ op: "mapSet", root: "m", key: "k", value: b() }]);
add("map set 16 KiB bytes", [{ op: "mapSet", root: "m", key: "k", value: big }]);
add("map bytes over a string and back", [
  { op: "mapSet", root: "m", key: "k", value: "x" },
  { op: "mapSet", root: "m", key: "k", value: b(3) },
  { op: "mapSet", root: "m", key: "k", value: "y" },
]);
add("map bytes then delete", [
  { op: "mapSet", root: "m", key: "k", value: b(9) },
  { op: "mapDelete", root: "m", key: "k" },
]);
add("map bytes nested in array and object stay Any", [
  { op: "mapSet", root: "m", key: "a", value: [b(1)] },
  { op: "mapSet", root: "m", key: "o", value: { x: b(2) } },
]);
add("array insert bytes alone", [{ op: "arrayInsert", root: "a", index: 0, values: [b(1, 2)] }]);
add("array insert any bytes any", [{ op: "arrayInsert", root: "a", index: 0, values: [1, b(1, 2), 2] }]);
add("array insert bytes bytes", [{ op: "arrayInsert", root: "a", index: 0, values: [b(1), b(2)] }]);
add("array insert any any bytes", [{ op: "arrayInsert", root: "a", index: 0, values: [1, 2, b(3)] }]);
add("array insert bytes any any", [{ op: "arrayInsert", root: "a", index: 0, values: [b(3), 1, 2] }]);
add("array insert bytes in the middle", [
  { op: "arrayInsert", root: "a", index: 0, values: [1, 2, 3] },
  { op: "arrayInsert", root: "a", index: 1, values: [b(7), "s"] },
]);
add("array insert bytes at the end", [
  { op: "arrayInsert", root: "a", index: 0, values: [1, 2] },
  { op: "arrayInsert", root: "a", index: 2, values: [b(7)] },
]);
add("array push bytes", [
  { op: "arrayPush", root: "a", values: [1] },
  { op: "arrayPush", root: "a", values: [b(5), 2] },
]);
add("array delete across bytes", [
  { op: "arrayInsert", root: "a", index: 0, values: [1, b(1), 2, b(2), 3] },
  { op: "arrayDelete", root: "a", index: 1, length: 3 },
]);
add("array nested bytes stay Any", [{ op: "arrayInsert", root: "a", index: 0, values: [[b(1)], { x: b(2) }] }]);

// Typed attributes.
const typed = {
  int: 2, negzero: -0, frac: 1.5, nan: NaN, inf: Infinity, neginf: -Infinity, e21: 1e21, two53: 2 ** 53,
  yes: true, no: false, nul: null, undef: undefined, str: "s", empty: "",
  arr: [1, "a", null, undefined, [2]], obj: { a: 1, b: { c: [1] }, u: undefined }, bytes: b(1, 2), bigint: 5n,
};
for (const [k, v] of Object.entries(typed)) {
  add(`attribute ${k}`, [
    { op: "xmlElement", root: "f", path: [], index: 0, tag: "h" },
    { op: "setAttr", root: "f", path: [0], key: "v", value: v },
  ]);
}
add("all typed attributes on one element", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "heading" },
  ...Object.entries(typed).filter(([k]) => k !== "bigint").map(([k, v]) => ({ op: "setAttr", root: "f", path: [0], key: k, value: v })),
]);
add("attribute string to number and back", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "h" },
  { op: "setAttr", root: "f", path: [0], key: "level", value: "1" },
  { op: "setAttr", root: "f", path: [0], key: "level", value: 2 },
  { op: "setAttr", root: "f", path: [0], key: "level", value: "3" },
]);
add("typed attribute removed", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "li" },
  { op: "setAttr", root: "f", path: [0], key: "checked", value: true },
  { op: "setAttr", root: "f", path: [0], key: "start", value: undefined },
  { op: "removeAttr", root: "f", path: [0], key: "checked" },
]);
add("BlockNote-like blocks", [
  { op: "xmlElement", root: "document-store", path: [], index: 0, tag: "blockGroup" },
  { op: "xmlElement", root: "document-store", path: [0], index: 0, tag: "blockContainer" },
  { op: "setAttr", root: "document-store", path: [0, 0], key: "id", value: "b1" },
  { op: "xmlElement", root: "document-store", path: [0, 0], index: 0, tag: "heading" },
  { op: "setAttr", root: "document-store", path: [0, 0, 0], key: "level", value: 2 },
  { op: "setAttr", root: "document-store", path: [0, 0, 0], key: "isToggleable", value: false },
  { op: "setAttr", root: "document-store", path: [0, 0, 0], key: "textAlignment", value: "left" },
  { op: "xmlText", root: "document-store", path: [0, 0, 0], index: 0 },
  { op: "textInsert", root: "document-store", path: [0, 0, 0, 0], index: 0, text: "Title" },
  { op: "xmlElement", root: "document-store", path: [0], index: 1, tag: "blockContainer" },
  { op: "xmlElement", root: "document-store", path: [0, 1], index: 0, tag: "numberedListItem" },
  { op: "setAttr", root: "document-store", path: [0, 1, 0], key: "start", value: undefined },
  { op: "xmlElement", root: "document-store", path: [0], index: 2, tag: "table" },
  { op: "setAttr", root: "document-store", path: [0, 2], key: "colwidth", value: [120, 80.5] },
]);

// toString.
add("attribute keys sorted by UTF-16 code units", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "p" },
  { op: "setAttr", root: "f", path: [0], key: "a\u{1F600}", value: "astral" },
  { op: "setAttr", root: "f", path: [0], key: "a�", value: "bmp" },
  { op: "setAttr", root: "f", path: [0], key: "10", value: "integer-like" },
  { op: "setAttr", root: "f", path: [0], key: "9", value: "integer-like" },
]);
add("xml text with formats", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "paragraph" },
  { op: "xmlText", root: "f", path: [0], index: 0 },
  { op: "textInsert", root: "f", path: [0, 0], index: 0, text: "plain " },
  { op: "textInsert", root: "f", path: [0, 0], index: 6, text: "bold", attrs: { bold: true } },
  { op: "textInsert", root: "f", path: [0, 0], index: 10, text: " link", attrs: { link: { href: "https://x", target: 1 } } },
  { op: "textFormat", root: "f", path: [0, 0], index: 2, length: 6, attrs: { italic: true } },
  { op: "textInsert", root: "f", path: [0, 0], index: 15, text: "c", attrs: { bold: true, textColor: "red" } },
]);
add("xml text with an embed", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "p" },
  { op: "xmlText", root: "f", path: [0], index: 0 },
  { op: "textInsert", root: "f", path: [0, 0], index: 0, text: "ab" },
  { op: "textEmbed", root: "f", path: [0, 0], index: 1, embed: { image: "x.png" } },
]);
add("xml text at the root", [
  { op: "xmlText", root: "f", path: [], index: 0 },
  { op: "textInsert", root: "f", path: [0], index: 0, text: "x", attrs: { em: { a: 2 } } },
  { op: "xmlElement", root: "f", path: [], index: 1, tag: "Br" },
]);


// Read back from yjs's bytes only (replay false): values ygo's setters do
// not take, or where yjs keeps a JavaScript value ygo stores otherwise.
readOnly("__proto__ attribute holding an object", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "p" },
  { op: "setAttr", root: "f", path: [0], key: "own", value: "o" },
  { op: "setAttr", root: "f", path: [0], key: "__proto__", value: { x: 2, own: "shadowed" } },
]);
readOnly("__proto__ attribute holding an array", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "p" },
  { op: "setAttr", root: "f", path: [0], key: "__proto__", value: ["a", "b"] },
]);
readOnly("__proto__ attribute holding a string", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "p" },
  { op: "setAttr", root: "f", path: [0], key: "__proto__", value: "s" },
  { op: "setAttr", root: "f", path: [0], key: "a", value: 1 },
]);
readOnly("__proto__ attribute holding bytes", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "p" },
  { op: "setAttr", root: "f", path: [0], key: "__proto__", value: b(5, 6) },
]);
readOnly("format value with bytes", [
  { op: "xmlText", root: "f", path: [], index: 0 },
  { op: "textInsert", root: "f", path: [0], index: 0, text: "x", attrs: { img: b(1, 2) } },
]);
add("format value with null array elements", [
  { op: "xmlText", root: "f", path: [], index: 0 },
  { op: "textInsert", root: "f", path: [0], index: 0, text: "x", attrs: { link: { x: [null, 1, [null, 2]] } } },
]);
// JSON.parse makes "__proto__" an own key, and V1 carries format values
// as JSON: toString writes it as one.
add("format value with an own __proto__ key", [
  { op: "xmlText", root: "f", path: [], index: 0 },
  { op: "textInsert", root: "f", path: [0], index: 0, text: "x", attrs: { link: JSON.parse('{"__proto__":{"href":"x"},"title":"y"}') } },
]);
readOnlyDecoded("__proto__ attribute whose object has its own __proto__ key", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "p" },
  { op: "setAttr", root: "f", path: [0], key: "__proto__", value: JSON.parse('{"x":1,"__proto__":{"y":2}}') },
]);
readOnly("null child in a fragment", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "p" },
  { op: "fragmentInsertAny", root: "f", path: [], index: 1, values: [null] },
]);
readOnly("element as an attribute value", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "p" },
  { op: "setAttrElement", root: "f", path: [0], key: "child", tag: "Span" },
]);
readOnly("subdocument as an attribute value", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "p" },
  { op: "setAttrDoc", root: "f", path: [0], key: "sub", guid: "g-1" },
]);
readOnly("object with its own toString key", [
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "p" },
  { op: "setAttr", root: "f", path: [0], key: "v", value: { toString: "x" } },
]);

// Clients above 2^32 (ClientIDBits 53 writes these).
add("53-bit client writes bytes and attributes", [
  { op: "mapSet", root: "m", key: "k", value: b(1) },
  { op: "xmlElement", root: "f", path: [], index: 0, tag: "h" },
  { op: "setAttr", root: "f", path: [0], key: "level", value: 3 },
], 2 ** 53 - 1);

writeFileSync(outPath, JSON.stringify({ yjs: "13.6.33", scenarios: fixtures }, null, 1) + "\n");
console.log(`wrote ${fixtures.length} scenarios to ${outPath}`);
