"""Side-by-side P0 measurements with identical workloads and a pinned baseline."""
import itertools
import json
from pathlib import Path
import subprocess
import sys
import time

BASE = '39280b83750a6da391802d6f23cb0d9835d10c77'
FAMILIES = ['memory', 'redis']
VARIANTS = ['before', 'default', 'fast', 'watermill']
SIZES = [128, 1024, 4096, 65536]
WORKERS = [1, 8, 32, 128]
EXTRAS = ['fanout', 'retry', 'burst']


def archived_cases():
    matrix = list(itertools.product(['ack'], SIZES, WORKERS))
    matrix.extend((case, 128, 8) for case in EXTRAS)
    for rep in range(1, 6):
        for i, (case, size, workers) in enumerate(matrix):
            offset = (rep - 1 + i) % len(VARIANTS)
            for family in FAMILIES:
                for variant in VARIANTS[offset:] + VARIANTS[:offset]:
                    yield f'{variant}-{family}', case, size, workers, rep
    for family in FAMILIES:
        yield f'fast-{family}', 'soak', 128, 8, 1


def cases(quick=False):
    matrix = [('memory', 'ack', 128, 8), ('memory', 'ack', 4096, 8),
              ('memory', 'ack', 65536, 8), ('memory', 'ack', 65536, 128),
              ('redis', 'ack', 128, 1), ('redis', 'ack', 128, 8),
              ('redis', 'private', 128, 1)]
    if quick:
        matrix.extend((f, c, 4096, 8) for f in FAMILIES for c in EXTRAS)
    for rep in range(1, 2 if quick else 4):
        for i, (family, case, size, workers) in enumerate(matrix):
            order = ['before', 'current']
            if (i + rep) % 2 == 0:
                order.reverse()
            for variant in order:
                yield f'{variant}-{family}', case, size, workers, rep

    if not quick:
        # Repeat the high-contention case to check the initial regression.
        for rep in range(4, 10):
            for variant in (['current', 'before'] if rep % 2 else ['before', 'current']):
                yield f'{variant}-memory', 'ack', 65536, 128, rep


def build_baseline(work, race, patch=None):
    # Extract just the tagged source. Never check out over the current workspace.
    root = Path(subprocess.check_output(['git', 'rev-parse', '--show-toplevel'], text=True).strip())
    archive = subprocess.check_output(['git', '-C', root, 'archive', BASE, 'messaging'])
    subprocess.run(['tar', '-xf', '-', '-C', work], input=archive, check=True)
    for diff in ([patch] if isinstance(patch, Path) else patch or []):
        subprocess.run(['git', 'apply', '--unidiff-zero', '--whitespace=error', str(diff.resolve())], cwd=work, check=True)
    for suffix in ['mod', 'sum']:
        (work / ('base.' + suffix)).write_bytes(Path('go.' + suffix).read_bytes())
    module = 'github.com/Jinchenyuan/wego/messaging'
    modfile = str(work / 'base.mod')
    subprocess.run(['go', 'mod', 'edit',
                    f'-replace={module}={work}/messaging',
                    f'-replace={module}/stream/redis={work}/messaging/stream/redis',
                    modfile], check=True)
    binary = work / 'before'
    subprocess.run(['go', 'build', *(['-race'] if race else []), '-modfile='+modfile,
                    '-o', binary, 'main.go', 'adapters.go', 'server.go'], check=True)
    return binary


def main(current, baseline, quick, out):
    configs = list(cases(quick))
    for i, (backend, case, size, workers, rep) in enumerate(configs, 1):
        name = f'{case}-{size}-{workers}-{rep}-{backend}'
        target = out / (name + '.jsonl')
        if target.exists():
            continue
        variant, family = backend.split('-')
        adapter = 'wego-' + family
        args = [baseline if variant == 'before' else current, '-backend', adapter,
                '-case', case, '-size', str(size), '-workers', str(workers), '-repeat', str(rep)]
        if quick:
            args.extend(['-warm', '100ms', '-duration', '200ms'])
        print(time.strftime('%H:%M:%S'), i, '/', len(configs), name, flush=True)
        tmp = target.with_suffix('.partial')
        with tmp.open('w') as f:
            subprocess.run(args, stdout=f, check=True, timeout=75)
        samples = [json.loads(line) for line in tmp.read_text().splitlines()]
        if len(samples) != 1 or any(s['Backend'] != adapter for s in samples):
            raise ValueError(name)
        for s in samples:
            s['Backend'] = backend
        tmp.write_text(''.join(json.dumps(s) + '\n' for s in samples))
        tmp.replace(target)


if __name__ == '__main__':
    import tempfile
    current, mode, directory = sys.argv[1:]
    out = Path(directory) / (mode + "-auto")
    out.mkdir(exist_ok=True)
    with tempfile.TemporaryDirectory() as tmp:
        old = build_baseline(Path(tmp), mode == 'p0-race')
        main(current, old, mode == 'p0-race', out)
