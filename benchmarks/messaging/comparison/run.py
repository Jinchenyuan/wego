"""One adapter per child, one child at a time. Only persist successful runs."""
import itertools
import json
import os
from pathlib import Path
import subprocess
import sys
import time

BACKENDS = ['wego-memory', 'watermill-memory', 'channel', 'wego-redis', 'watermill-redis', 'redis']
EXTRAS = {
    'publish': ['channel'], 'fanout': [], 'compete': ['channel', 'watermill-memory'],
    'retry': ['channel', 'redis'], 'burst': [],
}


def cases(mode):
    quick = mode in ('smoke', 'race')
    if mode == 'full':
        for phase in ('matrix', 'extras', 'soak'):
            yield from cases(phase)
        return
    if mode == 'ownership':
        for rep in range(1, 6):
            for i, size in enumerate((128, 4096, 65536)):
                for j in range(3):
                    yield BACKENDS[(rep - 1 + i + j) % 3], 'ownership', size, 8, rep
        return
    if mode == 'soak':
        for backend in BACKENDS:
            yield backend, 'soak', 128, 8, 1
        return
    if quick:
        configs = [('ack', 128, 8), ('ack', 65536, 8)]
    elif mode == 'matrix':
        configs = list(itertools.product(['ack'], [128, 1024, 4096, 65536], [1, 8, 32, 128]))
    else:
        configs = []
    if quick or mode == 'extras':
        configs += [(case, 128, 8) for case in EXTRAS]
    for rep in range(1, 2 if quick else 6):
        for i, (case, size, workers) in enumerate(configs):
            backends = [b for b in BACKENDS if b not in EXTRAS.get(case, [])]
            start = (rep - 1 + i) % len(backends)
            for backend in backends[start:] + backends[:start]:
                yield backend, case, size, workers, rep


def main(binary, mode, output):
    out = Path(output)
    rows = list(cases(mode))
    quick = mode in ('smoke', 'race')
    for i, (backend, case, size, workers, rep) in enumerate(rows, 1):
        name = f'{case}-{size}-{workers}-{rep}-{backend}'
        if quick:
            name = mode + '-' + name
        target = out / (name + '.jsonl')
        if target.exists():
            continue
        args = [binary, '-backend', backend, '-case', case, '-size', str(size),
                '-workers', str(workers), '-repeat', str(rep)]
        if quick:
            args += ['-warm', '100ms', '-duration', '200ms']
        if case == 'soak':
            args += ['-windows', '60', '-duration', '10s']
        print(time.strftime('%H:%M:%S'), i, '/', len(rows), name, flush=True)
        partial = target.with_suffix('.partial')
        if case == 'ownership':
            env = dict(os.environ, OWNERSHIP_BACKEND=backend, OWNERSHIP_SIZE=str(size),
                       OWNERSHIP_REPEAT=str(rep), OWNERSHIP_RESULT=str(partial))
            subprocess.run([binary, '-test.run', '^TestOwnership$'], env=env, check=True, timeout=40)
        else:
            with partial.open('w') as f:
                subprocess.run(args, stdout=f, check=True, timeout=720 if case == 'soak' else 75)
        samples = [json.loads(line) for line in partial.read_text().splitlines()]
        assert len(samples) == (60 if case == 'soak' else 1)
        os.replace(partial, target)


if __name__ == '__main__':
    main(*sys.argv[1:])
