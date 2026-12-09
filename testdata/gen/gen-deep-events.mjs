// Generates testdata/deep-event-fixtures.json - the events yjs@13.6.33 gives
// shallow and deep observers on XML nodes and texts: YXmlEvent (child delta,
// attribute keys, childListChanged, attributesChanged), YTextEvent, YMapEvent
// and YArrayEvent, with their paths.
//
// Each scenario runs a setup transaction and then transactions of edits on a
// writer (client 7). The writer's own observers log the local events; a
// receiver that got the setup as an update logs what each transaction's
// update gives it. The Go test (deep_event_fixture_test.go) applies the same
// updates (V1 and V2) to a receiver with the same observers and, where ygo
// has the API for every op (local: true), replays the edits on a writer too,
// and compares the logs line by line.
//
// Run: node gen-deep-events.mjs (after npm install in this directory).

import { writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, resolve } from "node:path";
import * as Y from "yjs";

const here = dirname(fileURLToPath(import.meta.url));
const outPath = resolve(here, "..", "deep-event-fixtures.json");
const toHex = (u8) => Array.from(u8, (b) => b.toString(16).padStart(2, "0")).join("");

// Ops. path: a root name, then map keys, array or child indices, and for a
// text the UTF-16 index of an embedded type.
const el = (path, index, name) => ({ op: "insertElement", path, index, name });
const xt = (path, index) => ({ op: "insertXmlText", path, index });
const attr = (path, key, value) => ({ op: "setAttr", path, key, value });
const unattr = (path, key) => ({ op: "removeAttr", path, key });
const del = (path, index, length) => ({ op: "delete", path, index, length });
const ins = (path, index, text, attrs) => ({ op: "insert", path, index, text, ...(attrs ? { attrs } : {}) });
const fmt = (path, index, length, attrs) => ({ op: "format", path, index, length, attrs });
const embedMap = (path, index) => ({ op: "embedMap", path, index });
const embedArray = (path, index) => ({ op: "embedArray", path, index });
const set = (path, key, value) => ({ op: "set", path, key, value });
const setMap = (path, key) => ({ op: "setMap", path, key });
const setFragment = (path, key) => ({ op: "setXmlFragment", path, key });
const push = (path, value) => ({ op: "push", path, value });
const pushElement = (path, name) => ({ op: "pushElement", path, name });
const insertDoc = (path, index, guid) => ({ op: "insertDoc", path, index, guid });
const observe = (path, name) => ({ kind: "observe", path, name });
const deep = (path, name) => ({ kind: "deep", path, name });

const X = ["x"];
const T = ["t"];
const M = ["m"];
const A = ["a"];

