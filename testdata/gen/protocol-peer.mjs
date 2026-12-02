// A y-protocols 1.0.7 peer on stdin/stdout, for protocol/peer_test.go.
//
// Both directions carry records: a varuint length, then one y-websocket
// message (what protocol.WriteRecord / ReadRecord frame). The peer holds a
// Y.Doc with a text "t", sends its step 1 at start, answers and applies
// sync messages as y-websocket's server does (readSyncMessage, a reply sent
// when it holds more than the type), and sends each local change as an
// update. Two message types of the test's own (an application extension,
// as the envelope allows) drive it: 100 carries a command ("edit",
// "report", "bye"), 101 the peer's text in answer to "report".

import * as Y from "yjs";
import * as syncProtocol from "y-protocols/sync";
import * as encoding from "lib0/encoding";
import * as decoding from "lib0/decoding";

const messageSync = 0;
const messageCommand = 100;
const messageReport = 101;

const doc = new Y.Doc();
doc.clientID = 4242;
const text = doc.getText("t");
text.insert(0, "from js;");

const message = (f) => {
  const e = encoding.createEncoder();
  f(e);
  return encoding.toUint8Array(e);
};
const send = (msg) => {
  const e = encoding.createEncoder();
  encoding.writeVarUint8Array(e, msg);
  process.stdout.write(encoding.toUint8Array(e));
};

doc.on("update", (update, origin) => {
  if (origin === "remote") return;
  send(message((e) => { encoding.writeVarUint(e, messageSync); syncProtocol.writeUpdate(e, update); }));
});
send(message((e) => { encoding.writeVarUint(e, messageSync); syncProtocol.writeSyncStep1(e, doc); }));

const handle = (msg) => {
  const d = decoding.createDecoder(msg);
  switch (decoding.readVarUint(d)) {
    case messageSync: {
      const reply = encoding.createEncoder();
      encoding.writeVarUint(reply, messageSync);
      syncProtocol.readSyncMessage(d, reply, doc, "remote");
      if (encoding.length(reply) > 1) send(encoding.toUint8Array(reply));
      break;
    }
    case messageCommand: {
      const cmd = decoding.readVarString(d);
      if (cmd === "edit") text.insert(text.length, "js edit;");
      else if (cmd === "report") send(message((e) => { encoding.writeVarUint(e, messageReport); encoding.writeVarString(e, text.toString()); }));
      else if (cmd === "bye") process.exit(0);
      break;
    }
  }
};

let pending = new Uint8Array(0);
process.stdin.on("data", (chunk) => {
  const joined = new Uint8Array(pending.length + chunk.length);
  joined.set(pending);
  joined.set(chunk, pending.length);
  pending = joined;
  for (;;) {
    const d = decoding.createDecoder(pending);
    let msg;
    try {
      const len = decoding.readVarUint(d);
      if (d.pos + len > pending.length) break; // the rest of the record has not come yet
      msg = decoding.readUint8Array(d, len);
    } catch {
      break; // the length itself has not come whole
    }
    pending = pending.slice(d.pos);
    handle(msg);
  }
});
process.stdin.on("end", () => process.exit(0));
