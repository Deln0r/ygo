//! The yrs player of the cross-implementation benchmark; ../player is the
//! ygo one. Same arguments, same files:
//!
//!   yrs-player run TAPE         time the tape; one JSON line on stdout
//!   yrs-player check TAPE OUT   replay once, untimed; OUT/yrs.check.json,
//!                               OUT/yrs.v1, OUT/yrs.v2, OUT/yrs.updates
//!   yrs-player apply TAPE OUT FROM
//!                               apply FROM.v1, FROM.v2, FROM.updates to
//!                               fresh documents; OUT/yrs-from-<base>.json
//!
//! Documents use UTF-16 offsets (as yjs and ygo) and keep GC on.

use serde::Deserialize;
use serde_json::{json, Map as JsonMap, Value};
use sha2::{Digest, Sha256};
use std::cell::RefCell;
use std::collections::{BTreeMap, HashMap};
use std::path::Path;
use std::rc::Rc;
use std::time::Instant;
use yrs::types::ToJson;
use yrs::updates::decoder::Decode;
use yrs::{
    Any, Array, ArrayRef, ClientID, Doc, GetString, Map, MapRef, Number, OffsetKind, Options,
    ReadTxn, StateVector, Text, TextRef, Transact, TransactionMut, Update,
};

const SCHEMA: i64 = 2;

#[derive(Deserialize)]
struct Root {
    name: String,
    kind: String,
}

#[derive(Deserialize)]
struct Step {
    t: String,
    #[serde(default)]
    d: usize,
    #[serde(default)]
    r: String,
    #[serde(default)]
    i: u32,
    #[serde(default)]
    n: u32,
    #[serde(default)]
    s: String,
    #[serde(default)]
    k: String,
    #[serde(default)]
    v: Option<Value>,
    #[serde(default)]
    from: usize,
    #[serde(default)]
    to: usize,
}

#[derive(Deserialize)]
struct Tape {
    schema: i64,
    id: String,
    k_apply: usize,
    k_encode: usize,
    k_parse: usize,
    roots: Vec<Root>,
    clients: Vec<u64>,
    check: Vec<usize>,
    result: usize,
    observe: bool,
    steps: Vec<Step>,
}

fn load(path: &str) -> (Tape, String) {
    let bytes = std::fs::read(path).unwrap_or_else(|e| die(&format!("{path}: {e}")));
    let t: Tape = serde_json::from_slice(&bytes).unwrap_or_else(|e| die(&format!("{path}: {e}")));
    if t.schema != SCHEMA {
        die(&format!("{path}: schema {}, this player reads {SCHEMA}", t.schema));
    }
    let sum = Sha256::digest(&bytes);
    (t, hex(&sum))
}

fn hex(b: &[u8]) -> String {
    b.iter().map(|x| format!("{x:02x}")).collect()
}

fn die(msg: &str) -> ! {
    eprintln!("player (yrs): {msg}");
    std::process::exit(1)
}

fn options(client: Option<u64>) -> Options {
    let mut o = Options::default();
    if let Some(c) = client {
        o.client_id = ClientID::new(c);
    }
    o.offset_kind = OffsetKind::Utf16;
    o
}

#[derive(Clone)]
enum RootRef {
    Text(TextRef),
    Array(ArrayRef),
    Map(MapRef),
}

fn open_roots(doc: &Doc, roots: &[Root]) -> HashMap<String, RootRef> {
    roots
        .iter()
        .map(|r| {
            let h = match r.kind.as_str() {
                "text" => RootRef::Text(doc.get_or_insert_text(r.name.as_str())),
                "array" => RootRef::Array(doc.get_or_insert_array(r.name.as_str())),
                "map" => RootRef::Map(doc.get_or_insert_map(r.name.as_str())),
                k => die(&format!("unknown root kind {k}")),
            };
            (r.name.clone(), h)
        })
        .collect()
}

/// A tape JSON value as yrs stores it: integers as `Number::Int`, which
/// yrs writes as lib0 integers, as yjs and ygo write them.
fn to_any(v: &Value) -> Any {
    match v {
        Value::Null => Any::Null,
        Value::Bool(b) => Any::Bool(*b),
        Value::Number(n) => match n.as_i64() {
            Some(i) => Any::from(i),
            None => Any::from(n.as_f64().unwrap_or(0.0)),
        },
        Value::String(s) => Any::from(s.as_str()),
        Value::Array(xs) => Any::from(xs.iter().map(to_any).collect::<Vec<_>>()),
        Value::Object(m) => {
            Any::from(m.iter().map(|(k, v)| (k.clone(), to_any(v))).collect::<HashMap<_, _>>())
        }
    }
}

