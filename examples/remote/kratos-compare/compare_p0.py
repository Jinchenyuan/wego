"""Compare a saved pre-change protobuf test binary, this checkout and Kratos."""
import csv
import itertools
import os
from pathlib import Path
import subprocess
import sys
import tempfile

sys.dont_write_bytecode = True
from compare import HERE, base

# The same application, worker timing and etcd lifecycle as compare.py.
CASES = [
    ("get", 1, 5000, "wego-pb", "kratos"),
    ("get", 32, 32000, "wego-1", "kratos"),
    ("get", 128, 32000, "wego-1", "kratos"),
    ("get", 32, 32000, "wego-pb", "kratos-2"),
    ("get", 128, 32000, "wego-pb", "kratos-2"),
    ("mixed", 32, 20000, "wego-pb", "kratos"),
    ("rows", 4, 2400, "wego-pb", "kratos"),
    ("raw64", 4, 2400, "wego-pb", "kratos"),
    ("json64", 16, 3200, "wego-pb", "kratos"),
]


def main():
    if len(sys.argv) != 3 and not (len(sys.argv) == 4 and sys.argv[3] in ("--steady", "--large")):
        sys.exit("usage: python3 compare_p0.py BEFORE.test NEW.csv [--steady|--large]")
    mode = sys.argv[3] if len(sys.argv) == 4 else None
    before = Path(sys.argv[1]).resolve(strict=True)
    os.environ.update(GOMAXPROCS="4", GOTOOLCHAIN="go1.25.0")
    for name in list(os.environ):
        if name.startswith("ETCD_"):
            del os.environ[name]
    with tempfile.TemporaryDirectory(dir=os.getenv("GOTMPDIR")) as work:
        tmp = Path(work).resolve()
        after = tmp / "after.test"
        subprocess.run(["go", "test", "-mod=readonly", "-c", "-o", after, "."],
                       cwd=HERE, check=True)
        with open(sys.argv[2], "x", newline="") as out, base.isolated_etcd(tmp) as endpoint:
            writer = csv.DictWriter(out, ["build", *base.FIELDS], lineterminator="\n")
            writer.writeheader()
            paths = ["before", "after", "kratos"]
            orders, cases = itertools.permutations(paths), CASES
            if mode == "--steady":
                orders = [paths]
                cases = [("steady", 128, 200000, "wego-1", "kratos")]
            elif mode == "--large":
                # Longer paired runs to check small shifts in tail latency.
                orders = [("before", "after"), ("after", "before")] * 3
                cases = [("rows", 4, 12000, "wego-pb", None),
                         ("json64", 16, 24000, "wego-pb", None)]
            for rnd, order in enumerate(orders, 1):
                for kind, workers, n, wego, reference in cases:
                    for pos, build in enumerate(order, 1):
                        binary = before if build == "before" else after
                        tr = reference if build == "kratos" else wego
                        for row in base.measure(binary, endpoint, (kind, workers, n), tr):
                            writer.writerow(dict(row, build=build, round=rnd, position=pos,
                                                 transport=tr, scenario=kind, workers=workers, calls=n))
                            out.flush()
                            print(rnd, kind, workers, build, tr, round(row["success_rps"]), flush=True)


if __name__ == "__main__":
    main()
