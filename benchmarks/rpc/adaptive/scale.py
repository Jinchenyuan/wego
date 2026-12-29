"""Run each loopback cluster in a new process. See scale.md."""
import csv
import os
import subprocess
import sys

baseline, current, rounds, *modes = sys.argv[1:]
out = csv.writer(sys.stdout, lineterminator="\n")
out.writerow(["mode", "nodes", "decay", "round", "policy", "qps", "p50_us", "p95_us",
              "p99_us", "calls", "failed", "slow_hits", "bytes", "allocs",
              "first_isolation_ms", "isolations", "probes", "recovery_ms", "distribution"])


def measure(mode, nodes, decay, count, cases):
    for i in range(count):
        start = i % len(cases)
        order = cases[start:] + cases[:start]
        if len(cases) > 2 and i // len(cases) % 2:
            order.reverse()
        for case in order:
            exe, test, policy = (baseline, "TestScaleBaseline", "both") if case == "p1" else (
                current, "TestScale", case)
            env = dict(os.environ, GOMAXPROCS="4", WEGO_SCALE=mode, WEGO_NODES=str(nodes),
                       WEGO_POLICY=policy, WEGO_DECAY=decay)
            run = subprocess.run([exe, "-test.v", "-test.run", f"^{test}$"],
                                 env=env, text=True, stdout=subprocess.PIPE)
            if run.returncode or "scale " not in run.stdout:
                sys.exit(run.stdout)
            row = run.stdout.split("scale ")[1].splitlines()[0].split(",")
            out.writerow([mode, nodes, decay, i+1, case, *row])
            sys.stdout.flush()


for mode in modes or ["healthy", "slow25", "slow50", "timeout25", "timeout50", "recovery"]:
    if mode == "recovery":
        for decay in ["100ms", "1s", "10s"]:
            measure(mode, 4, decay, int(rounds), ["adaptive", "both"])
        continue
    cases = ["rr", "least", "p2c", "adaptive", "both"]
    if mode == "healthy":
        cases.append("observed")
        if baseline != "-":
            cases.insert(0, "p1")
    for nodes in [4, 8, 32]:
        measure(mode, nodes, "10s", int(rounds), cases)
