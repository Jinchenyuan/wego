"""Compare independently built P0 and P1 Go test binaries."""
import csv
import os
import statistics
import subprocess
import sys

baseline, current, rounds, *modes = sys.argv[1:]
out = csv.writer(sys.stdout, lineterminator="\n")
out.writerow(["mode", "round", "policy", "qps", "p50_us", "p95_us", "p99_us",
              "calls", "b_calls", "failed", "bytes", "allocs", "recovery_ms"])
for mode in modes or ["healthy", "slow", "serial", "mixed", "timeout", "recovery"]:
    cases = ["rr", "least", "p2c", "adaptive", "both"]
    if mode == "healthy" and baseline != "-":
        cases.insert(0, "baseline")
    rows = {case: [] for case in cases}
    for i in range(int(rounds)):
        order = cases[i % len(cases):] + cases[:i % len(cases)]
        if i // len(cases) % 2:
            order.reverse()
        for case in order:
            exe, test = (baseline, "^TestRoutingBaseline$") if case == "baseline" else (
                current, f"^TestRoutingPolicies$/^{case}$")
            run = subprocess.run([exe, "-test.v", "-test.run", test],
                                 env=dict(os.environ, GOMAXPROCS="4", WEGO_ROUTING_BENCH=mode),
                                 text=True, stdout=subprocess.PIPE)
            if run.returncode or "routing " not in run.stdout:
                sys.exit(run.stdout)
            row = run.stdout.split("routing ")[1].splitlines()[0].split(",")
            out.writerow([mode, i + 1, case, *row])
            sys.stdout.flush()
            rows[case].append(list(map(float, row)))
    for case, data in rows.items():
        print(mode, case, *[round(statistics.median(col), 3) for col in zip(*data)], file=sys.stderr)
