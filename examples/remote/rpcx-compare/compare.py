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

CASES = [
    ("get", 1, 1, 8000),
    ("get", 32, 1, 48000),
    ("get", 128, 1, 48000),
    ("get", 32, 2, 48000),
    ("get", 128, 2, 48000),
    ("mixed", 32, 1, 20000),
    ("paced", 32, 1, 10000),
    ("raw64", 4, 1, 6400),
    ("rows", 4, 1, 3200),
]
SCALE = [("get", 128, n, 100000) for n in (1, 2, 4, 8)]
TRIOS = list(itertools.permutations(("rpcx", "wego", "msgpack")))
FIELDS = ("round position engine kind workers connections calls window errors "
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
    if result.returncode or len(rows) != (5 if kind == "steady" else 1) or any(r["errors"] for r in rows):
        raise RuntimeError(result.stdout)
    return rows


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path)
    parser.add_argument("--race", action="store_true")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--steady", action="store_true")
    mode.add_argument("--scale", action="store_true")
    args = parser.parse_args()
    os.environ["GOMAXPROCS"] = "4"
    cases = [("steady", 128, n, 100000) for n in (1, 2)] if args.steady else CASES
    rounds = 1 if args.race else 2 if args.steady else 6
    if args.scale:
        cases, rounds = SCALE, 1 if args.race else 4
    with tempfile.TemporaryDirectory(dir=".", prefix=".bench-") as tmp:
        binary = Path(tmp).resolve() / "compare.test"
        flags = ["-race"] if args.race else []
        subprocess.run(["go", "test", "-mod=readonly", "-c", *flags, "-o", binary], check=True)
        with args.output.open("x", newline="") as out:
            writer = csv.DictWriter(out, FIELDS, lineterminator="\n")
            writer.writeheader()
            for rnd in range(rounds):
                for kind, workers, connections, calls in cases:
                    order = ("wego", "rpcx") if rnd % 2 == 0 else ("rpcx", "wego")
                    if kind == "get" and workers == 32:
                        order = TRIOS[rnd]
                    if args.race:
                        calls = max(200, 2 * workers)
                    for pos, engine in enumerate(order, 1):
                        rows = measure(binary, engine, kind, workers, connections, calls)
                        for row in rows:
                            writer.writerow(dict(row, round=rnd+1, position=pos, engine=engine,
                                                kind=kind, workers=workers, connections=connections,
                                                calls=calls))
                        out.flush()
                        print(rnd+1, kind, workers, connections, engine,
                              round(statistics.median(r["success_rps"] for r in rows)), flush=True)


if __name__ == "__main__":
    main()
