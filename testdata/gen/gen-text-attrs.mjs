// Generates testdata/text-attr-fixtures.json - attributes of a text as a
// whole (yjs YText setAttribute / removeAttribute / getAttribute /
// getAttributes), on a root Y.Text, a nested Y.Text and a Y.XmlText in a
// fragment, with yjs@13.6.33.
//
// A writer (client 5) runs each scenario's transactions; the fixture keeps
// every transaction's V1 and V2 update, the final state bytes, the
// attributes after each transaction (canonical values), the keys a
// receiver's text observer sees per transaction, and the text's delta at the
// end (attributes do not show in it). The Go test (text_attr_fixture_test.go)
// replays the ops through ygo's API (bytes and attributes) and applies the
// updates to a receiver (attributes, keys).
//
// Run: node gen-text-attrs.mjs (after npm install in this directory).

import { writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, resolve } from "node:path";
import * as Y from "yjs";

const here = dirname(fileURLToPath(import.meta.url));
const outPath = resolve(here, "..", "text-attr-fixtures.json");
const toHex = (u8) => Array.from(u8, (b) => b.toString(16).padStart(2, "0")).join("");

const canon = (v) => {
  if (v === undefined) return { $undefined: true };
  if (v instanceof Uint8Array) return { $bytes: toHex(v) };
  if (Array.isArray(v)) return v.map(canon);
  if (v !== null && typeof v === "object") return { $obj: Object.keys(v).sort().map((k) => [k, canon(v[k])]) };
  return v;
};

const set = (key, value) => ({ op: "set", key, value });
const bytes = (key, hex) => ({ op: "setBytes", key, hex });
const del = (key) => ({ op: "remove", key });
const ins = (index, text) => ({ op: "insert", index, text });

const scenarios = [
  { name: "root-text-scalars", target: "root", txns: [[set("lang", "en"), set("n", 3), set("ok", true), set("none", null)], [set("lang", "fr")], [del("n")]] },
  { name: "root-text-with-content", target: "root", txns: [[ins(0, "hello"), set("a", "1")], [ins(5, "!"), set("a", "2"), set("b", { x: [1, 2], y: 1 })]] },
  { name: "set-and-removed-in-one-transaction", target: "root", txns: [[set("a", 1)], [set("tmp", "z"), del("tmp"), set("a", 2)]] },
  { name: "bytes-and-float", target: "root", txns: [[bytes("bin", "0102ff"), set("f", 1.5), set("big", 2147483648)]] },
  { name: "nested-text", target: "nested", txns: [[ins(0, "x"), set("k", "v")], [del("k")]] },
  { name: "xml-text", target: "xml", txns: [[ins(0, "para"), set("bold", true), set("style", "color:red")], [del("bold"), ins(4, "!")]] },
];

const target = (doc, kind) => {
  if (kind === "root") return doc.getText("t");
  if (kind === "nested") return doc.getMap("m").get("t");
  return doc.getXmlFragment("x").get(0);
};

const setup = (doc, kind) => {
  if (kind === "nested") doc.getMap("m").set("t", new Y.Text());
  if (kind === "xml") doc.getXmlFragment("x").insert(0, [new Y.XmlText()]);
};

const out = scenarios.map((sc) => {
  const w = new Y.Doc();
  w.clientID = 5;
  setup(w, sc.target);
  const setupUpdate = Y.encodeStateAsUpdate(w);
  const r = new Y.Doc();
  r.clientID = 9;
  Y.applyUpdate(r, setupUpdate);
  const keys = [];
  target(r, sc.target).observe((e) => {
    keys.push([...e.keys.entries()].sort((a, b) => (a[0] < b[0] ? -1 : 1)).map(([k, c]) => [k, c.action, canon(c.oldValue)]));
  });
  const updates = [];
  const attrs = [];
  for (const txn of sc.txns) {
    const sv = Y.encodeStateVector(w);
    w.transact(() => {
      const t = target(w, sc.target);
      for (const op of txn) {
        if (op.op === "set") t.setAttribute(op.key, op.value);
        else if (op.op === "setBytes") t.setAttribute(op.key, Uint8Array.from(Buffer.from(op.hex, "hex")));
        else if (op.op === "remove") t.removeAttribute(op.key);
        else if (op.op === "insert") t.insert(op.index, op.text);
      }
    });
    const v1 = Y.encodeStateAsUpdate(w, sv);
    updates.push({ v1: toHex(v1), v2: toHex(Y.encodeStateAsUpdateV2(w, sv)) });
    Y.applyUpdate(r, v1);
    const a = target(w, sc.target).getAttributes();
    attrs.push(canon(a));
  }
  return {
    name: sc.name,
    target: sc.target,
    txns: sc.txns,
    setup_update: toHex(setupUpdate),
    updates,
    attributes: attrs,
    keys,
    state_v1: toHex(Y.encodeStateAsUpdate(w)),
    state_v2: toHex(Y.encodeStateAsUpdateV2(w)),
    delta: JSON.stringify(target(w, sc.target).toDelta()),
  };
});

writeFileSync(outPath, JSON.stringify({ generator: "gen-text-attrs.mjs (yjs@13.6.33)", scenarios: out }, null, 1) + "\n");
console.log(`wrote ${out.length} scenarios to ${outPath}`);
