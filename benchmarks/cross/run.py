#!/usr/bin/env python3
"""Driver of the cross-implementation benchmark: ygo against yrs on the
crdt-benchmarks workloads, both engines replaying the same tapes
(BENCHMARKS.md, "Same-machine comparison with yrs").

usage: run.py check [IDS...]            correctness only (CI): both engines
                                        reach the same canonical state, and
                                        each applies the other's output
       run.py bench [--pairs N] [IDS...]  check, then N alternating pairs of
                                        timed runs per tape; writes
                                        out/samples.csv and out/report.md

Needs Go, a Rust toolchain (cargo) and, for B4/B4x, testdata/b4-trace.json
(node testdata/gen/fetch-b4-trace.mjs). With YGO_CROSS_REQUIRE_TRACE=1 (CI) a
missing trace is an error rather than B4 and B4x left out.
"""
import csv
import json
import os
import platform
import random
import shutil
import statistics
import subprocess
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
OUT = os.path.join(HERE, "out")
TAPES = os.path.join(OUT, "tapes")
TRACE = os.path.join(ROOT, "testdata", "b4-trace.json")
YGO = os.path.join(OUT, "player-ygo")
YRS = os.path.join(HERE, "yrs", "target", "release", "yrs-player")
METRICS = ["apply_ns", "encode_v1_ns", "encode_v2_ns", "parse_v1_ns", "parse_v2_ns"]
ORDER = ["B1.1", "B1.2", "B1.3", "B1.4", "B1.5", "B1.6", "B1.7", "B1.8", "B1.9", "B1.10", "B1.11",
         "B2.1", "B2.2", "B2.3", "B2.4", "B3.1", "B3.2", "B3.3", "B3.4", "B4", "B4x", "U.1"]
# Checked, never timed: U.1 exercises UTF-16 offsets the ASCII workloads do not.
CHECK_ONLY = {"U.1"}


def sh(cmd, cwd=None, env=None):
    p = subprocess.run(cmd, cwd=cwd, env=env, capture_output=True, text=True)
    if p.returncode != 0:
        sys.exit(f"run.py: {' '.join(cmd)} failed:\n{p.stdout}{p.stderr}")
    return p.stdout


def build():
    env = dict(os.environ, GOWORK="off")
    os.makedirs(OUT, exist_ok=True)
    sh(["go", "build", "-o", os.path.join(OUT, "gen"), "./gen"], cwd=HERE, env=env)
    sh(["go", "build", "-o", YGO, "./player"], cwd=HERE, env=env)
    sh(["cargo", "build", "--release", "--quiet"], cwd=os.path.join(HERE, "yrs"))
    # Tapes are written afresh every run: a stale tape cannot be measured.
    shutil.rmtree(TAPES, ignore_errors=True)
    args = [os.path.join(OUT, "gen"), TAPES]
    if os.path.exists(TRACE):
        args.append(TRACE)
    elif os.environ.get("YGO_CROSS_REQUIRE_TRACE") == "1":
        sys.exit(f"run.py: {TRACE} is missing (node testdata/gen/fetch-b4-trace.mjs)")
    return sh(args).split()


def load(path):
    with open(path) as f:
        return json.load(f)


def typed(v):
    """v with every value tagged by its JSON type, so comparisons do not
    take Python's False == 0 or 1 == 1.0 for equality."""
    if isinstance(v, bool):
        return ("bool", v)
    if isinstance(v, int):
        return ("int", v)
    if isinstance(v, float):
        return ("float", v)
    if isinstance(v, str):
        return ("str", v)
    if v is None:
        return ("null",)
    if isinstance(v, list):
        return ("list", tuple(typed(x) for x in v))
    return ("object", tuple(sorted((k, typed(x)) for k, x in v.items())))


def same(a, b):
    return typed(a) == typed(b)


