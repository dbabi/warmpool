#!/usr/bin/env python3
"""Per config and template, over all chunks: python3 -I table.py (in this dir)."""
import csv, glob, os, statistics

def pct(v, p):
    v = sorted(v)
    return v[min(len(v) - 1, int(p / 100 * len(v)))] if v else float("nan")

os.chdir(os.path.dirname(os.path.abspath(__file__)))
print("| config | template | creates | hits | misses | errors | ready p50 ms | ready p99 ms | hit p50 ms | miss p50 ms |")
print("|---|---|---:|---:|---:|---:|---:|---:|---:|---:|")
for cfg in ["fixed", "fixed-both", "auto"]:
    rows = [r for f in sorted(glob.glob(f"{cfg}/chunk-*.csv")) for r in csv.DictReader(open(f))]
    for t in sorted({r["template"] for r in rows}):
        rs = [r for r in rows if r["template"] == t]
        ok = [r for r in rs if not r["error"]]
        ready = [float(r["ready_to_first_exec_ms"]) for r in ok]
        hit = [float(r["ready_to_first_exec_ms"]) for r in ok if r["source"] == "warm"]
        miss = [float(r["ready_to_first_exec_ms"]) for r in ok if r["source"] != "warm"]
        f = lambda v: "" if not v else f"{statistics.median(v):.1f}"
        print(f"| {cfg} | {t} | {len(rs)} | {len(hit)} | {len(miss)} | {len(rs) - len(ok)} | {f(ready)} | {pct(ready, 99):.1f} | {f(hit)} | {f(miss)} |")