/// Values decoded once, outside the timed replay.
fn prepare(t: &Tape) -> Vec<Option<Any>> {
    t.steps.iter().map(|s| s.v.as_ref().map(to_any)).collect()
}

struct Replica {
    doc: Doc,
    roots: HashMap<String, RootRef>,
}

/// Adds up the updates a document emits; plain (not atomic) counters, as
/// the ygo player's: yrs is built without its `sync` feature.
#[derive(Default)]
struct Counter {
    events: usize,
    bytes: usize,
    capture: bool,
    updates: Vec<Vec<u8>>,
}

fn op(txn: &mut TransactionMut, r: &Replica, s: &Step, v: &Option<Any>) {
    match (s.t.as_str(), r.roots.get(&s.r)) {
        ("ti", Some(RootRef::Text(t))) => t.insert(txn, s.i, &s.s),
        ("td", Some(RootRef::Text(t))) => t.remove_range(txn, s.i, s.n),
        ("ai", Some(RootRef::Array(a))) => match v {
            Some(Any::Array(xs)) => a.insert_range(txn, s.i, xs.iter().cloned()),
            _ => die("ai without values"),
        },
        ("ap", Some(RootRef::Array(a))) => match v {
            Some(Any::Array(xs)) => {
                for x in xs.iter() {
                    a.push_back(txn, x.clone());
                }
            }
            _ => die("ap without values"),
        },
        ("ms", Some(RootRef::Map(m))) => {
            m.insert(txn, s.k.as_str(), v.clone().unwrap_or(Any::Null));
        }
        (t, _) => die(&format!("step {t} on root {} of the wrong kind", s.r)),
    }
}

fn replay(t: &Tape, vals: &[Option<Any>], counter: Option<Rc<RefCell<Counter>>>) -> Vec<Replica> {
    let mut docs: Vec<Option<Replica>> = (0..t.clients.len()).map(|_| None).collect();
    let mut i = 0;
    while i < t.steps.len() {
        let s = &t.steps[i];
        match s.t.as_str() {
            "new" => {
                let doc = Doc::with_options(options(Some(t.clients[s.d])));
                if t.observe && s.d == t.result {
                    if let Some(c) = &counter {
                        let c = c.clone();
                        doc.observe_update_v1("bench", move |_, e| {
                            let mut c = c.borrow_mut();
                            c.events += 1;
                            c.bytes += e.update.len();
                            if c.capture {
                                c.updates.push(e.update.clone());
                            }
                        })
                        .unwrap();
                    }
                }
                let roots = open_roots(&doc, &t.roots);
                docs[s.d] = Some(Replica { doc, roots });
            }
            "begin" => {
                let r = docs[s.d].as_ref().unwrap();
                let mut txn = r.doc.transact_mut();
                i += 1;
                while t.steps[i].t != "commit" {
                    op(&mut txn, r, &t.steps[i], &vals[i]);
                    i += 1;
                }
                drop(txn); // commit
            }
            "sync" => {
                let u = docs[s.from]
                    .as_ref()
                    .unwrap()
                    .doc
                    .transact()
                    .encode_state_as_update_v1(&StateVector::default());
                let to = docs[s.to].as_ref().unwrap();
                to.doc
                    .transact_mut()
                    .apply_update(Update::decode_v1(&u).unwrap_or_else(|e| die(&format!("{e}"))))
                    .unwrap_or_else(|e| die(&format!("{e}")));
            }
            t => die(&format!("step {i}: unexpected step {t}")),
        }
        i += 1;
    }
    docs.into_iter().map(|d| d.unwrap()).collect()
}

fn any_json(a: &Any) -> Value {
    match a {
        Any::Null | Any::Undefined => Value::Null,
        Any::Bool(b) => Value::Bool(*b),
        Any::Number(Number::Int(i)) => json!(*i),
        Any::Number(n) => json!(n.as_f64()),
        Any::String(s) => Value::String(s.to_string()),
        Any::Buffer(b) => json!(b.to_vec()),
        Any::Array(xs) => Value::Array(xs.iter().map(any_json).collect()),
        Any::Map(m) => {
            // serde_json's Map keeps keys sorted.
            let mut o = JsonMap::new();
            for (k, v) in m.iter() {
                o.insert(k.clone(), any_json(v));
            }
            Value::Object(o)
        }
        #[allow(unreachable_patterns)]
        _ => Value::Null,
    }
}

fn intervals(mut xs: Vec<(u64, u64)>) -> Vec<[u64; 2]> {
    xs.retain(|r| r.1 > r.0);
    xs.sort();
    let mut out: Vec<[u64; 2]> = Vec::new();
    for (a, b) in xs {
        if let Some(last) = out.last_mut() {
            if a <= last[1] {
                if b > last[1] {
                    last[1] = b;
                }
                continue;
            }
        }
        out.push([a, b]);
    }
    out
}