def check(tid):
    """Both engines replay the tape; their checked documents must match in
    canonical form (and the tape's expected content), and each engine must
    reach the same state from the other's V1, V2 and emitted updates."""
    tape = os.path.join(TAPES, tid + ".json")
    work = os.path.join(OUT, "check", tid)
    shutil.rmtree(work, ignore_errors=True)
    os.makedirs(work)
    sh([YGO, "check", tape, work])
    sh([YRS, "check", tape, work])
    sh([YGO, "apply", tape, work, os.path.join(work, "yrs")])
    sh([YRS, "apply", tape, work, os.path.join(work, "ygo")])
    t = load(tape)
    eng = {e: load(os.path.join(work, e + ".check.json")) for e in ("ygo", "yrs")}
    problems = []
    if eng["ygo"]["tape"] != eng["yrs"]["tape"]:
        problems.append("the engines read different tapes")
    if not same(eng["ygo"]["docs"], eng["yrs"]["docs"]):
        for d in eng["ygo"]["docs"]:
            a, b = eng["ygo"]["docs"][d], eng["yrs"]["docs"].get(d)
            for part in ("content", "sv", "ds"):
                if b is None or not same(a[part], b[part]):
                    problems.append(f"document {d}: {part} differs")
    for e, r in eng.items():
        docs = list(r["docs"].values())
        # The checked documents are peers that must have converged (B2).
        for d in docs[1:]:
            if not same(d, docs[0]):
                problems.append(f"{e}: the checked documents did not converge")
                break
        for d, c in r["docs"].items():
            for root, want in (t.get("expect") or {}).items():
                if not same(c["content"].get(root), want):
                    problems.append(f"{e} document {d}: {root} is not the expected content")
    for dst, src in (("ygo", "yrs"), ("yrs", "ygo")):
        got = load(os.path.join(work, f"{dst}-from-{src}.json"))
        want = eng[src]["docs"][eng[src]["result"]]
        for form in ("v1", "v2"):
            if not same(got[form], want):
                problems.append(f"{dst} applying {src}'s {form} reaches another state")
        if t.get("observe"):
            if not same(got.get("updates"), want):
                problems.append(f"{dst} replaying {src}'s updates reaches another state")
            if got.get("update_events") != eng[src]["update_events"] or got.get("update_bytes") != eng[src]["update_bytes"]:
                problems.append(f"{dst} read {got.get('update_events')} updates of {src}'s {eng[src]['update_events']}")
    if t.get("observe") and (eng["ygo"]["update_events"], eng["ygo"]["update_bytes"]) != (eng["yrs"]["update_events"], eng["yrs"]["update_bytes"]):
        problems.append("the engines emitted different update counts or bytes "
                        f"({eng['ygo']['update_events']}/{eng['ygo']['update_bytes']} vs {eng['yrs']['update_events']}/{eng['yrs']['update_bytes']})")
    same_bytes = eng["ygo"]["v1_sha256"] == eng["yrs"]["v1_sha256"]
    return problems, same_bytes


def quartiles(xs):
    q = statistics.quantiles(xs, n=4, method="inclusive")
    return q[0], q[2]


def bootstrap(ratios, rounds=2000):
    rng = random.Random(20261213)
    meds = sorted(statistics.median(rng.choices(ratios, k=len(ratios))) for _ in range(rounds))
    return meds[int(0.025 * rounds)], meds[int(0.975 * rounds) - 1]


def environment():
    def out(cmd):
        try:
            return subprocess.run(cmd, capture_output=True, text=True).stdout.strip()
        except OSError:
            return ""
    model = out(["sysctl", "-n", "hw.model"]) or platform.machine()
    cpu = out(["sysctl", "-n", "machdep.cpu.brand_string"]) or platform.processor()
    return {
        "date": out(["date", "-u", "+%Y-%m-%d %H:%M UTC"]),
        "machine": f"{model}, {cpu}".strip(", "),
        "os": f"{platform.system()} {platform.release()}",
        "go": out(["go", "version"]),
        "GOGC": os.environ.get("GOGC", "default (100)"),
        "rustc": out(["rustc", "--version"]),
        "yrs": "0.28.2 (cargo --release, defaults)",
        "ygo": out(["git", "-C", ROOT, "rev-parse", "--short", "HEAD"]),
        "power": out(["pmset", "-g", "batt"]).splitlines()[0] if out(["pmset", "-g", "batt"]) else "",
        "load": out(["sysctl", "-n", "vm.loadavg"]) or out(["uptime"]),
    }


MIN_BATCH_NS = 10e6
KINDS = (("k_apply", ["apply_ns"]), ("k_encode", ["encode_v1_ns", "encode_v2_ns"]), ("k_parse", ["parse_v1_ns", "parse_v2_ns"]))


def run_player(engine, tape, ks):
    env = dict(os.environ, YGO_CROSS_K=",".join(str(k) for k in ks))
    return json.loads(sh([YGO if engine == "ygo" else YRS, "run", tape], env=env))


def calibrate(tape):
    """Batch sizes, the same for both engines, under which every timed
    batch of either engine takes at least MIN_BATCH_NS: start from the
    tape's and grow each kind until both engines' batches are long enough."""
    t = load(tape)
    ks = [t["k_apply"], t["k_encode"], t["k_parse"]]
    for _ in range(4):
        runs = [run_player(e, tape, ks) for e in ("ygo", "yrs")]
        grown = False
        for i, (_, metrics) in enumerate(KINDS):
            shortest = min(r[m] * ks[i] for r in runs for m in metrics)
            if shortest < MIN_BATCH_NS:
                ks[i] = int(ks[i] * MIN_BATCH_NS / max(shortest, 1) * 1.2) + 1
                grown = True
        if not grown:
            return ks
    return ks


