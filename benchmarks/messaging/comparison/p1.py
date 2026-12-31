"""P1 comparisons against the frozen P0 working tree, HEAD before P0 and Watermill."""
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import time

from p0 import build_baseline

# Family, scenario, bytes, concurrency, additional reference backends.
MATRIX = [
    ('memory', 'ack', 128, 8, ['watermill']),
    ('memory', 'ack', 4096, 8, []),
    ('memory', 'ack', 65536, 8, []),
    ('memory', 'ack', 65536, 128, ['original', 'watermill']),
    ('redis', 'ack', 128, 1, ['watermill']),
    ('redis', 'ack', 128, 8, []),
    ('redis', 'ack', 128, 32, ['watermill']),
    ('redis', 'ack', 128, 128, ['watermill']),
    ('redis', 'burst', 128, 8, []),
    ('redis', 'burst', 128, 32, []),
    ('redis', 'burst', 128, 128, []),
]


def cases(mode='p1'):
    if mode == 'p1-soak':
        yield 'p1-memory', 'soak', 65536, 128, 1
        yield 'p1-redis', 'soak', 128, 128, 1
        return
    race = mode == 'p1-race'
    matrix = list(MATRIX)
    if race:
        matrix.extend((family, case, 4096, 32, []) for family in ('memory', 'redis')
                      for case in ('fanout', 'retry', 'compete'))
    for rep in range(1, 2 if race else 10):
        for pos, (family, scenario, size, workers, refs) in enumerate(matrix):
            if workers < 32 and rep > 5:
                continue
            # Keep the two Wego builds adjacent and alternate their order.
            variants = ['p0', 'p1'] if (pos + rep) % 2 else ['p1', 'p0']
            for variant in variants + refs:
                yield f'{variant}-{family}', scenario, size, workers, rep


def run(config, bins, out, race):
    backend, scenario, size, workers, rep = config
    variant, family = backend.split('-')
    name = f'{backend}-{scenario}-{size}-{workers}-{rep}'
    adapter = ('watermill-' if variant == 'watermill' else 'wego-') + family
    args = [bins[variant], '-backend', adapter, '-case', scenario, '-workers', str(workers),
            '-size', str(size), '-repeat', str(rep)]
    if race:
        args += ['-warm', '100ms', '-duration', '300ms']
    windows = 60 if scenario == 'soak' else 1
    if windows > 1:
        args += ['-duration', '10s', '-windows', str(windows)]
    print(time.strftime('%H:%M:%S'), name, flush=True)
    tmp = out / (name + '.partial')
    with tmp.open('w') as f:
        subprocess.run(args, stdout=f, timeout=750 if windows > 1 else 75, check=True)
    data = [json.loads(line) for line in tmp.read_text().splitlines()]
    if len(data) != windows or any(d['Backend'] != adapter for d in data):
        raise ValueError(name)
    for row in data:
        row['Backend'] = backend
    tmp.write_text(''.join(json.dumps(row) + '\n' for row in data))
    tmp.replace(out / (name + '.jsonl'))


def main(binary, mode, directory):
    out = Path(directory) / mode
    out.mkdir()
    bins = {'p1': binary, 'watermill': binary}
    if mode == 'p1-soak':
        # Concurrent stress runs are excluded from the throughput matrix.
        with ThreadPoolExecutor(max_workers=2) as pool:
            list(pool.map(lambda cfg: run(cfg, bins, out, False), cases(mode)))
        return
    race = mode == 'p1-race'
    with tempfile.TemporaryDirectory() as tmp:
        for variant in ('original', 'p0'):
            work = Path(tmp) / variant
            work.mkdir()
            patch = Path('p1/p0.patch') if variant == 'p0' else None
            bins[variant] = build_baseline(work, race, patch)
        for cfg in cases(mode):
            run(cfg, bins, out, race)


if __name__ == '__main__':
    main(*sys.argv[1:])
