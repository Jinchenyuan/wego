"""Validate completed measurements and emit per-scenario medians as CSV."""
import csv
import math
import statistics
import sys
from collections import defaultdict
from pathlib import Path

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent.parent / "mesa-compare"))
from run import CASES, FIELDS

CONFIGS = ["wego", "kratos", "wego-pb"]


def load(path, controls):
    expected = {}
    if controls:
        for w in [32, 128]:
            for tr in ["kratos", "wego-1", "kratos-2", "wego-pb"]:
                expected["get", w, tr] = 32000
        expected["get", 128, "wego-1x128"] = 32000
    else:
        for kind, w, n in CASES + [("steady", 32, 100000)]:
            for tr in CONFIGS:
                expected[kind, w, tr] = n
            if (kind, w) in [("get", 32), ("get", 128), ("rows", 4)]:
                expected[kind, w, "wego-1"] = n
    groups = defaultdict(list)
    with open(path, newline="") as f:
        for record in csv.DictReader(f):
            key = record["scenario"], int(record["workers"]), record["transport"]
            # Archived CSVs may also include a retired comparison group.
            if not controls and key[2] == "micro" and key not in expected:
                expected.update({(kind, workers, "micro"): count
                                 for (kind, workers, target), count in expected.items()
                                 if target == "wego"})
            row = {k: float(v) for k, v in record.items()
                   if v and k not in ("scenario", "transport")}
            if row["calls"] != expected[key] or row["errors"] or not math.isclose(
                    row["calls"] / row["elapsed_s"], row["success_rps"]):
                raise ValueError(f"invalid sample: {record}")
            prefix = {"mixed": "fast_", "paced": "scheduled_"}.get(key[0])
            for group in (["", prefix] if prefix else [""]):
                pts = [row[f"{group}p{p}_us"] for p in [50, 95, 99, 100]]
                if min(pts) <= 0 or pts != sorted(pts):
                    raise ValueError(f"invalid percentiles: {record}")
            groups[key].append(row)
    for key in expected:
        ids = sorted((r["round"], r["window"]) for r in groups[key])
        want = ([(7, w) for w in range(1, 6)] if key[0] == "steady" else
                [(r, 1) for r in range(1, 7)])
        if ids != want:
            raise ValueError(f"missing or duplicate samples for {key}: {ids}")
    return groups


def main():
    if len(sys.argv) != 3:
        sys.exit("usage: python3 summarize.py samples.csv connections.csv")
    writer = csv.writer(sys.stdout, lineterminator="\n")
    metrics = FIELDS[FIELDS.index("success_rps"):]
    writer.writerow(["suite", "scenario", "workers", "transport", "samples", "total_calls",
                     "min_rps", "max_rps", *["median_" + m for m in metrics]])
    for suite, path in zip(["main", "connections"], sys.argv[1:]):
        for key, rows in load(path, suite == "connections").items():
            rps = [r["success_rps"] for r in rows]
            medians = [statistics.median(r[m] for r in rows) if m in rows[0] else ""
                       for m in metrics]
            writer.writerow([suite, *key, len(rows), int(sum(r["calls"] for r in rows)),
                             min(rps), max(rps), *medians])


if __name__ == "__main__":
    main()