const scenarios = [
  {
    name: "xml-children-and-attributes-in-one-event",
    description: "an element whose attributes and children change in one transaction gets one YXmlEvent with both",
    local: true,
    setup: [el(X, 0, "p"), attr([...X, 0], "class", "a"), xt([...X, 0], 0), ins([...X, 0, 0], 0, "hi")],
    observers: [deep(X, "x"), observe(X, "x"), observe([...X, 0], "p"), deep([...X, 0], "p")],
    txns: [
      [attr([...X, 0], "id", "1"), el([...X, 0], 1, "b")],
      [ins([...X, 0, 0], 2, "!")],
      [del([...X, 0], 1, 1)],
      [unattr([...X, 0], "class")],
      [el(X, 1, "q"), attr([...X, 1], "k", "v")],
    ],
  },
  {
    name: "xml-attribute-set-and-removed",
    description: "an attribute set and removed in one transaction is in attributesChanged, not in keys",
    local: true,
    setup: [el(X, 0, "p")],
    observers: [observe([...X, 0], "p"), deep(X, "x")],
    txns: [[attr([...X, 0], "tmp", "z"), unattr([...X, 0], "tmp")], [attr([...X, 0], "a", 1), attr([...X, 0], "a", 2)]],
  },
  {
    name: "xml-nested-paths",
    description: "deep paths through elements to an XmlText with formatting",
    local: true,
    setup: [el(X, 0, "ul"), el([...X, 0], 0, "li"), el([...X, 0], 1, "li"), xt([...X, 0, 1], 0), ins([...X, 0, 1, 0], 0, "abc")],
    observers: [deep(X, "x"), deep([...X, 0], "ul"), deep([...X, 0, 0], "li0"), observe([...X, 0, 1, 0], "text")],
    txns: [
      [fmt([...X, 0, 1, 0], 0, 2, { bold: true })],
      [attr([...X, 0, 1], "data", "x"), ins([...X, 0, 1, 0], 3, "d")],
      [el([...X, 0, 0], 0, "span")],
    ],
  },
  {
    name: "xml-deleted-subtree",
    description: "a subtree edited and deleted in one transaction fires nothing of its own",
    local: true,
    setup: [el(X, 0, "a"), el([...X, 0], 0, "b"), el(X, 1, "c")],
    observers: [deep(X, "x"), observe([...X, 0], "a"), observe([...X, 0, 0], "b")],
    txns: [[attr([...X, 0, 0], "k", "v"), el([...X, 0], 1, "n"), del(X, 0, 1)]],
  },
  {
    name: "xml-sibling-change",
    description: "a deep observer on an element does not fire for its sibling",
    local: true,
    setup: [el(X, 0, "a"), el(X, 1, "b")],
    observers: [deep([...X, 0], "a"), deep(X, "x")],
    txns: [[attr([...X, 1], "k", "v")], [el([...X, 1], 0, "c")]],
  },
  {
    name: "text-embedded-types",
    description: "Text.observeDeep sees changes inside types embedded in the text, at their UTF-16 index",
    local: false,
    setup: [ins(T, 0, "a😀b"), embedMap(T, 3), embedArray(T, 4), set([...T, 3], "k", 1)],
    observers: [deep(T, "t"), observe(T, "t"), observe([...T, 3], "embed")],
    txns: [
      [set([...T, 3], "k", 2)],
      [push([...T, 4], "v"), ins(T, 0, "z")],
      [setMap([...T, 4], "nested")],
      [set([...T, 4], "k", 3), del(T, 4, 1)],
    ],
  },
  {
    name: "xml-inside-a-map",
    description: "XML nested in a map: the map's deep observer gets YXmlEvents for it",
    local: false,
    setup: [setFragment(M, "doc"), el([...M, "doc"], 0, "p")],
    observers: [deep(M, "m")],
    txns: [[attr([...M, "doc", 0], "k", "v"), el([...M, "doc", 0], 0, "i")], [del([...M, "doc"], 0, 1)]],
  },
  {
    name: "xml-inside-an-array",
    description: "XML elements a peer put in an array: the array's deep observer gets YXmlEvents for them, reached by index",
    local: false,
    setup: [pushElement(A, "p"), pushElement(A, "q")],
    observers: [deep(A, "a"), observe([...A, 1], "q")],
    txns: [[attr([...A, 1], "k", "v"), el([...A, 1], 0, "i")], [del(A, 0, 1)]],
  },
  {
    name: "subdocument-in-a-fragment",
    description: "a subdocument a peer inserted as a fragment's child is the Doc in the child delta",
    local: false,
    setup: [el(X, 0, "p")],
    observers: [observe(X, "x"), deep(X, "xd")],
    txns: [[insertDoc(X, 1, "child-doc")], [del(X, 1, 1)]],
  },
];

const rootOf = (doc, name) => (name === "x" ? doc.getXmlFragment("x") : name === "t" ? doc.getText("t") : name === "a" ? doc.getArray("a") : doc.getMap("m"));

const embedAt = (text, index) => {
  let pos = 0;
  for (const d of text.toDelta()) {
    const n = typeof d.insert === "string" ? d.insert.length : 1;
    if (typeof d.insert !== "string" && pos === index) return d.insert;
    pos += n;
  }
  throw new Error(`no embed at ${index}`);
};

const resolveType = (doc, path) => {
  let cur = rootOf(doc, path[0]);
  for (const seg of path.slice(1)) {
    cur = cur instanceof Y.Text ? embedAt(cur, seg) : cur.get(seg);
    if (cur === undefined || cur === null) throw new Error(`no type at ${JSON.stringify(path)}`);
  }
  return cur;
};

const apply = (doc, op) => {
  const t = resolveType(doc, op.path);
  switch (op.op) {
    case "insertElement": return t.insert(op.index, [new Y.XmlElement(op.name)]);
    case "insertXmlText": return t.insert(op.index, [new Y.XmlText()]);
    case "setAttr": return t.setAttribute(op.key, op.value);
    case "removeAttr": return t.removeAttribute(op.key);
    case "delete": return t.delete(op.index, op.length);
    case "insert": return t.insert(op.index, op.text, op.attrs);
    case "format": return t.format(op.index, op.length, op.attrs);
    case "embedMap": return t.insertEmbed(op.index, new Y.Map());
    case "embedArray": return t.insertEmbed(op.index, new Y.Array());
    case "set": return t.set(op.key, op.value);
    case "setMap": return t.set(op.key, new Y.Map());
    case "setXmlFragment": return t.set(op.key, new Y.XmlFragment());
    case "push": return t.push([op.value]);
    case "pushElement": return t.push([new Y.XmlElement(op.name)]);
    case "insertDoc": return t.insert(op.index, [new Y.Doc({ guid: op.guid })]);
    default: throw new Error(`unknown op ${op.op}`);
  }
};

