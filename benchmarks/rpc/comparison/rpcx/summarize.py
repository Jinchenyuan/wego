"""Validate and summarize the two full benchmark runs in this directory."""
import csv
import math
import statistics
import sys
from collections import defaultdict

from compare import CASES, SCALE, TRIOS

METRICS = ["success_rps", "p50_us", "p95_us", "p99_us", "cpu_us_op",
           "bytes_op", "allocs_op", "fast_p99_us", "scheduled_p99_us"]


def summarize(path, cases, rounds, windows, writer):
    expected = set()
    for case, workers, connections, calls in cases:
        for rnd in range(1, rounds + 1):
            order = ("wego", "rpcx") if rnd % 2 else ("rpcx", "wego")
            if case == "get" and workers == 32:
                order = TRIOS[rnd - 1]
            for position, engine in enumerate(order, 1):
                for window in range(1, windows + 1):
                    expected.add((case, workers, connections, engine, calls, rnd, window, position))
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
            groups[key].append(row)
    if expected:
        raise ValueError(f"missing {len(expected)} samples")
    for key, rows in groups.items():
        medians = [round(statistics.median(float(r[m]) for r in rows), 3)
                   if rows[0][m] else "" for m in METRICS]
        writer.writerow([path, *key, sum(int(r["calls"]) for r in rows), *medians])


if __name__ == "__main__":
    output = csv.writer(sys.stdout, lineterminator="\n")
    output.writerow(["file", "kind", "workers", "connections", "engine", "calls", *METRICS])
    summarize("samples.csv", CASES, 6, 1, output)
    summarize("scale.csv", SCALE, 4, 1, output)
    summarize("steady.csv", [("steady", 128, n, 100000) for n in (1, 2)], 2, 5, output)
