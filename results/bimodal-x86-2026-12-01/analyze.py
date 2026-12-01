#!/usr/bin/env python3
"""#9: claim latency against the uffd faults a claim still takes, by template.

Usage: analyze.py DIR...
       analyze.py -ab DIR_A DIR_B
A DIR holds bimodal/<template>/chunk-*.csv (this directory's before/ and after/)
or template-*.csv (the Mac's fresh-template runs of 2026-11-30). For each
template it prints the claims' p50s, per daemon run and overall, then the
Pearson r and the slope of init against faults over every claim of the DIRs.
"""
import csv
import glob
import math
import os
import statistics as st
import sys


def rows(path):
    return list(csv.DictReader(open(path)))


def med(rs, col):
    return st.median(float(r[col]) for r in rs)


def fit(xs, ys):
    mx, my = st.mean(xs), st.mean(ys)
    sxy = sum((a - mx) * (b - my) for a, b in zip(xs, ys))
    sxx = sum((a - mx) ** 2 for a in xs)
    syy = sum((b - my) ** 2 for b in ys)
    return sxy / math.sqrt(sxx * syy), sxy / sxx


def ab(da, db):
    """Per template: B's ready p50 minus A's, with a 95% bootstrap interval."""
    import random
    random.seed(9)
    for t in sorted(glob.glob(os.path.join(da, "bimodal", "*"))):
        name = os.path.basename(t)
        get = lambda d, c: [float(r[c]) for f in sorted(glob.glob(os.path.join(d, "bimodal", name, "chunk-*.csv"))) for r in rows(f)]
        a, b = get(da, "ready_to_first_exec_ms"), get(db, "ready_to_first_exec_ms")
        fa, fb = get(da, "uffd_faults"), get(db, "uffd_faults")
        diffs = sorted(st.median(random.choices(b, k=len(b))) - st.median(random.choices(a, k=len(a))) for _ in range(10000))
        print(f"{name}: ready p50 A {st.median(a):.2f} ms, B {st.median(b):.2f} ms, B-A {st.median(b) - st.median(a):+.2f} ms "
              f"[{diffs[250]:+.2f}, {diffs[9750]:+.2f}]; faults p50 A {st.median(fa):.0f}, B {st.median(fb):.0f}; claims {len(a)}, {len(b)}")


if sys.argv[1:2] == ["-ab"]:
    ab(sys.argv[2], sys.argv[3])
    sys.exit(0)
xs, ys = [], []
for d in sys.argv[1:]:
    print(f"== {d}")
    groups = {}
    for t in sorted(glob.glob(os.path.join(d, "bimodal", "*"))):
        groups[os.path.basename(t)] = sorted(glob.glob(os.path.join(t, "chunk-*.csv")))
    for f in sorted(glob.glob(os.path.join(d, "template-*.csv"))):
        groups[os.path.basename(f)[:-4]] = [f]
    print(f"{'template':12} {'claims':>6} {'ready p50':>9} {'init':>6} {'faults':>6}  per daemon run: ready p50 / faults p50")
    for name, files in groups.items():
        all_rows = [r for f in files for r in rows(f)]
        per = " ".join(f"{med(rows(f), 'ready_to_first_exec_ms'):.1f}/{med(rows(f), 'uffd_faults'):.0f}" for f in files)
        print(f"{name:12} {len(all_rows):6} {med(all_rows, 'ready_to_first_exec_ms'):9.2f} "
              f"{med(all_rows, 'phase_init_ms'):6.2f} {med(all_rows, 'uffd_faults'):6.0f}  {per}")
        xs += [float(r["uffd_faults"]) for r in all_rows]
        ys += [float(r["phase_init_ms"]) for r in all_rows]
if len(set(xs)) > 1:
    r, slope = fit(xs, ys)
    print(f"over {len(xs)} claims: r(faults, init) = {r:.2f}, slope {1000 * slope:.1f} us a fault")
