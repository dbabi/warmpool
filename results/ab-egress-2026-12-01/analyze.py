#!/usr/bin/env python3
"""docs/design/egress.md, 10.1 and 10.4: summaries, bootstrap intervals and
the design's pass conditions, from claim.sh's chunks and egress-bench's
calls.json.

Usage: analyze.py claim DIR        DIR holds <config>/<arm>/chunk-*.csv
       analyze.py calls FILE.json

10.1 passes when, for both configs: B matches A within noise (the 95%
bootstrap interval of B - A at p50 holds 0), C's egress phase has a p99
under 1 ms, and the interval of C - B at p50 holds 0 or stays under 2 ms.
"""
import csv
import glob
import json
import os
import random
import statistics as st
import sys

CONFIGS = ["warm-best", "restore-uffd-ws"]
COLS = ["ready_to_first_exec_ms", "create_ms", "destroy_ms", "phase_egress-bind_ms", "phase_egress_ms"]


def pct(v, p):
    """Nearest rank, as internal/stats does."""
    s = sorted(v)
    return s[max(1, -(-len(s) * p // 100)) - 1]


def boot(a, b, n=10000, seed=6):
    """b's p50 minus a's, and its 95% bootstrap interval."""
    rnd = random.Random(seed)
    d = sorted(st.median(rnd.choices(b, k=len(b))) - st.median(rnd.choices(a, k=len(a))) for _ in range(n))
    return st.median(b) - st.median(a), d[n * 25 // 1000], d[n * 975 // 1000]


def column(rows, c):
    return [float(r[c]) for r in rows if r.get(c, "") != ""]


def claim(d):
    ok = True
    for cfg in CONFIGS:
        arms = {}
        for v in "ABC":
            arms[v] = [r for f in sorted(glob.glob(os.path.join(d, cfg, v, "chunk-*.csv"))) for r in csv.DictReader(open(f))]
        print(f"== {cfg}")
        print(f"{'':26}" + " ".join(f"{c[:-3]:>30}" for c in COLS))
        print(f"{'arm':4} {'n':>4} {'sources':16} " + " ".join(f"{'p50':>10}{'p90':>10}{'p99':>10}" for _ in COLS) + "  (ms)")
        for v, rows in arms.items():
            src = ",".join(f"{s}:{sum(1 for r in rows if r['source'] == s)}" for s in sorted({r["source"] for r in rows}))
            cells = []
            for c in COLS:
                x = column(rows, c)
                cells.append(f"{pct(x, 50):10.3f}{pct(x, 90):10.3f}{pct(x, 99):10.3f}" if x else f"{'-':>30}")
            print(f"{v:4} {len(rows):4} {src:16} " + " ".join(cells))
        ready = {v: column(rows, "ready_to_first_exec_ms") for v, rows in arms.items()}
        if not all(ready.values()):
            print("missing an arm")
            ok = False
            continue
        ba, ba_lo, ba_hi = boot(ready["A"], ready["B"])
        cb, cb_lo, cb_hi = boot(ready["B"], ready["C"])
        egress = column(arms["C"], "phase_egress_ms")
        checks = {
            f"B matches A within noise: B - A = {ba:+.3f} ms [{ba_lo:+.3f}, {ba_hi:+.3f}] holds 0": ba_lo <= 0 <= ba_hi,
            f"C's egress phase p99 {pct(egress, 99) if egress else float('nan'):.3f} ms < 1 ms": bool(egress) and pct(egress, 99) < 1,
            f"C - B = {cb:+.3f} ms [{cb_lo:+.3f}, {cb_hi:+.3f}] holds 0 or stays under 2 ms": cb_lo <= 0 <= cb_hi or cb_hi < 2,
        }
        for k, v in checks.items():
            print(("PASS " if v else "FAIL ") + k)
            ok = ok and v
    print(f"overall: pass={str(ok).lower()}")


def calls(path):
    r = json.load(open(path))
    g, h = [x / 1000 for x in r["guest_us"]], [x / 1000 for x in r["host_us"]]
    for name, v in (("guest, through the tap and the relay", g), ("host, straight to gw.sock", h)):
        print(f"{name}: n {len(v)}, p50 {pct(v, 50):.3f} ms, p90 {pct(v, 90):.3f}, p99 {pct(v, 99):.3f}")
    d, lo, hi = boot(h, g)
    print(f"added at p50: {d:+.3f} ms [{lo:+.3f}, {hi:+.3f}] (design's expectation: 0.1-0.3 ms under nesting)")


if __name__ == "__main__":
    if len(sys.argv) != 3 or sys.argv[1] not in ("claim", "calls"):
        sys.exit(__doc__)
    {"claim": claim, "calls": calls}[sys.argv[1]](sys.argv[2])
