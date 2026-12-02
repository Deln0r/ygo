// Generates testdata/protocol-fixtures.json: what y-protocols 1.0.7 writes
// and does for the messages the public protocol package reads and writes.
// Drives protocol/fixtures_test.go.
//
// Each scenario has a kind:
//   encode   - bytes y-protocols writes (sync messages alone and in the
//              y-websocket envelope, awareness, query awareness, auth);
//              Go must write the same bytes.
//   handle   - readSyncMessage on a responder document holding `doc_hex`
//              (an update applied to a fresh document; `pending_hex`, when
//              set, applied after it and left waiting), given `message_hex`
//              (a sync message alone): whether it throws, whether the error
//              handler was called, the reply it writes, and the responder's
//              state after (encodeStateAsUpdate). Go's HandleSync must
//              agree.
//
// Run: node gen-protocol.mjs (after npm install in this directory).

import { writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, resolve } from "node:path";
import * as Y from "yjs";
import * as syncProtocol from "y-protocols/sync";
import * as awarenessProtocol from "y-protocols/awareness";
import * as authProtocol from "y-protocols/auth";
import * as encoding from "lib0/encoding";
import * as decoding from "lib0/decoding";

const here = dirname(fileURLToPath(import.meta.url));
const outPath = resolve(here, "..", "protocol-fixtures.json");
const hex = (b) => Buffer.from(b).toString("hex");
const unhex = (h) => new Uint8Array(Buffer.from(h, "hex"));

const messageSync = 0;
const messageAwareness = 1;
const messageAuth = 2;
const messageQueryAwareness = 3;

const enc = (f) => {
  const e = encoding.createEncoder();
  f(e);
  return encoding.toUint8Array(e);
};

const docWith = (clientID, f) => {
  const d = new Y.Doc();
  d.clientID = clientID;
  f(d);
  return d;
};

const scenarios = [];
const encodeCase = (description, fields) => scenarios.push({ kind: "encode", description, ...fields });

// The documents the scenarios use.
const a = docWith(1, (d) => {
  d.getText("t").insert(0, "hello");
  d.getMap("m").set("k", "v");
});
const b = docWith(2, (d) => {
  d.getText("t").insert(0, "world");
  d.getArray("a").push([1, 2, 3]);
});
const ab = new Y.Doc();
ab.clientID = 3;
Y.applyUpdate(ab, Y.encodeStateAsUpdate(a));
Y.applyUpdate(ab, Y.encodeStateAsUpdate(b));
ab.getText("t").delete(0, 2);
const empty = docWith(9, () => {});

// --- encode: step 1 ---
for (const [name, d] of [["an empty document", empty], ["a document of one client", a], ["a document of three clients with deletes", ab]]) {
  const sync = enc((e) => syncProtocol.writeSyncStep1(e, d));
  encodeCase(`step 1 of ${name}`, {
    func: "step1",
    state_vector_hex: hex(Y.encodeStateVector(d)),
    sync_hex: hex(sync),
    envelope_hex: hex(enc((e) => { encoding.writeVarUint(e, messageSync); syncProtocol.writeSyncStep1(e, d); })),
  });
}

// --- encode: step 2 and update carry the bytes as given ---
for (const [name, update] of [["a full state", Y.encodeStateAsUpdate(ab)], ["the empty update", new Uint8Array([0, 0])], ["a diff", Y.encodeStateAsUpdate(ab, Y.encodeStateVector(a))]]) {
  encodeCase(`step 2 carrying ${name}`, {
    func: "step2",
    update_hex: hex(update),
    sync_hex: hex(enc((e) => { encoding.writeVarUint(e, 1); encoding.writeVarUint8Array(e, update); })),
  });
  encodeCase(`update carrying ${name}`, {
    func: "update",
    update_hex: hex(update),
    sync_hex: hex(enc((e) => syncProtocol.writeUpdate(e, update))),
    envelope_hex: hex(enc((e) => { encoding.writeVarUint(e, messageSync); syncProtocol.writeUpdate(e, update); })),
  });
}

// --- encode: awareness, query awareness, y-protocols auth ---
{
  const aw = new awarenessProtocol.Awareness(docWith(7, () => {}));
  aw.setLocalState({ user: { name: "ada", color: "#30bced" } });
  const update = awarenessProtocol.encodeAwarenessUpdate(aw, [7]);
  encodeCase("awareness of one client", {
    func: "awareness",
    update_hex: hex(update),
    envelope_hex: hex(enc((e) => { encoding.writeVarUint(e, messageAwareness); encoding.writeVarUint8Array(e, update); })),
  });
  aw.destroy();
}
encodeCase("query awareness", { func: "query-awareness", envelope_hex: hex(enc((e) => encoding.writeVarUint(e, messageQueryAwareness))) });
for (const reason of ["", "no access to this document", "ünïcode ✓"]) {
  encodeCase(`y-protocols permission denied: ${JSON.stringify(reason)}`, {
    func: "permission-denied",
    reason,
    envelope_hex: hex(enc((e) => { encoding.writeVarUint(e, messageAuth); authProtocol.writePermissionDenied(e, reason); })),
  });
}

// --- encode: Hocuspocus routing keys (lib0's writeVarString before a message) ---
for (const key of ["notes", "notes\u0000session-1", "заметки ✓ 𝄞"]) {
  encodeCase(`routing key ${JSON.stringify(key)}`, {
    func: "routing-key",
    key,
    envelope_hex: hex(enc((e) => { encoding.writeVarString(e, key); encoding.writeVarUint(e, messageQueryAwareness); })),
  });
}

