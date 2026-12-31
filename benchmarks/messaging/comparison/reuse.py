"""Measure the Memory lifecycle P1 changes or replay the validated samples."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import os
from pathlib import Path
import tempfile
import threading

from lifetime import SOAK, extra_rounds, measure, pairs
from p0 import build_baseline
from summarize import (KEY, RAW, LATENCIES, METRICS, derive, load, require,
                       summarize, table, validate, write_csv)

STAGES = ['initial', 'mix', 'cache', 'objects']
FOCUS = [('mixed', 65536, 128, 5), ('pressure', 262144, 128, 5),
         ('ack', 128, 128, 5)]
MEMORY = [('ack', size, n, 9 if size == 65536 else 5)
          for size in (65536, 128, 4096, 131072, 262144) for n in (128, 32, 8)]
MEMORY += [('mixed', 65536, n, 9 if n == 128 else 5) for n in (128, 32, 8)]
MEMORY += [(case, 65536, n, 5) for case in ('fanout', 'retry') for n in (32, 128)]
MEMORY += [('pressure', 262144, 128, 5), ('headers', 128, 128, 5)]
REDIS = [('ack', size, n, 5) for size in (128, 65536) for n in (8, 128)]


def controls():
    for rep in range(1, 10):
        for k in range(3):
            yield 'wm-memory', ('ack', 'compare', 'clone')[(rep+k) % 3], 65536, 128, rep
    yield from pairs('memory', FOCUS, STAGES)


def acceptance(get, matrices=None):
    for family, matrix in matrices or [('memory', MEMORY), ('redis', REDIS)]:
        for case, size, workers, count in matrix:
            configs = list(pairs(family, [(case, size, workers, count+5)], ['before', 'final']))
            first = [get(cfg) for cfg in configs[:2*count]]
            yield from first
            if extra_rounds(first):
                yield from (get(cfg) for cfg in configs[2*count:])


def build(work):
    patches = [Path('lifetime', name + '.patch')
               for name in ('base', 'publish', 'source', 'parallel', 'provisional', 'wide')]
    bins = {}
    for name in ['before', 'mix', 'cache', 'objects']:
        directory = work / name
        directory.mkdir()
        patches.append(Path('reuse', name + '.patch'))
        bins[name] = build_baseline(directory, False, patches)
    bins['wm'] = bins['initial'] = bins['before']
    bins['final'] = bins['objects']
    return bins


def replay(path):
    samples = {}
    for row in load(path):
        key = validate(row)
        require(key not in samples, f'duplicate sample {key}')
        samples[key] = derive(row)

    def take(config, window=1):
        key = (*config, window)
        require(key in samples, f'missing sample {key}')
        return samples.pop(key)

    rows = [take(cfg) for cfg in controls()]
    rows.extend(acceptance(take))
    rows.extend(take(cfg, w) for cfg in SOAK for w in range(1, 61))
    require(not samples, 'unexpected measurements')
    return rows


def delta(old, new, field):
    return f"{new[field]/old[field]-1:+.1%}"


def tables(stats):
    md = ['# 消息复用实验数据', '',
          '各列为独立进程的中位数。延迟从发布开始计算到最终确认，单位为微秒。'
          '分配字节、分配次数和进程 CPU 时间均按每条发布计算。双组场景每条发布有两次确认。', '']
    for family, name, matrix in [('memory', 'Memory', MEMORY), ('redis', 'Redis', REDIS)]:
        md.append('## ' + name)
        data = []
        for case, size, n, _ in matrix:
            a, b = (stats[v+'-'+family, case, size, n] for v in ('before', 'final'))
            label = {'mixed': '混合', 'pressure': '六种规格交替'}.get(case, f'{case} {size} B')
            data.append([f'{label} / {n}', b['Samples'], f"{a['AckS']:,.0f}", f"{b['AckS']:,.0f}",
                         delta(a, b, 'AckS'), f"{a['FinalP99NS']/1000:,.1f}", f"{b['FinalP99NS']/1000:,.1f}",
                         delta(a, b, 'FinalP99NS'), f"{a['BytesPerMsg']:,.0f} → {b['BytesPerMsg']:,.0f}",
                         f"{a['AllocsPerMsg']:.2f} → {b['AllocsPerMsg']:.2f}",
                         f"{a['CPUusPerMsg']:.2f} → {b['CPUusPerMsg']:.2f}"])
        table(md, ['场景 / 并发', '每版轮数', '原 Ack/s', '新 Ack/s', '吞吐变化', '原 P99', '新 P99',
                   'P99 变化', '分配 B', '分配次数', 'CPU μs'], data)
    md.append('## 分阶段和 Watermill 对照')
    data = []
    for case, size, n, _ in FOCUS + [(k, 65536, 128, 9) for k in ('ack', 'compare', 'clone')]:
        for v in (STAGES if case in ('mixed', 'pressure') or size == 128 else ['wm']):
            r = stats[v+'-memory', case, size, n]
            data.append([f'{v} / {case} {size} B', r['Samples'], f"{r['AckS']:,.0f}", f"{r['FinalP99NS']/1000:,.1f}",
                         f"{r['BytesPerMsg']:,.0f}", f"{r['AllocsPerMsg']:.2f}", f"{r['CPUusPerMsg']:.2f}"])
    table(md, ['版本 / 场景 / 载荷上限', '轮数', 'Ack/s', 'P99 μs', '分配 B', '分配次数', 'CPU μs'], data)
    md.append('## 十分钟稳定性测试')
    data = []
    for backend, case, size, workers, _ in SOAK:
        r = stats[backend, case, size, workers]
        data.append([backend, r['Samples'], f"{r['AckS']:,.0f}", f"{r['AckSMin']:,.0f}",
                     f"{r['AckSMax']:,.0f}", f"{r['FinalP99NSMax']/1000:,.1f}",
                     f"{r['PeakRSSKiBMax']/1024:.1f}"])
    table(md, ['后端', '窗口数', 'Ack/s', '最低', '最高', '最慢窗口 P99 μs', '峰值 RSS MiB'], data)
    return '\n'.join(md)


def export(rows, out):
    rows.sort(key=lambda r: tuple(r[k] for k in KEY + ['Repeat', 'Window']))
    write_csv(out / 'results.csv', rows, KEY + RAW + LATENCIES + METRICS)
    stats = summarize(rows)
    write_csv(out / 'summary.csv', stats.values())
    (out / 'tables.md').write_text(tables(stats))


def collect(bins, out, resume=False, cpus=None, tail_cpus=None):
    # Persist whole processes atomically. A partial soak is repeated in full.
    path = out / 'results.csv'
    samples = {}
    if resume:
        for row in load(path):
            key = validate(row)
            require(key not in samples, f'duplicate sample {key}')
            samples[key] = derive(row)
    lock = threading.Lock()

    def get(config):
        key = (*config, 1)
        with lock:
            if key in samples and (config[1] != 'soak' or
                                   all((*config, w) in samples for w in range(1, 61))):
                return samples[key]
        rows = measure(config, bins)
        with lock:
            for row in rows:
                samples[validate(row)] = row
            temp = path.with_suffix('.part')
            write_csv(temp, samples.values(), KEY + RAW + LATENCIES + METRICS)
            temp.replace(path)
        return rows[0]

    for cfg in controls():
        get(cfg)
    if cpus:
        def run_set(family, matrix, cores):
            os.sched_setaffinity(0, cores)
            list(acceptance(get, [(family, matrix)]))

        lists = [set(map(int, part.split(','))) for part in cpus]
        require(lists[0].isdisjoint(lists[1]), 'overlapping CPUs')
        # Run fixed sizes with the original CPU set. Only the remaining
        # Memory scenarios share the host with the Redis comparisons.
        list(acceptance(get, [('memory', [m for m in MEMORY if m[0] == 'ack'])]))
        tail = {'pressure', 'headers'} if tail_cpus else set()
        with ThreadPoolExecutor(max_workers=2) as pool:
            mem = pool.submit(run_set, 'memory', [m for m in MEMORY if m[0] not in tail | {'ack'}], lists[0])
            red = pool.submit(run_set, 'redis', REDIS, lists[1])
            red.result()
            if tail_cpus:
                cores = set(map(int, tail_cpus.split(',')))
                require(cores <= lists[1], 'tail CPUs must come from the Redis set')
                pool.submit(run_set, 'memory', [m for m in MEMORY if m[0] in tail], cores).result()
            mem.result()
    else:
        list(acceptance(get))
    with ThreadPoolExecutor(max_workers=2) as pool:
        list(pool.map(get, SOAK))
    return replay(path)


def outliers(rows):
    stats = summarize(rows)
    for family, matrix in [('memory', MEMORY), ('redis', REDIS)]:
        for case, size, n, _ in matrix:
            old, new = (stats[v+'-'+family, case, size, n] for v in ('before', 'final'))
            if (new['AckS'] < old['AckS']*.97 or new['FinalP99NS'] > old['FinalP99NS']*1.05
                    or new['BytesPerMsg'] > old['BytesPerMsg']*1.03):
                yield from pairs(family, [(case, size, n, 5)], ['before', 'final'])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('out', type=Path)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument('--replay', type=Path)
    mode.add_argument('--resume', action='store_true', help='reuse validated processes in out/results.csv')
    mode.add_argument('--isolate', type=Path, help='repeat out-of-tolerance pairs on an idle host')
    parser.add_argument('--split-cpus', nargs=2, metavar=('MEMORY', 'REDIS'),
                        help='two comma-separated Linux CPU lists for parallel comparisons')
    parser.add_argument('--tail-cpus', help='reuse part of the Redis set for pressure and headers')
    args = parser.parse_args()
    if args.tail_cpus and not args.split_cpus:
        parser.error('--tail-cpus requires --split-cpus')
    args.out.mkdir(exist_ok=True, parents=True)
    if args.replay:
        export(replay(args.replay), args.out)
        return
    require(os.getenv('WEGO_REDIS_ADDR'), 'set WEGO_REDIS_ADDR to a dedicated server')
    os.environ.update(GOMAXPROCS='4', GOWORK='off')
    with tempfile.TemporaryDirectory() as tmp:
        bins = build(Path(tmp))
        if args.isolate:
            cases = list(outliers(replay(args.isolate)))
            if cases:
                write_csv(args.out / 'isolated.csv', (measure(cfg, bins)[0] for cfg in cases),
                          KEY + RAW + LATENCIES + METRICS)
            return
        rows = collect(bins, args.out, args.resume, args.split_cpus, args.tail_cpus)
    export(rows, args.out)


if __name__ == '__main__':
    main()
