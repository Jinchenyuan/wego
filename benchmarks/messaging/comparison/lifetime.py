"""Rebuild and verify the messaging ownership experiments on a dedicated Redis."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import subprocess
import tempfile

from p0 import build_baseline
from summarize import (KEY, RAW, LATENCIES, METRICS, derive, flatten, load,
                       require, summarize, table, validate, write_csv)

STAGES = ['base', 'publish', 'source', 'parallel']
FOCUS = [('ack', 65536, 128, 9), ('ack', 128, 8, 5)]
MEMORY = FOCUS + [
    ('ack', 128, 128, 5), ('ack', 4096, 8, 5), ('ack', 4096, 128, 5),
    ('ack', 65536, 8, 9), ('ack', 65536, 32, 9),
] + [(case, 65536, n, 5) for case in ('mixed', 'retry', 'fanout') for n in (32, 128)]
REDIS = [('ack', size, n, 5) for n in (8, 32, 128) for size in (128, 65536)
         if size == 128 or n != 32]


def pairs(family, matrix, variants):
    for case, size, workers, count in matrix:
        for rep in range(1, count + 1):
            for v in variants if rep % 2 else reversed(variants):
                yield f'{v}-{family}', case, size, workers, rep


def controls():
    for rep in range(1, 10):
        for k in range(3):
            yield 'wm-memory', ('ack', 'compare', 'clone')[(k+rep) % 3], 65536, 128, rep
    yield from pairs('redis', REDIS, ['base', 'publish'])
    yield from pairs('memory', FOCUS, STAGES)
    # An earlier candidate passed the large-message check but regressed
    # at high concurrency for small messages. Preserve those measurements.
    for case, size, workers, n in MEMORY[:5]:
        if workers == 128 and size < 65536:
            n += 5
        yield from pairs('memory', [(case, size, workers, n)], ['previous', 'provisional'])
    # Before limiting concurrent copies to half the worker count at low load.
    for case, size, workers, n in MEMORY[:7]:
        if size == 65536 and workers == 8:
            n += 5
        yield from pairs('memory', [(case, size, workers, n)], ['widebase', 'wide'])


def measure(config, bins):
    backend, case, size, workers, rep = config
    variant, family = backend.split('-')
    impl = ('watermill' if variant == 'wm' else 'wego') + '-' + family
    args = [bins[variant], '-backend', impl, '-case', case, '-size', str(size),
            '-workers', str(workers), '-repeat', str(rep)]
    if case == 'soak':
        args += ['-duration', '10s', '-windows', '60']
    print(*config, flush=True)
    lines = subprocess.check_output(args, text=True, timeout=720 if case == 'soak' else 75)
    rows = []
    for i, line in enumerate(lines.splitlines(), 1):
        r = flatten(json.loads(line))
        require(r['Backend'] == impl, 'incorrect adapter')
        r['Backend'] = backend
        require(validate(r) == (*config, i), 'incorrect sample')
        rows.append(derive(r))
    require(len(rows) == (60 if case == 'soak' else 1), 'incomplete run')
    return rows


def export(rows, out):
    rows.sort(key=lambda r: tuple(r[k] for k in KEY + ['Repeat', 'Window']))
    write_csv(out / 'results.csv', rows, KEY + RAW + LATENCIES + METRICS)
    stats = summarize(rows)
    write_csv(out / 'summary.csv', stats.values())
    (out / 'tables.md').write_text(tables(stats))


def tables(stats):
    md = ['# 消息所有权实验数据', '',
          '各列使用独立进程的中位数。吞吐单位为 Ack/s，延迟单位为微秒，'
          'CPU 时间和分配字节按每条发布计算。扇出场景每条消息确认两次。', '']
    for family, name, matrix in [('memory', 'Memory', MEMORY), ('redis', 'Redis', REDIS)]:
        md.append('## ' + name)
        data = []
        for case, size, n, _ in matrix:
            a, b = (stats[v+'-'+family, case, size, n] for v in ('before', 'final'))
            label = '混合' if case == 'mixed' else f'{case} {size} B'
            data.append([f'{label} / {n}', b['Samples'], f"{a['AckS']:,.0f}", f"{b['AckS']:,.0f}",
                         f"{b['AckS']/a['AckS']-1:+.1%}",
                         f"{a['FinalP99NS']/1000:,.1f}", f"{b['FinalP99NS']/1000:,.1f}",
                         f"{b['FinalP99NS']/a['FinalP99NS']-1:+.1%}",
                         f"{a['BytesPerMsg']:,.0f} → {b['BytesPerMsg']:,.0f}",
                         f"{a['CPUusPerMsg']:.2f} → {b['CPUusPerMsg']:.2f}"])
        table(md, ['场景 / 并发', '每版轮数', '基线', '最终', '吞吐变化', '原 P99', '新 P99',
                   'P99 变化', '分配 B', 'CPU μs'], data)

    md.append('## Memory 64 KiB、128 并发分阶段对照')
    data = []
    for v in [*STAGES, 'previous', 'provisional', 'widebase', 'wide', 'before', 'final', 'wm']:
        for case in (['ack', 'compare', 'clone'] if v == 'wm' else ['ack']):
            r = stats[v+'-memory', case, 65536, 128]
            data.append([v+' / '+case, f"{r['AckS']:,.0f}", f"{r['FinalP99NS']/1000:,.1f}",
                         f"{r['BytesPerMsg']:,.0f}", f"{r['CPUusPerMsg']:.2f}"])
    table(md, ['版本 / 测试', 'Ack/s', 'P99 μs', '分配 B', 'CPU μs'], data)
    md.append('## 十分钟稳定性测试')
    data = []
    for backend, case, size, workers, _ in SOAK:
        r = stats[backend, case, size, workers]
        data.append([backend, r['Samples'], f"{r['AckS']:,.0f}", f"{r['AckSMin']:,.0f}",
                     f"{r['AckSMax']:,.0f}", f"{r['FinalP99NSMax']/1000:,.1f}",
                     f"{r['PeakRSSKiBMax']/1024:.1f}"])
    table(md, ['后端', '窗口数', 'Ack/s', '最低', '最高', '最慢窗口 P99 μs', '峰值 RSS MiB'], data)
    return '\n'.join(md)


def build(work):
    bins = {}
    patches = []
    for v in STAGES + ['provisional', 'wide']:
        src = work / v
        src.mkdir()
        patches.append(Path('lifetime', v+'.patch'))
        bins[v] = build_baseline(src, False, patches)
    bins['wm'] = bins['previous'] = bins['widebase'] = bins['base']
    bins['final'] = work / 'final'
    subprocess.run(['go', 'build', '-o', bins['final'], '.'], check=True)
    return bins


def extra_rounds(first):
    stats = {r['Backend'].split('-')[0]: r for r in summarize(first).values()}
    old, new = stats['before'], stats['final']
    # Keep unusually slow samples and add pairs for both builds so a
    # transient stall cannot determine a five-run median on its own.
    noisy = any(r['AckSMin'] < .60 * r['AckS'] for r in (old, new))
    return (noisy or new['AckS'] < .98 * old['AckS'] or
            new['FinalP99NS'] > 1.04 * old['FinalP99NS'] or
            new['BytesPerMsg'] > 1.02 * old['BytesPerMsg'])


def acceptance(get):
    rows = []
    for family, matrix in [('memory', MEMORY), ('redis', REDIS)]:
        for case, size, workers, count in matrix:
            configs = list(pairs(family, [(case, size, workers, count+5)], ['before', 'final']))
            first = [get(cfg) for cfg in configs[:2*count]]
            rows.extend(first)
            if extra_rounds(first):
                rows.extend(get(cfg) for cfg in configs[2*count:])
    return rows


SOAK = [('final-memory', 'soak', 65536, 128, 1), ('final-redis', 'soak', 128, 128, 1)]


def replay(source):
    samples = {}
    for row in load(source):
        key = validate(row)
        require(key not in samples, f'duplicate sample {key}')
        samples[key] = derive(row)

    def get(config, window=1):
        key = (*config, window)
        require(key in samples, f'missing sample {key}')
        return samples.pop(key)

    rows = [get(cfg) for cfg in controls()]
    rows.extend(acceptance(get))
    rows.extend(get(cfg, i) for cfg in SOAK for i in range(1, 61))
    require(not samples, f'{len(samples)} unexpected measurements')
    return rows


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('out', type=Path)
    parser.add_argument('--replay', type=Path)
    args = parser.parse_args()
    args.out.mkdir(exist_ok=True, parents=True)
    if args.replay:
        export(replay(args.replay), args.out)
        return
    require(os.getenv('WEGO_REDIS_ADDR'), 'set WEGO_REDIS_ADDR to a dedicated server')
    os.environ.update(GOMAXPROCS='4', GOWORK='off')
    with tempfile.TemporaryDirectory() as tmp:
        bins = build(Path(tmp))
        bins['before'] = bins['base']
        rows = [measure(cfg, bins)[0] for cfg in controls()]
        rows.extend(acceptance(lambda cfg: measure(cfg, bins)[0]))
        with ThreadPoolExecutor(max_workers=2) as pool:
            for result in pool.map(lambda cfg: measure(cfg, bins), SOAK):
                rows.extend(result)
    export(rows, args.out)


if __name__ == '__main__':
    main()
