"""Sample process-wide allocations separately from timing runs."""
import os
from pathlib import Path
import subprocess
import tempfile

os.environ["GOMAXPROCS"] = "4"
with tempfile.TemporaryDirectory(dir=".", prefix=".profile-") as tmp:
    exe = Path(tmp).resolve() / "bench.test"
    subprocess.run(["go", "test", "-mod=readonly", "-c", "-o", exe], check=True)
    for kind, workers, calls in [("get", 128, 150000), ("raw64", 4, 8000)]:
        for engine in ("wego", "kitex"):
            profile = exe.with_suffix(".mem")
            env = dict(os.environ, ENGINE=engine, CONNECTIONS="2" if engine == "wego" else "0",
                       WEGO_SCENARIO=kind,
                       WEGO_WORKERS=str(workers), WEGO_CALLS=str(calls))
            subprocess.run([exe, "-test.timeout=90s", f"-test.memprofile={profile}"],
                           env=env, stdout=subprocess.DEVNULL, check=True)
            result = subprocess.check_output(
                ["go", "tool", "pprof", "-top", "-alloc_space", "-nodecount=10", exe, profile],
                text=True)
            print(engine, kind, workers, calls)
            print(result[result.index("Showing nodes"):].strip())
