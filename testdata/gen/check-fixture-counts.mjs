// Fail if the fixture numbers in README.md and docs/compatibility.md disagree with the fixtures on disk.
//
// The counts are the project's headline claim ("the single most-important
// guarantee"), and they are exactly the kind of number that rots: adding a
// scenario is routine, updating four sentences about it is not. They had
// drifted twice - the V2 forward count was one low for months, and the reverse
// count went stale the day two scenarios were added.
//
// Exit 0 when the prose matches the JSON, 1 otherwise.
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const root = resolve(here, "..", "..");

const count = (rel) => {
  const d = JSON.parse(readFileSync(resolve(root, rel), "utf8"));
  const list = Array.isArray(d) ? d : d.scenarios;
  if (!Array.isArray(list)) throw new Error(`${rel}: no scenarios array`);
  return list.length;
};

const v1Forward = count("testdata/yjs-updates.json");
const v2Forward = count("testdata/yjs-update-v2-fixtures.json");
const reverse = count("testdata/go-updates.json") + count("testdata/go-update-v2-fixtures.json");
const feature = [
  "testdata/yjs-xml-fixtures.json",
  "testdata/awareness-fixtures.json",
  "testdata/sync-fixtures.json",
  "testdata/protocol-fixtures.json",
  "testdata/undo-fixtures.json",
  "testdata/snapshot-fixtures.json",
  "testdata/subdoc-fixtures.json",
  "testdata/wire-edge-fixtures.json",
  "testdata/nested-gc-fixtures.json",
  "testdata/relpos-fixtures.json",
  "testdata/observer-fixtures.json",
  "testdata/rich-text-fixtures.json",
  "testdata/any-value-fixtures.json",
  "testdata/json-text-fixtures.json",
  "testdata/key-order-fixtures.json",
  "testdata/undo-wire-fixtures.json",
  "testdata/pending-state-fixtures.json",
  "testdata/pending-merge-fixtures.json",
  "testdata/format-undefined-fixtures.json",
  "testdata/v2-dense-fixtures.json",
  "testdata/event-delta-fixtures.json",
  "testdata/update-event-fixtures.json",
  "testdata/search-marker-fixtures.json",
  "testdata/merge-update-fixtures.json",
  "testdata/difffuzz-fixtures.json",
  "testdata/update-utility-fixtures.json",
  "testdata/typed-attrs-fixtures.json",
  "testdata/deep-event-fixtures.json",
  "testdata/subdoc-event-fixtures.json",
  "testdata/text-attr-fixtures.json",
].reduce((n, f) => n + count(f), 0);
// The attribution fixtures come from yjs 14.0.0-16, not 13.6.33, and are
// counted apart; they hold several kinds of case.
const attribution = (() => {
  const d = JSON.parse(readFileSync(resolve(root, "testdata/attribution-fixtures.json"), "utf8"));
  return ["scripts", "decode", "updates", "docs", "fingerprints", "projections"].reduce((n, k) => n + d[k].length, 0);
})();
// The rendering checks: every rendering, diff and snapshot rendering
// compared with yjs's JSON (not the cases where yjs throws).
const rendering = (() => {
  const d = JSON.parse(readFileSync(resolve(root, "testdata/attribution-render-fixtures.json"), "utf8"));
  const ok = (xs) => xs.filter((x) => x.err === undefined).length;
  return d.cases.reduce((n, c) => n + c.renders.length + ok(c.diffs) + ok(c.snapshots), 0);
})();
// The webhook checks: the documents' roots compared with y-prosemirror,
// the requests parsed by Node, the extension's bodies, a running
// Hocuspocus server's requests, the debounce schedules, the conversions of
// ProseMirror JSON as TiptapTransformer.toYdoc makes them, and the create
// answers a Hocuspocus server seeded documents from.
const webhook = (() => {
  const d = JSON.parse(readFileSync(resolve(root, "testdata/webhook-fixtures.json"), "utf8"));
  return d.prosemirror.reduce((n, s) => n + s.roots.length, 0) + d.headers.length + d.bodies.length + d.live.requests.length + d.debounces.length +
    d.toYdoc.cases.length + d.liveCreate.length;
})();
const total = v1Forward + v2Forward + reverse + feature;
// The status table's observer and deep-event counts (docs/compatibility.md).
const scenariosIn = (f) => JSON.parse(readFileSync(resolve(root, "testdata", f), "utf8")).scenarios.length;
const observers = scenariosIn("observer-fixtures.json");
const deepEvents = scenariosIn("deep-event-fixtures.json");

// The counts are stated in README.md (the grand total) and in
// docs/compatibility.md (all of them, and the status table's); every claim
// must be present in each file named for it and agree with the fixtures.
const files = {
  "README.md": readFileSync(resolve(root, "README.md"), "utf8"),
  "docs/compatibility.md": readFileSync(resolve(root, "docs/compatibility.md"), "utf8"),
};
const both = ["README.md", "docs/compatibility.md"];
const compat = ["docs/compatibility.md"];
const claims = [
  { what: "grand total", n: total, re: /(\d+) cross-language fixture scenarios/g, in: both },
  { what: "V1 forward", n: v1Forward, re: /\*\*(\d+) V1 forward fixtures\*\*/g, in: compat },
  { what: "V2 forward", n: v2Forward, re: /\*\*(\d+) V2 forward fixtures\*\*/g, in: compat },
  { what: "reverse", n: reverse, re: /\*\*(\d+) reverse fixtures\*\*/g, in: compat },
  { what: "feature", n: feature, re: /\*\*(\d+) feature fixtures\*\*/g, in: compat },
  { what: "attribution", n: attribution, re: /\*\*(\d+) attribution fixture scenarios\*\*/g, in: compat },
  { what: "attribution rendering", n: rendering, re: /\*\*(\d+) attribution rendering checks\*\*/g, in: compat },
  { what: "webhook", n: webhook, re: /\*\*(\d+) webhook fixture checks\*\*/g, in: compat },
  { what: "status-table V1", n: v1Forward, re: /proven by (\d+) V1 \+ \d+ V2 fixture scenarios/g, in: compat },
  { what: "status-table V2", n: v2Forward, re: /proven by \d+ V1 \+ (\d+) V2 fixture scenarios/g, in: compat },
  { what: "status-table reverse", n: reverse, re: /proven by (\d+) reverse fixtures/g, in: compat },
  { what: "status-table observers", n: observers, re: /(\d+) observer scenarios and \d+ deep and XML event scenarios/g, in: compat },
  { what: "status-table deep events", n: deepEvents, re: /\d+ observer scenarios and (\d+) deep and XML event scenarios/g, in: compat },
];

let bad = 0;
for (const c of claims) {
  for (const file of c.in) {
    const found = [...files[file].matchAll(c.re)].map((m) => Number(m[1]));
    if (found.length === 0) {
      console.error(`✘ ${c.what}: ${file} no longer states this count (pattern ${c.re}); update this check or restore the sentence`);
      bad++;
      continue;
    }
    const wrong = found.filter((n) => n !== c.n);
    if (wrong.length) {
      console.error(`✘ ${c.what}: ${file} says ${wrong.join(", ")}, fixtures on disk say ${c.n}`);
      bad++;
    }
  }
}
if (bad) {
  console.error(`\n${bad} fixture-count claim(s) in README.md / docs/compatibility.md disagree with testdata/.`);
  process.exit(1);
}
console.log(`fixture counts agree: ${v1Forward} V1 + ${v2Forward} V2 forward, ${reverse} reverse, ${feature} feature = ${total}; ${attribution} attribution (yjs 14)`);