/// The document's state in tape.Canonical's form.
fn canonical(doc: &Doc, roots: &[Root]) -> Value {
    let handles = open_roots(doc, roots);
    let txn = doc.transact();
    let mut content = JsonMap::new();
    for (name, h) in handles {
        let v = match h {
            RootRef::Text(t) => Value::String(t.get_string(&txn)),
            RootRef::Array(a) => any_json(&a.to_json(&txn)),
            RootRef::Map(m) => any_json(&m.to_json(&txn)),
        };
        content.insert(name, v);
    }
    let snap = txn.snapshot();
    let mut sv = BTreeMap::new();
    for (client, clock) in snap.state_map.iter() {
        sv.insert(client.get().to_string(), *clock as u64);
    }
    let mut ds = BTreeMap::new();
    for (client, ranges) in snap.delete_set.iter() {
        let rs = intervals(ranges.iter().map(|r| (r.start as u64, r.end as u64)).collect());
        if !rs.is_empty() {
            ds.insert(client.get().to_string(), rs);
        }
    }
    json!({ "content": content, "sv": sv, "ds": ds })
}

fn encode_v1(doc: &Doc) -> Vec<u8> {
    doc.transact().encode_state_as_update_v1(&StateVector::default())
}

fn encode_v2(doc: &Doc) -> Vec<u8> {
    doc.transact().encode_state_as_update_v2(&StateVector::default())
}

fn apply_v1(doc: &Doc, b: &[u8]) {
    let u = Update::decode_v1(b).unwrap_or_else(|e| die(&format!("{e}")));
    doc.transact_mut().apply_update(u).unwrap_or_else(|e| die(&format!("{e}")));
}

fn apply_v2(doc: &Doc, b: &[u8]) {
    let u = Update::decode_v2(b).unwrap_or_else(|e| die(&format!("{e}")));
    doc.transact_mut().apply_update(u).unwrap_or_else(|e| die(&format!("{e}")));
}

fn per(start: Instant, k: usize) -> f64 {
    start.elapsed().as_nanos() as f64 / k as f64
}

/// Each timed batch keeps what it makes until it ends; it is dropped after
/// the clock stops, as the ygo player collects its garbage outside the
/// clock (runtime.GC), so neither engine's later batch pays for an earlier
/// one. What a batch allocates itself stays its cost.
/// YGO_CROSS_K ("apply,encode,parse") overrides the tape's batch sizes;
/// run.py sets it after calibrating both engines.
fn batch_sizes(t: &mut Tape) {
    if let Ok(v) = std::env::var("YGO_CROSS_K") {
        let k: Vec<usize> = v.split(',').filter_map(|x| x.trim().parse().ok()).collect();
        if k.len() != 3 || k.iter().any(|&x| x < 1) {
            die(&format!("YGO_CROSS_K={v:?}: want apply,encode,parse"));
        }
        (t.k_apply, t.k_encode, t.k_parse) = (k[0], k[1], k[2]);
    }
}

fn run(path: &str) {
    let (mut t, sum) = load(path);
    batch_sizes(&mut t);
    let vals = prepare(&t);
    // Warm-up: one replay, encoding and parse of each kind, unmeasured.
    {
        let warm = replay(&t, &vals, Some(Rc::new(RefCell::new(Counter::default()))));
        apply_v1(&Doc::with_options(options(None)), &encode_v1(&warm[t.result].doc));
        apply_v2(&Doc::with_options(options(None)), &encode_v2(&warm[t.result].doc));
    }
    let counters: Vec<_> = (0..t.k_apply).map(|_| Rc::new(RefCell::new(Counter::default()))).collect();
    let mut batches = Vec::with_capacity(t.k_apply);
    let start = Instant::now();
    for c in &counters {
        batches.push(replay(&t, &vals, Some(c.clone())));
    }
    let apply_ns = per(start, t.k_apply);
    let (update_events, update_bytes) = {
        let c = counters[0].borrow();
        (c.events, c.bytes)
    };
    let results: Vec<Doc> = batches.into_iter().map(|mut docs| docs.swap_remove(t.result).doc).collect();
    let encode = |f: fn(&Doc) -> Vec<u8>| -> (f64, Vec<u8>) {
        let mut out = Vec::with_capacity(t.k_encode);
        let start = Instant::now();
        for i in 0..t.k_encode {
            out.push(f(&results[i % results.len()]));
        }
        let ns = per(start, t.k_encode);
        (ns, out.swap_remove(0))
    };
    let (encode_v1_ns, v1) = encode(encode_v1);
    let (encode_v2_ns, v2) = encode(encode_v2);
    drop(results);
    let parse = |f: fn(&Doc, &[u8]), b: &[u8]| -> f64 {
        let mut docs = Vec::with_capacity(t.k_parse);
        let start = Instant::now();
        for _ in 0..t.k_parse {
            let d = Doc::with_options(options(None));
            f(&d, b);
            docs.push(d);
        }
        per(start, t.k_parse)
    };
    let parse_v1_ns = parse(apply_v1, &v1);
    let parse_v2_ns = parse(apply_v2, &v2);
    let out = json!({
        "impl": "yrs", "version": "0.28.2", "id": t.id, "tape": sum,
        "k_apply": t.k_apply, "k_encode": t.k_encode, "k_parse": t.k_parse,
        "apply_ns": apply_ns, "encode_v1_ns": encode_v1_ns, "encode_v2_ns": encode_v2_ns,
        "parse_v1_ns": parse_v1_ns, "parse_v2_ns": parse_v2_ns,
        "v1_bytes": v1.len(), "v2_bytes": v2.len(),
        "update_events": update_events, "update_bytes": update_bytes,
    });
    println!("{out}");
}

