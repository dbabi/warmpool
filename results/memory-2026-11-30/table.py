#!/usr/bin/env python3
"""Per-config memory table from memprobe.jsonl (stdlib only).

Usage: python3 -I table.py run2/memprobe.jsonl

For each "<config> pool=<n> after" probe it takes the last "before" probe of
the same pair, and prints per-VM medians (RSS, PSS, cgroup memory.current),
the drop in MemAvailable over the pool, VMs per GiB (pooled VMs / that drop),
and with KSM the pages it shares and the CPU time ksmd used in between.
"""
import json
import statistics
import sys

before, rows = {}, []
for line in open(sys.argv[1]):
    r = json.loads(line)
    name, _, when = r["label"].rpartition(" ")
    if when == "before":
        before[name] = r
    elif when == "after" and name in before:
        rows.append((name, before[name], r))

print("| config | pool | RSS/VM MiB | PSS/VM MiB | cgroup/VM MiB | MemAvailable drop MiB | MiB/VM | VMs per GiB | KSM sharing MiB | ksmd CPU s |")
print("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|")
for name, b, a in rows:
    config, pool = name.split(" pool=")
    vms = a["vms"] or []
    n = len(vms)
    med = lambda k, d: statistics.median(v[k] for v in vms) / d if vms else 0
    drop = (b["mem_available_kib"] - a["mem_available_kib"]) / 1024
    ksm_a, ksm_b = a.get("ksm") or {}, b.get("ksm") or {}
    sharing = ksm_a.get("pages_sharing", 0) * 4 / 1024
    cpu = ksm_a.get("ksmd_cpu_ms")
    cpu = "" if cpu is None or "ksmd_cpu_ms" not in ksm_b else f"{(cpu - ksm_b['ksmd_cpu_ms']) / 1000:.2f}"
    print(f"| {config} | {pool} | {med('rss_kib', 1024):.1f} | {med('pss_kib', 1024):.1f} | "
          f"{med('cgroup_memory_current', 1 << 20):.1f} | {drop:.0f} | {drop / n if n else 0:.1f} | "
          f"{n / (drop / 1024) if drop > 0 else float('inf'):.0f} | {sharing:.0f} | {cpu} |")
