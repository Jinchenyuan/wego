"""Paired Wego Redis measurements. Run both binaries in the Redis container."""
import argparse
import json
import subprocess
from pathlib import Path

from summarize import KEY, LATENCIES, RAW, derive, flatten, load, require, summarize, validate, write_csv

CASES = [('ack', 128, n) for n in (128, 32, 8)] + [
    ('ack', 65536, 128), ('headers', 128, 32), ('retry', 128, 32)]
VERSIONS = ('baseline', 'm2')


def measure(container, version, case, size, workers, rep):
    cmd = ['docker', 'exec', '-e', 'GOMAXPROCS=4', '-e', 'WEGO_REDIS_ADDR=127.0.0.1:6379',
           container, '/tmp/' + version, '-backend', 'wego-redis', '-case', case,
           '-size', str(size), '-workers', str(workers), '-repeat', str(rep),
           '-warm', '1s', '-duration', '3s']
    row = flatten(json.loads(subprocess.check_output(cmd, timeout=60)))
    require(row['Backend'] == 'wego-redis', 'incorrect adapter')
    row['Backend'] = version + '-redis'
    return row


def compare(config, data):
    stats = summarize(derive(dict(r)) for r in data)
    base, final = (stats[(v + '-redis', *config)] for v in VERSIONS)
    changes = [final[k] / base[k] - 1 for k in ('AckS', 'FinalP99NS', 'BytesPerMsg')]
    return base, final, changes


def pairs(container=None, source=None):
    for config in CASES:
        data = []
        for rep in range(1, 11):
            for v in VERSIONS if rep % 2 else reversed(VERSIONS):
                row = measure(container, v, *config, rep) if container else next(source, None)
                require(row and validate(row) == (v + '-redis', *config, rep, 1),
                        f'missing or out-of-order sample: {config} {rep} {v}')
                data.append(row)
            if rep == 5:
                a, b, (rate, latency, memory) = compare(config, data)
                noisy = any(d['AckSMin'] < .60 * d['AckS'] for d in (a, b))
                if not noisy and rate >= -.02 and latency <= .04 and memory <= .02:
                    break
        yield config, data
    if source is not None:
        require(next(source, None) is None, 'unexpected extra sample')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('csv', type=Path)
    parser.add_argument('--container', help='collect into a new CSV instead of replaying it')
    args = parser.parse_args()
    if args.container:
        require(not args.csv.exists(), 'choose a new output file')
    rows = []
    passed = True
    for config, data in pairs(args.container, None if args.container else load(args.csv)):
        rows.extend(data)
        a, b, (rate, latency, memory) = compare(config, data)
        passed &= rate >= -.03 and latency <= .05 and memory <= .03
        print(*config, a['Samples'], f"{a['AckS']:.0f} → {b['AckS']:.0f} ({rate:+.1%})",
              f"{a['FinalP99NS']/1e6:.3f} → {b['FinalP99NS']/1e6:.3f} ms ({latency:+.1%})",
              f"{a['BytesPerMsg']:.1f} → {b['BytesPerMsg']:.1f} B ({memory:+.1%})", flush=True)
    if args.container:
        write_csv(args.csv, rows, KEY + RAW + LATENCIES)
    if not passed:
        raise SystemExit('outside regression tolerance')


if __name__ == '__main__':
    main()