fn check(path: &str, out: &str) {
    let (t, sum) = load(path);
    let vals = prepare(&t);
    let counter = Rc::new(RefCell::new(Counter { capture: true, ..Default::default() }));
    let docs = replay(&t, &vals, Some(counter.clone()));
    let counter = counter.borrow();
    let mut checked = JsonMap::new();
    for &i in &t.check {
        checked.insert(i.to_string(), canonical(&docs[i].doc, &t.roots));
    }
    let d = &docs[t.result].doc;
    let v1 = encode_v1(d);
    let dir = Path::new(out);
    std::fs::write(dir.join("yrs.v1"), &v1).unwrap();
    std::fs::write(dir.join("yrs.v2"), encode_v2(d)).unwrap();
    if t.observe {
        let mut buf = Vec::new();
        for u in counter.updates.iter() {
            buf.extend_from_slice(&(u.len() as u32).to_le_bytes());
            buf.extend_from_slice(u);
        }
        std::fs::write(dir.join("yrs.updates"), buf).unwrap();
    }
    let report = json!({
        "impl": "yrs", "tape": sum, "docs": checked, "result": t.result.to_string(),
        "v1_sha256": hex(&Sha256::digest(&v1)),
        "update_events": counter.events,
        "update_bytes": counter.bytes,
    });
    std::fs::write(dir.join("yrs.check.json"), report.to_string()).unwrap();
}

fn apply(path: &str, out: &str, from: &str) {
    let (t, _) = load(path);
    let mut res = JsonMap::new();
    for (name, f) in [("v1", apply_v1 as fn(&Doc, &[u8])), ("v2", apply_v2)] {
        let b = std::fs::read(format!("{from}.{name}")).unwrap_or_else(|e| die(&format!("{e}")));
        let d = Doc::with_options(options(None));
        f(&d, &b);
        res.insert(name.to_string(), canonical(&d, &t.roots));
    }
    if let Ok(b) = std::fs::read(format!("{from}.updates")) {
        let d = Doc::with_options(options(None));
        let (mut rest, mut events, mut total) = (&b[..], 0usize, 0usize);
        while !rest.is_empty() {
            if rest.len() < 4 {
                die("truncated updates file");
            }
            let n = u32::from_le_bytes([rest[0], rest[1], rest[2], rest[3]]) as usize;
            if rest.len() < 4 + n {
                die("truncated updates file");
            }
            apply_v1(&d, &rest[4..4 + n]);
            events += 1;
            total += n;
            rest = &rest[4 + n..];
        }
        res.insert("updates".into(), canonical(&d, &t.roots));
        res.insert("update_events".into(), json!(events));
        res.insert("update_bytes".into(), json!(total));
    }
    let base = Path::new(from).file_name().unwrap().to_string_lossy().to_string();
    std::fs::write(Path::new(out).join(format!("yrs-from-{base}.json")), Value::Object(res).to_string()).unwrap();
}

fn main() {
    let args: Vec<String> = std::env::args().collect();
    match (args.len(), args.get(1).map(String::as_str)) {
        (3, Some("run")) => run(&args[2]),
        (4, Some("check")) => check(&args[2], &args[3]),
        (5, Some("apply")) => apply(&args[2], &args[3], &args[4]),
        _ => die("usage: yrs-player run TAPE | check TAPE OUT | apply TAPE OUT FROM"),
    }
}
