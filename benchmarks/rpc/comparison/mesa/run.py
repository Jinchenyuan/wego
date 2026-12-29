"""Run from the repository root on Linux. Requires Go, Python 3 and etcd."""
import csv
import json
import os
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request
from contextlib import contextmanager
from pathlib import Path

# scenario, concurrent callers, measured calls per window
CASES = [
    ("get", 1, 5000), ("get", 4, 20000), ("get", 16, 24000),
    ("get", 32, 24000), ("get", 64, 24000), ("get", 128, 24000),
    ("cancel", 1, 5000), ("business", 4, 18000),
    ("json64", 1, 1600), ("json64", 16, 3200), ("rows", 4, 2400),
    ("proto64", 4, 2400), ("raw64", 4, 2400),
    ("mixed", 32, 20000), ("paced", 32, 20000),
]
EXTRA = [f"{kind}_p{p}_us" for kind in ("fast", "scheduled") for p in (50, 95, 99, 100)]
FIELDS = ["round", "position", "transport", "scenario", "workers", "calls",
          "window", "errors", "elapsed_s", "success_rps", "first_us",
          "p50_us", "p95_us", "p99_us", "p100_us", "bytes_op", "allocs_op",
          "cpu_us_op", "gc_us_op", "auto_gc", *EXTRA, "heap_bytes", "goroutines", "fds"]


@contextmanager
def isolated_etcd(tmp):
    with socket.socket() as client, socket.socket() as peer:
        client.bind(("127.0.0.1", 0))
        peer.bind(("127.0.0.1", 0))
        address = f"127.0.0.1:{client.getsockname()[1]}"
        url = "http://" + address
        peer_url = f"http://127.0.0.1:{peer.getsockname()[1]}"
    cmd = [os.getenv("WEGO_ETCD_BIN", "etcd"), "--name", "node",
           "--data-dir", str(tmp / "data"), "--listen-client-urls", url,
           "--advertise-client-urls", url, "--listen-peer-urls", peer_url,
           "--initial-advertise-peer-urls", peer_url,
           "--initial-cluster", "node=" + peer_url, "--log-level", "error"]
    with subprocess.Popen(cmd) as proc:
        try:
            for _ in range(100):
                if proc.poll() is not None:
                    raise RuntimeError("etcd exited during startup")
                try:
                    with urllib.request.urlopen(url + "/health", timeout=0.5) as r:
                        if r.status == 200:
                            break
                except OSError:
                    time.sleep(0.1)
            else:
                raise RuntimeError("etcd did not start")
            yield address
        finally:
            proc.terminate()
            proc.wait(timeout=10)


def measure(binary, endpoint, case, transport, *flags):
    scenario, workers, n = case
    env = dict(os.environ, WEGO_MESA_BENCH=transport, WEGO_TEST_ETCD=endpoint,
               WEGO_SCENARIO=scenario, WEGO_WORKERS=str(workers), WEGO_CALLS=str(n))
    proc = subprocess.run([binary, "-test.run=^TestMesaCompare$", "-test.v", "-test.timeout=2m", *flags],
                          env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    samples = [json.loads(line.split(" ", 1)[1]) for line in proc.stdout.splitlines()
               if line.startswith("MESA_SAMPLE ")]
    if proc.returncode or len(samples) != (5 if scenario == "steady" else 1):
        print(proc.stdout, file=sys.stderr)
        raise RuntimeError(f"incomplete sample for {transport} {case}")
    return samples


def profiles(binary, endpoint, out):
    # Independent processes keep profiling overhead out of the main samples.
    for case in [("get", 32, 100000), ("rows", 4, 8000)]:
        profile = binary.with_suffix(".mem")
        measure(binary, endpoint, case, "wego", "-test.memprofile=" + str(profile))
        top = subprocess.check_output(["go", "tool", "pprof", "-top", "-alloc_space",
                                       "-nodecount=10", binary, profile], text=True)
        print("wego", *case, file=out)
        print(top[top.index("Showing nodes"):], file=out)


def main():
    if len(sys.argv) != 2:
        sys.exit("usage: python3 benchmarks/rpc/comparison/mesa/run.py NEW.csv|NEW.txt")
    os.environ["GOMAXPROCS"] = "4"
    for name in list(os.environ):
        if name.startswith("ETCD_"):
            del os.environ[name]
    with tempfile.TemporaryDirectory(dir=os.getenv("GOTMPDIR")) as work:
        tmp = Path(work).resolve()
        binary = tmp / "mesa.test"
        subprocess.run(["go", "test", "-c", "-o", binary, "./benchmarks/rpc"], check=True)
        with open(sys.argv[1], "x", newline="") as out, isolated_etcd(tmp) as endpoint:
            if sys.argv[1].endswith(".txt"):
                return profiles(binary, endpoint, out)
            writer = csv.DictWriter(out, FIELDS, lineterminator="\n")
            writer.writeheader()
            for rnd in range(1, 8):
                cases = CASES if rnd <= 6 else [("steady", 32, 100000)]
                for case in cases:
                    samples = measure(binary, endpoint, case, "wego")
                    for row in samples:
                        writer.writerow(dict(row, round=rnd, position=1, transport="wego",
                                             scenario=case[0], workers=case[1], calls=case[2]))
                    out.flush()
                    print(rnd, "wego", *case, round(samples[0]["success_rps"]), "rps", flush=True)


if __name__ == "__main__":
    main()
