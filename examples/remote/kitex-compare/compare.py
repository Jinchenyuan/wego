"""Linux. Run from this directory with Go 1.26+ and Python 3."""
import argparse
import csv
import itertools
import json
import os
from pathlib import Path
import statistics
import subprocess
import tempfile

# A zero connection setting denotes the elastic Kitex long connection pool.
CASES = [
    ("get", 1, 1, 8000),
    ("get", 32, 2, 48000),
    ("get", 128, 2, 48000),
    ("mixed", 32, 2, 20000),
    ("paced", 32, 2, 10000),
    ("raw64", 4, 2, 6400),
    ("rows", 4, 2, 3200),
]
SCALE = [("get", 128, n, 48000) for n in (1, 2, 4, 8)]
# Follow-up at 32 callers. Rotate the five configurations through all positions.
POOL = [("get", 32, n, 48000) for n in (0, 1, 2, 4, 8)]
STEADY = [("steady", 128, 2, 100000)]
TRIOS = list(itertools.permutations(("wego", "grpc", "mux")))
FIELDS = ("round position engine kind workers connections open_tcp calls window errors "
          "elapsed_s success_rps p50_us p95_us p99_us p100_us bytes_op allocs_op "
          "cpu_us_op gc_us_op auto_gc first_us fast_p50_us fast_p95_us fast_p99_us "
          "fast_p100_us scheduled_p50_us scheduled_p95_us scheduled_p99_us "
          "scheduled_p100_us heap_bytes goroutines fds").split()


def measure(binary, engine, kind, workers, connections, calls):
    env = dict(os.environ, ENGINE=engine, CONNECTIONS=str(connections),
               WEGO_WORKERS=str(workers), WEGO_CALLS=str(calls), WEGO_SCENARIO=kind)
    result = subprocess.run([binary, "-test.v", "-test.timeout=90s"], env=env,
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    rows = [json.loads(line.split(" ", 1)[1]) for line in result.stdout.splitlines()
            if line.startswith("MESA_SAMPLE ")]
    counts = [int(line.split()[1]) for line in result.stdout.splitlines()
              if line.startswith("OPEN_TCP ")]
    if (result.returncode or "panic" in result.stdout.lower() or len(counts) != 1
            or len(rows) != (5 if kind == "steady" else 1) or any(r["errors"] for r in rows)):
        raise RuntimeError(result.stdout)
    for row in rows:
        row["open_tcp"] = counts[0]
    return rows


def plan(cases, race=False):
    if cases == POOL:
        for rnd in range(1 if race else len(cases)):
            for pos, (kind, workers, n, calls) in enumerate(cases[rnd:] + cases[:rnd], 1):
                yield (kind, workers, n, "wego" if n else "kitex",
                       200 if race else calls, rnd+1, pos)
        return
    rounds = 1 if race else 2 if cases == STEADY else 6
    for rnd in range(rounds):
        for kind, workers, n, calls in cases:
            order = ("wego", "kitex") if rnd % 2 == 0 else ("kitex", "wego")
            if cases == SCALE:
                order = TRIOS[rnd]
            for pos, engine in enumerate(order, 1):
                yield (kind, workers, 0 if engine == "kitex" else n, engine,
                       max(200, 2 * workers) if race else calls, rnd+1, pos)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    parser.add_argument("--race", action="store_true")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--steady", action="store_true")
    mode.add_argument("--scale", action="store_true")
    mode.add_argument("--pool", action="store_true")
    args = parser.parse_args()
    os.environ["GOMAXPROCS"] = "4"
    cases = STEADY if args.steady else SCALE if args.scale else POOL if args.pool else CASES
    with tempfile.TemporaryDirectory(dir=".", prefix=".bench-") as tmp:
        binary = Path(tmp).resolve() / "compare.test"
        flags = ["-race"] if args.race else []
        subprocess.run(["go", "test", "-mod=readonly", "-c", *flags, "-o", binary], check=True)
        with args.output.open("x", newline="") as out:
            writer = csv.DictWriter(out, FIELDS, lineterminator="\n")
            writer.writeheader()
            for kind, workers, connections, engine, calls, rnd, pos in plan(cases, args.race):
                rows = measure(binary, engine, kind, workers, connections, calls)
                for row in rows:
                    writer.writerow(dict(row, round=rnd, position=pos, engine=engine,
                                         kind=kind, workers=workers, connections=connections,
                                         calls=calls))
                out.flush()
                print(rnd, kind, workers, rows[0]["open_tcp"], engine,
                      round(statistics.median(r["success_rps"] for r in rows)), flush=True)


if __name__ == "__main__":
    main()
