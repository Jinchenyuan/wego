"""Validate and summarize the full benchmark runs in this directory."""
import csv
import math
import statistics
import sys
from collections import defaultdict

from compare import CASES, POOL, SCALE, STEADY, plan

METRICS = ["success_rps", "p50_us", "p95_us", "p99_us", "cpu_us_op",
           "bytes_op", "allocs_op", "fast_p99_us", "scheduled_p99_us"]


def summarize(path, cases, writer):
    expected = {
        (case, workers, n, engine, calls, rnd, window, position)
        for case, workers, n, engine, calls, rnd, position in plan(cases)
        for window in range(1, 6 if case == "steady" else 2)
    }
    groups = defaultdict(list)
    with open(path, newline="") as src:
        for row in csv.DictReader(src):
            key = (row["kind"], int(row["workers"]), int(row["connections"]), row["engine"])
            sample = key + tuple(int(row[k]) for k in ("calls", "round", "window", "position"))
            if sample not in expected:
                raise ValueError(f"duplicate or unexpected sample: {sample}")
            expected.remove(sample)
            if int(row["errors"]) or not math.isclose(
                    int(row["calls"]) / float(row["elapsed_s"]), float(row["success_rps"])):
                raise ValueError(f"failed sample: {sample}")
            times = [float(row[f"p{p}_us"]) for p in (50, 95, 99, 100)]
            if min(times) <= 0 or times != sorted(times):
                raise ValueError(f"invalid latency: {sample}")
            sockets = int(row["open_tcp"])
            if sockets < 1 or (key[2] and sockets != key[2]):
                raise ValueError(f"invalid TCP count: {sample}")
            groups[key].append(row)
    if expected:
        raise ValueError(f"missing {len(expected)} samples")
    for key, rows in groups.items():
        medians = [round(statistics.median(float(r[m]) for r in rows), 3)
                   if rows[0][m] else "" for m in METRICS]
        tcp = [int(r["open_tcp"]) for r in rows]
        writer.writerow([path, *key, min(tcp), max(tcp), sum(int(r["calls"]) for r in rows), *medians])


if __name__ == "__main__":
    output = csv.writer(sys.stdout, lineterminator="\n")
    output.writerow(["file", "kind", "workers", "connections", "engine",
                     "min_tcp", "max_tcp", "calls", *METRICS])
    summarize("samples.csv", CASES, output)
    summarize("pool.csv", POOL, output)
    summarize("scale.csv", SCALE, output)
    summarize("steady.csv", STEADY, output)
