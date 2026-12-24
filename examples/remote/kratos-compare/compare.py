"""Run in this module with Python 3, Go 1.25.0 and a local etcd executable."""
import csv
import os
from pathlib import Path
import subprocess
import sys
import tempfile

sys.dont_write_bytecode = True
HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "mesa-compare"))
import run as base

# Each ordering and its reverse balance the relative order of every pair.
ORDERS = [
    ("kratos", "wego-pb", "wego"),
    ("wego", "kratos", "wego-pb"),
    ("wego-pb", "wego", "kratos"),
]


def compile_tests(tmp, race):
    bins = {}
    for name, pkg in [("mesa", "github.com/Jinchenyuan/wego/examples/remote"), ("proto", ".")]:
        bins[name] = tmp / (name + ".test")
        cmd = ["go", "test", "-mod=readonly", "-c", "-o", bins[name]]
        if race:
            cmd.append("-race")
        subprocess.run([*cmd, pkg], cwd=HERE, check=True)
    return {tr: bins["mesa" if tr == "wego" else "proto"]
            for tr in (*ORDERS[0], "wego-1", "wego-1x128", "kratos-2")}


def samples(bins, endpoint, out):
    writer = csv.DictWriter(out, base.FIELDS, lineterminator="\n")
    writer.writeheader()
    for rnd in range(1, 8):
        cases = base.CASES if rnd <= 6 else [("steady", 32, 100000)]
        for case in cases:
            order = list(ORDERS[(rnd-1)//2 % 3])
            if case[:2] in (("get", 32), ("get", 128), ("rows", 4)):
                order.insert(2, "wego-1")
            if rnd % 2 == 0:
                order.reverse()
            for pos, tr in enumerate(order, 1):
                rows = base.measure(bins[tr], endpoint, case, tr)
                for row in rows:
                    writer.writerow(dict(row, round=rnd, position=pos, transport=tr,
                                         scenario=case[0], workers=case[1], calls=case[2]))
                out.flush()
                print(rnd, tr, *case, round(rows[0]["success_rps"]), "rps", flush=True)


def connections(bins, endpoint, out):
    writer = csv.DictWriter(out, base.FIELDS, lineterminator="\n")
    writer.writeheader()
    for rnd in range(1, 7):
        for w in [32, 128]:
            case = ("get", w, 32000)
            paths = ["kratos", "wego-1", "kratos-2", "wego-pb"]
            if w == 128:
                paths.append("wego-1x128")
            shift = (rnd - 1) // 2
            paths = paths[shift:] + paths[:shift]
            if rnd % 2 == 0:
                paths.reverse()
            for pos, tr in enumerate(paths, 1):
                row, = base.measure(bins[tr], endpoint, case, tr)
                writer.writerow(dict(row, round=rnd, position=pos, transport=tr,
                                     scenario=case[0], workers=w, calls=case[2]))
                out.flush()
                print(rnd, tr, w, round(row["success_rps"]), "rps", flush=True)


def profiles(bins, endpoint, tmp, out):
    for case in [("get", 32, 100000), ("rows", 4, 8000)]:
        for tr in ("kratos", "wego-pb"):
            mem = tmp / "allocs.mem"
            base.measure(bins[tr], endpoint, case, tr, "-test.memprofile=" + str(mem))
            top = subprocess.check_output(["go", "tool", "pprof", "-top", "-alloc_space",
                                           "-nodecount=10", bins[tr], mem], text=True)
            print(tr, *case, file=out)
            print(top[top.index("Showing nodes"):], file=out)


def main():
    if len(sys.argv) != 2 and not (len(sys.argv) == 3 and sys.argv[1] == "--connections"):
        sys.exit("usage: python3 compare.py NEW.csv|NEW.txt|--race|--connections NEW.csv")
    os.environ.update(GOMAXPROCS="4", GOTOOLCHAIN="go1.25.0")
    for name in list(os.environ):
        if name.startswith("ETCD_"):
            del os.environ[name]
    race = sys.argv[1] == "--race"
    with tempfile.TemporaryDirectory(dir=os.getenv("GOTMPDIR")) as work:
        tmp = Path(work).resolve()
        bins = compile_tests(tmp, race)
        with base.isolated_etcd(tmp) as endpoint:
            if race:
                os.environ["GORACE"] = "atexit_sleep_ms=0"
                for tr in bins:
                    for kind in sorted({k for k, _, _ in base.CASES} | {"steady"}):
                        base.measure(bins[tr], endpoint, (kind, 4, 80), tr)
                        print(tr, kind, "OK", flush=True)
                return
            with open(sys.argv[-1], "x", newline="") as out:
                if sys.argv[1] == "--connections":
                    connections(bins, endpoint, out)
                    return
                if sys.argv[1].endswith(".txt"):
                    profiles(bins, endpoint, tmp, out)
                else:
                    samples(bins, endpoint, out)


if __name__ == "__main__":
    main()