// A value in an event: a shared type by its kind (an element with its
// name), anything else as it is.
const val = (v) => {
  if (v instanceof Y.XmlElement) return `$xml:${v.nodeName}`;
  if (v instanceof Y.XmlText) return "$xt";
  if (v instanceof Y.XmlFragment) return "$frag";
  if (v instanceof Y.Text) return "$text";
  if (v instanceof Y.Map) return "$map";
  if (v instanceof Y.Array) return "$array";
  if (v instanceof Y.Doc) return `$doc:${v.guid}`;
  return v === undefined ? null : v;
};
const sortedObj = (o) => Object.fromEntries(Object.keys(o).sort().map((k) => [k, o[k]]));
const keysOf = (e) => [...e.keys.entries()].sort((a, b) => (a[0] < b[0] ? -1 : 1)).map(([k, c]) => [k, c.action, val(c.oldValue)]);
const arrDelta = (delta) => delta.map((d) => (d.insert !== undefined ? { insert: d.insert.map(val) } : d.delete !== undefined ? { delete: d.delete } : { retain: d.retain }));
const desc = (e) => {
  if (e instanceof Y.YXmlEvent) {
    return { kind: "xml", target: val(e.target), path: e.path, delta: arrDelta(e.delta), keys: keysOf(e), childListChanged: e.childListChanged, attributesChanged: [...e.attributesChanged].sort() };
  }
  if (e instanceof Y.YTextEvent) {
    const delta = e.delta.map((d) => {
      const o = {};
      if (d.insert !== undefined) o.insert = typeof d.insert === "string" ? d.insert : val(d.insert);
      else if (d.delete !== undefined) o.delete = d.delete;
      else o.retain = d.retain;
      if (d.attributes && Object.keys(d.attributes).length > 0) o.attributes = sortedObj(d.attributes);
      return o;
    });
    return { kind: "text", path: e.path, delta, keys: keysOf(e) };
  }
  if (e instanceof Y.YMapEvent) return { kind: "map", path: e.path, keys: keysOf(e) };
  if (e instanceof Y.YArrayEvent) return { kind: "array", path: e.path, delta: arrDelta(e.delta) };
  throw new Error(`unknown event ${e.constructor.name}`);
};

const watch = (doc, observers, log) => {
  for (const o of observers) {
    const t = resolveType(doc, o.path);
    if (o.kind === "observe") t.observe((e) => log.push(`observe ${o.name} ${JSON.stringify(desc(e))}`));
    else t.observeDeep((evs) => log.push(`deep ${o.name} ${JSON.stringify(evs.map(desc))}`));
  }
};

const out = scenarios.map((sc) => {
  const writer = new Y.Doc();
  writer.clientID = 7;
  writer.transact(() => sc.setup.forEach((op) => apply(writer, op)));
  const receiver = new Y.Doc();
  receiver.clientID = 9;
  const setup = Y.encodeStateAsUpdate(writer);
  Y.applyUpdate(receiver, setup);
  const local = [];
  const remote = [];
  watch(writer, sc.observers, local);
  watch(receiver, sc.observers, remote);
  const updates = [];
  for (const txn of sc.txns) {
    const sv = Y.encodeStateVector(receiver);
    local.push("--");
    remote.push("--");
    writer.transact(() => txn.forEach((op) => apply(writer, op)));
    const v1 = Y.encodeStateAsUpdate(writer, sv);
    const v2 = Y.encodeStateAsUpdateV2(writer, sv);
    Y.applyUpdate(receiver, v1);
    updates.push({ v1: toHex(v1), v2: toHex(v2) });
  }
  return {
    name: sc.name,
    description: sc.description,
    local: sc.local,
    setup_ops: sc.setup,
    observers: sc.observers,
    txns: sc.txns,
    setup_update: toHex(setup),
    updates,
    expected_local: sc.local ? local : [],
    expected_remote: remote,
  };
});

const names = new Set();
for (const sc of out) {
  if (names.has(sc.name)) throw new Error(`duplicate scenario name ${sc.name}`);
  names.add(sc.name);
}
writeFileSync(outPath, JSON.stringify({ generator: "gen-deep-events.mjs (yjs@13.6.33)", scenarios: out }, null, 2) + "\n");
console.log(`wrote ${out.length} scenarios to ${outPath}`);