// --- handle: readSyncMessage on a responder ---
const handleCase = (description, { docUpdate, pending, message }) => {
  const responder = new Y.Doc();
  responder.clientID = 50;
  Y.applyUpdate(responder, docUpdate);
  if (pending) Y.applyUpdate(responder, pending);
  const reply = encoding.createEncoder();
  let threw = null;
  let handlerCalled = false;
  const origErr = console.error;
  console.error = () => {}; // readSyncStep2 logs what it catches
  try {
    syncProtocol.readSyncMessage(decoding.createDecoder(message), reply, responder, "remote", () => { handlerCalled = true; });
  } catch (err) {
    threw = String(err && err.message ? err.message : err);
  } finally {
    console.error = origErr;
  }
  scenarios.push({
    kind: "handle",
    description,
    doc_hex: hex(docUpdate),
    pending_hex: pending ? hex(pending) : "",
    message_hex: hex(message),
    throws: threw !== null,
    error_handler_called: handlerCalled,
    reply_hex: hex(encoding.toUint8Array(reply)),
    state_after_hex: hex(Y.encodeStateAsUpdate(responder)),
  });
};

const abState = Y.encodeStateAsUpdate(ab);
const step1 = (sv) => enc((e) => { encoding.writeVarUint(e, 0); encoding.writeVarUint8Array(e, sv); });
const withType = (t, payload) => enc((e) => { encoding.writeVarUint(e, t); encoding.writeVarUint8Array(e, payload); });

handleCase("step 1 from an empty document is answered with everything", { docUpdate: abState, message: step1(Y.encodeStateVector(empty)) });
handleCase("step 1 from a document with part of it is answered with the rest", { docUpdate: abState, message: step1(Y.encodeStateVector(a)) });
handleCase("step 1 from a document with all of it is answered with the delete set", { docUpdate: abState, message: step1(Y.encodeStateVector(ab)) });
handleCase("step 1 with a state vector and trailing bytes", { docUpdate: abState, message: step1(new Uint8Array([...Y.encodeStateVector(a), 7, 7])) });

// A responder holding updates that wait: a block of client 6 that builds on
// one it has not seen, and a delete of an item it has not seen.
{
  const src = new Y.Doc();
  src.clientID = 6;
  const t = src.getText("t");
  t.insert(0, "abc");
  const first = Y.encodeStateAsUpdate(src);
  t.insert(3, "def");
  const second = Y.encodeStateAsUpdate(src, Y.encodeStateVectorFromUpdate(first));
  t.delete(0, 1);
  const del = Y.encodeStateAsUpdate(src, Y.encodeStateVectorFromUpdate(Y.mergeUpdates([first, second])));
  const pending = Y.mergeUpdates([second, del]);
  handleCase("step 1 answered by a responder holding pending structs and a pending delete", { docUpdate: abState, pending, message: step1(Y.encodeStateVector(empty)) });
  handleCase("step 1 for part of it answered by a responder holding pending updates", { docUpdate: abState, pending, message: step1(Y.encodeStateVector(a)) });
  handleCase("the missing update in a step 2 releases the pending ones", { docUpdate: abState, pending, message: withType(1, first) });
}

handleCase("step 2 with the other side's state", { docUpdate: Y.encodeStateAsUpdate(a), message: withType(1, Y.encodeStateAsUpdate(b)) });
handleCase("update with one change", { docUpdate: abState, message: withType(2, Y.encodeStateAsUpdate(docWith(8, (d) => d.getMap("m").set("x", 1)))) });
handleCase("update with the empty update", { docUpdate: abState, message: withType(2, new Uint8Array([0, 0])) });
handleCase("update with a V2 update", { docUpdate: Y.encodeStateAsUpdate(a), message: withType(2, Y.encodeStateAsUpdateV2(b)) });
handleCase("update with two updates one after the other", { docUpdate: Y.encodeStateAsUpdate(empty), message: withType(2, new Uint8Array([...Y.encodeStateAsUpdate(a), ...Y.encodeStateAsUpdate(b)])) });
handleCase("update with no bytes", { docUpdate: abState, message: withType(2, new Uint8Array([])) });
handleCase("update with garbage", { docUpdate: abState, message: withType(2, new Uint8Array([9, 9, 9])) });

// Refused before anything is read: no state vector, a state vector cut short,
// a sync type y-protocols does not know (also one past 255).
handleCase("step 1 without a state vector", { docUpdate: abState, message: step1(new Uint8Array([])) });
handleCase("step 1 with a state vector cut short", { docUpdate: abState, message: step1(new Uint8Array([1, 5])) });
handleCase("step 1 whose state vector is the count zero", { docUpdate: abState, message: step1(new Uint8Array([0])) });
handleCase("sync type 3", { docUpdate: abState, message: withType(3, new Uint8Array([0])) });
handleCase("sync type 256", { docUpdate: abState, message: enc((e) => { encoding.writeVarUint(e, 256); encoding.writeVarUint8Array(e, new Uint8Array([0])); }) });

writeFileSync(outPath, JSON.stringify({ yProtocols: "1.0.7", scenarios }, null, 2) + "\n");
console.log(`wrote ${scenarios.length} scenarios to ${outPath}`);
