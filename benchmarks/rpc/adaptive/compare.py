"""Run the same loopback workload on two compiled Go test binaries."""
import csv
import itertools
import os
import statistics
import subprocess
import sys

baseline, current = sys.argv[1:]
cases = {
    "before": (baseline, "TestHealthy"),
    "off": (current, "TestHealthy"),
    "on": (current, "TestHealthyWithIsolation"),
}
results = {case: [] for case in cases}
out = csv.writer(sys.stdout, lineterminator="\n")
out.writerow(["round", "mode", "qps", "p99_us", "bytes", "allocs"])
orders = list(itertools.permutations(cases)) * 2
for i, order in enumerate(orders, 1):
    for case in order:
        exe, test = cases[case]
        run = subprocess.check_output(
            [exe, "-test.v", "-test.run", f"^{test}$"],
            env=dict(os.environ, GOMAXPROCS="4", WEGO_OUTLIER_BENCH="1"),
            text=True,
        )
        row = run.split("sample ")[1].splitlines()[0].split(",")
        out.writerow([i, case, *row])
        results[case].append(list(map(float, row)))
for case, rows in results.items():
    print(case, *[statistics.median(col) for col in zip(*rows)], file=sys.stderr)