def bench(ids, pairs):
    rows = []
    for tid in ids:
        tape = os.path.join(TAPES, tid + ".json")
        ks = calibrate(tape)
        for p in range(pairs):
            order = ("ygo", "yrs") if p % 2 == 0 else ("yrs", "ygo")
            for e in order:
                r = run_player(e, tape, ks)
                r["pair"], r["first"] = p, order[0]
                rows.append(r)
        short = [m for r in rows if r["id"] == tid for kind, ms_ in KINDS for m in ms_ if r[m] * r[kind] < MIN_BATCH_NS]
        print(f"{tid}: {pairs} pairs, k = {ks}" + (f", {len(short)} batches under 10 ms" if short else ""), flush=True)
    with open(os.path.join(OUT, "samples.csv"), "w", newline="") as f:
        w = csv.DictWriter(f, fieldnames=["id", "impl", "pair", "first", "k_apply", "k_encode", "k_parse"] + METRICS +
                           ["v1_bytes", "v2_bytes", "update_events", "update_bytes", "version", "tape"],
                           extrasaction="ignore")
        w.writeheader()
        w.writerows(rows)
    return rows


def ms(ns):
    v = ns / 1e6
    return f"{v:,.1f}" if v >= 10 else f"{v:.3g}"


def report(rows, env, same):
    lines = ["# ygo against yrs, same machine", ""]
    lines += [f"- {k}: {v}" for k, v in env.items()]
    lines += ["", "Median of the paired runs in ms; ratio = ygo / yrs, the median of the per-pair ratios with a "
              "bootstrap 95% interval. A row marked `~` had a spread (IQR / median) over 10% for an engine. "
              "Each value is the mean over a timed batch of at least 10 ms (sizes calibrated on both engines, "
              "the same for both). `encode` encodes the replayed documents again and again (neither engine "
              "caches a full-state encoding): a repeated encode, not the first one after the edits.", ""]
    ids = [i for i in ORDER if any(r["id"] == i for r in rows)]
    for m in METRICS:
        lines += [f"## {m[:-3]}", "", "| ID | ygo | yrs | ygo / yrs | 95% |", "|---|---:|---:|---:|---|"]
        for tid in ids:
            by = {e: [r for r in rows if r["id"] == tid and r["impl"] == e] for e in ("ygo", "yrs")}
            med = {e: statistics.median(x[m] for x in by[e]) for e in by}
            spread = any((lambda q: (q[1] - q[0]) / med[e] if med[e] else 0)(quartiles([x[m] for x in by[e]])) > 0.10 for e in by)
            pairs = {}
            for r in by["ygo"] + by["yrs"]:
                pairs.setdefault(r["pair"], {})[r["impl"]] = r[m]
            ratios = [v["ygo"] / v["yrs"] for v in pairs.values() if v.get("yrs")]
            lo, hi = bootstrap(ratios)
            mark = " ~" if spread else ""
            lines.append(f"| {tid}{mark} | {ms(med['ygo'])} | {ms(med['yrs'])} | {statistics.median(ratios):.2f} | {lo:.2f}-{hi:.2f} |")
        lines.append("")
    lines += ["## sizes (bytes)", "", "| ID | V1 ygo | V1 yrs | V2 ygo | V2 yrs | updates ygo | updates yrs | same V1 bytes |",
              "|---|---:|---:|---:|---:|---:|---:|---|"]
    for tid in ids:
        r = {e: next(x for x in rows if x["id"] == tid and x["impl"] == e) for e in ("ygo", "yrs")}
        up = lambda x: f"{x['update_bytes']:,}" if x["update_events"] else "-"
        lines.append(f"| {tid} | {r['ygo']['v1_bytes']:,} | {r['yrs']['v1_bytes']:,} | {r['ygo']['v2_bytes']:,} | "
                     f"{r['yrs']['v2_bytes']:,} | {up(r['ygo'])} | {up(r['yrs'])} | {'yes' if same[tid] else 'no'} |")
    text = "\n".join(lines) + "\n"
    with open(os.path.join(OUT, "report.md"), "w") as f:
        f.write(text)
    print(text)


def main():
    args = sys.argv[1:]
    if not args or args[0] not in ("check", "bench"):
        sys.exit(__doc__)
    mode, args = args[0], args[1:]
    pairs = 20
    if args[:1] == ["--pairs"]:
        pairs, args = int(args[1]), args[2:]
    built = build()
    missing = [i for i in args if i not in built]
    if missing:
        sys.exit(f"run.py: no tape for {', '.join(missing)} (B4 and B4x need {TRACE})")
    ids = [i for i in ORDER if i in built and (not args or i in args)]
    if not ids:
        sys.exit("run.py: no tapes to run")
    if "B4" not in built:
        print(f"run.py: {TRACE} is missing: B4 and B4x are left out", flush=True)
    same, failed = {}, False
    for tid in ids:
        problems, same[tid] = check(tid)
        print(f"{tid}: {'ok' if not problems else 'FAIL'}{'' if same[tid] else ' (V1 bytes differ, states equal)'}", flush=True)
        for p in problems:
            print(f"  {p}")
        failed = failed or bool(problems)
    if failed:
        sys.exit("run.py: the engines disagree")
    if mode == "bench":
        env = environment()
        timed = [i for i in ids if i not in CHECK_ONLY]
        report(bench(timed, pairs), env, same)


if __name__ == "__main__":
    main()
