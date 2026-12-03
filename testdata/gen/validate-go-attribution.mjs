// validate-go-attribution.mjs: the reverse direction for package
// attribution. yjs 14.0.0-16 decodes the maps, sets and records ygo wrote
// (testdata/go-attribution-fixtures.json, from cmd/gen-go-fixtures) and
// must read the ranges and attribute values ygo recorded, and write the
// same bytes back.
//
// Run after `go run ./cmd/gen-go-fixtures`: node validate-go-attribution.mjs
// Exit 0 when every case passes, 1 otherwise.

import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, resolve } from "node:path";
import * as I from "yjs14/internals";
import * as encoding from "lib0/encoding";
import * as decoding from "lib0/decoding";

const here = dirname(fileURLToPath(import.meta.url));
const { cases } = JSON.parse(readFileSync(resolve(here, "..", "go-attribution-fixtures.json"), "utf8"));
const toHex = (u8) => Buffer.from(u8).toString("hex");
const fromHex = (h) => new Uint8Array(Buffer.from(h, "hex"));

const rangesOf = (s, withAttrs) => {
  const out = [];
  [...s.clients.keys()].sort((a, b) => a - b).forEach((c) => {
    for (const r of s.clients.get(c).getIds()) {
      out.push({
        client: c,
        clock: r.clock,
        len: r.len,
        attrs: withAttrs ? r.attrs.map((a) => {
          const e = encoding.createEncoder();
          encoding.writeAny(e, a.val);
          return { name: a.name, value: toHex(encoding.toUint8Array(e)) };
        }) : [],
      });
    }
  });
  return out;
};

const writeSet = (s, v2) => {
  const e = v2 ? new I.IdSetEncoderV2() : new I.IdSetEncoderV1();
  I.writeIdSet(e, s);
  return e.toUint8Array();
};

let failed = 0;
for (const c of cases) {
  const bytes = fromHex(c.hex);
  let got;
  let back;
  try {
    switch (c.kind) {
      case "map": {
        const m = I.decodeIdMap(bytes);
        got = [rangesOf(m, true)];
        back = I.encodeIdMap(m);
        break;
      }
      case "setV1":
      case "setV2": {
        const v2 = c.kind === "setV2";
        const s = I.readIdSet(v2 ? new I.DSDecoderV2(decoding.createDecoder(bytes)) : new I.DSDecoderV1(decoding.createDecoder(bytes)));
        got = [rangesOf(s, false)];
        back = writeSet(s, v2);
        break;
      }
      case "contentMap": {
        const d = new I.DSDecoderV2(decoding.createDecoder(bytes));
        const ins = I.readIdMap(d);
        d.resetDsCurVal();
        const del = I.readIdMap(d);
        got = [rangesOf(ins, true), rangesOf(del, true)];
        back = new Uint8Array([...I.encodeIdMap(ins), ...I.encodeIdMap(del)]);
        break;
      }
      case "contentIds": {
        const d = new I.DSDecoderV2(decoding.createDecoder(bytes));
        const ins = I.readIdSet(d);
        d.resetDsCurVal();
        const del = I.readIdSet(d);
        got = [rangesOf(ins, false), rangesOf(del, false)];
        back = new Uint8Array([...writeSet(ins, true), ...writeSet(del, true)]);
        break;
      }
    }
  } catch (e) {
    console.error(`✘ ${c.name} (${c.kind}): yjs could not read ygo's bytes: ${e.message}`);
    failed++;
    continue;
  }
  const want = JSON.stringify(c.ranges);
  if (JSON.stringify(got) !== want) {
    console.error(`✘ ${c.name} (${c.kind}): ranges\n  yjs ${JSON.stringify(got)}\n  ygo ${want}`);
    failed++;
  } else if (toHex(back) !== c.hex) {
    console.error(`✘ ${c.name} (${c.kind}): yjs writes back other bytes\n  yjs ${toHex(back)}\n  ygo ${c.hex}`);
    failed++;
  } else {
    console.log(`✔ ${c.name} (${c.kind})`);
  }
}
if (failed) {
  console.error(`${failed} of ${cases.length} cases failed`);
  process.exit(1);
}
console.log(`all ${cases.length} attribution cases read by yjs 14.0.0-16 as ygo wrote them`);
