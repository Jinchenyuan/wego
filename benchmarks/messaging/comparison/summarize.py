"""Validate one full data set, then produce portable CSV files and a report."""
import argparse
import csv
import json
import math
from collections import defaultdict
from pathlib import Path
from statistics import median

from run import BACKENDS, cases

KEY = ['Backend', 'Scenario', 'Size', 'Workers']
PERCENTILES = ['P50', 'P95', 'P99', 'P999']
LATENCIES = [kind + p + 'NS' for kind in ('Publish', 'Delivery', 'Final') for p in PERCENTILES]
RAW = ['Repeat', 'Window', 'Count', 'Deliveries', 'Acks', 'Seconds', 'DrainSeconds',
       'CPU', 'RedisCPU', 'Bytes', 'Allocs', 'RedisCommands', 'Heap', 'GC', 'PauseNS',
       'Goroutines', 'PeakRSSKiB', 'RedisBytes', 'Pending', 'Lag', 'Member0', 'Member1']
METRICS = ['PublishS', 'DeliveryS', 'AckS', 'BytesPerMsg', 'AllocsPerMsg', 'CPUPercent',
           'CPUusPerMsg', 'RedisCPUPercent', 'CmdsPerMsg', 'DrainMS', 'PauseMS']
LABEL = dict(zip(BACKENDS, ['Wego Memory', 'GoChannel', 'Go channel', 'Wego Redis',
                            'Watermill Redis', 'go-redis']))


def require(test, reason):
    if not test:
        raise ValueError(reason)


def flatten(sample):
    row = dict(sample)
    for kind in ('Publish', 'Delivery', 'Final'):
        values = row.pop(kind)
        require(len(values) == 4 and values == sorted(values), 'invalid latency quantiles')
        for p, v in zip(PERCENTILES, values):
            row[kind + p + 'NS'] = v
    row['Member0'], row['Member1'] = row.pop('Members')
    return row


def load(source):
    if source.is_file():
        with source.open(newline='') as f:
            for row in csv.DictReader(f):
                yield {k: row[k] if k in KEY[:2] else json.loads(row[k])
                       for k in KEY + RAW + LATENCIES}
    else:
        for path in sorted(source.glob('*.jsonl')):
            if path.name.startswith(('race-', 'smoke-')):
                continue
            for line in path.read_text().splitlines():
                yield flatten(json.loads(line))


def validate(row):
    b, case, size, workers, rep, window = (row[k] for k in KEY + ['Repeat', 'Window'])
    n, seconds = row['Count'], row['Seconds']
    groups = {'publish': 0, 'fanout': 2}.get(case, 1)
    attempts = 2 if case == 'retry' else 1
    require(n > 0 and seconds > 0, 'invalid counts or duration')
    require(row['Acks'] == n * groups and row['Deliveries'] == n * groups * attempts,
            'inconsistent delivery count')
    require(row['Pending'] == 0 and row['Lag'] == 0, 'backlog after drain')
    require(row['FinalP50NS'] > 0 if groups else not row['FinalP50NS'], 'incorrect completion metric')
    if case == 'burst':
        require(n == 2048 and row['DrainSeconds'] > 0, 'incomplete burst')
    else:
        require(seconds >= (10 if case == 'soak' else 3), 'short measurement')
    if case == 'compete':
        require(min(row['Member0'], row['Member1']) > 0 and row['Member0'] + row['Member1'] == n,
                'incomplete competition')
    if b.endswith('redis'):
        require(row['RedisCommands'] >= n and row['RedisBytes'] > 0, 'missing Redis stats')
    for key in RAW + LATENCIES:
        require(math.isfinite(row[key]) and row[key] >= 0, 'invalid ' + key)
    return b, case, size, workers, rep, window


def derive(row):
    n, t = row['Count'], row['Seconds']
    row.update(PublishS=n/t, DeliveryS=row['Deliveries']/t, AckS=row['Acks']/t,
               BytesPerMsg=row['Bytes']/n, AllocsPerMsg=row['Allocs']/n, CPUPercent=row['CPU']*100/t,
               CPUusPerMsg=row['CPU']*1e6/n, RedisCPUPercent=row['RedisCPU']*100/t,
               CmdsPerMsg=row['RedisCommands']/n, DrainMS=row['DrainSeconds']*1000,
               PauseMS=row['PauseNS']/1e6)
    return row


def samples(source, partial=False):
    expected = {(b, c, s, w, rep, i) for b, c, s, w, rep in cases('full')
                for i in range(1, 61 if c == 'soak' else 2)}
    result = []
    inputs = list(load(source))
    if any(row['Scenario'] == 'ownership' for row in inputs):
        expected.update((*config, 1) for config in cases('ownership'))
    for row in inputs:
        key = validate(row)
        require(key in expected, f'unexpected or duplicate sample {key}')
        expected.remove(key)
        result.append(derive(row))
    require(partial or not expected, f'{len(expected)} missing samples')
    return sorted(result, key=lambda r: (r['Scenario'], r['Size'], r['Workers'],
                                         BACKENDS.index(r['Backend']), r['Repeat'], r['Window']))


def summarize(rows):
    grouped = defaultdict(list)
    for r in rows:
        grouped[tuple(r[k] for k in KEY)].append(r)
    stats = {}
    for key, data in grouped.items():
        row = dict(zip(KEY, key))
        row['Samples'] = len(data)
        for name in METRICS + LATENCIES + ['Goroutines', 'Heap', 'GC', 'PeakRSSKiB', 'RedisBytes']:
            values = [d[name] for d in data]
            row[name] = median(values)
            row[name+'Min'] = min(values)
            row[name+'Max'] = max(values)
        stats[key] = row
    return stats


def write_csv(path, rows, fields=None):
    rows = list(rows)
    with path.open('w', newline='') as f:
        writer = csv.DictWriter(f, fieldnames=fields or list(rows[0]), lineterminator='\n')
        writer.writeheader()
        for row in rows:
            writer.writerow({k: round(v, 6) if k in METRICS or (fields is None and isinstance(v, float))
                             else v for k, v in row.items()})


def table(md, columns, rows):
    md.extend(['', '| ' + ' | '.join(columns) + ' |', '| --- |' + ' ---: |' * (len(columns)-1)])
    md.extend('| ' + ' | '.join(map(str, row)) + ' |' for row in rows)
    md.append('')


def detail(r):
    return [LABEL[r['Backend']], f"{r['AckS']:,.0f}", f"{r['AckSMin']:,.0f}–{r['AckSMax']:,.0f}",
            *(f"{r['Final'+p+'NS']/1000:,.2f}" for p in PERCENTILES),
            f"{r['BytesPerMsg']:,.0f}", f"{r['AllocsPerMsg']:.2f}", f"{r['CPUusPerMsg']:.2f}",
            f"{r['CmdsPerMsg']:.3f}" if r['RedisBytes'] else '—']


def report(rows, stats):
    md = ['# Messaging benchmark results', '',
          'See the [method and environment](README.md), [raw windows](results.csv) and '
          '[summary](summary.csv). Each matrix cell is the median of five independent runs. '
          'Ranges span the observed minimum and maximum. Latencies are medians of per-run '
          'quantiles in microseconds. Ack/s counts confirmed deliveries, including both groups '
          'in fanout. A native channel completion means the handler has returned.', '',
          '## End-to-end delivery', '',
          'Ratios divide Wego throughput by the named comparator. Values above 1 favor Wego. '
          'The native baselines omit framework features. A higher rate does not imply stronger '
          'delivery guarantees. The results apply only to these workloads.']
    for family, impls in [('Memory', BACKENDS[:3]), ('Redis Streams', BACKENDS[3:])]:
        md.extend(['', '### ' + family])
        cells = []
        for size in (128, 1024, 4096, 65536):
            for n in (1, 8, 32, 128):
                a, b, c = [stats[impl, 'ack', size, n] for impl in impls]
                cells.append([f'{size} B / {n}', *(f"{r['AckS']:,.0f}" for r in (a,b,c)),
                              f"{a['AckS']/b['AckS']:.2f}×", f"{a['AckS']/c['AckS']:.2f}×",
                              *(f"{r['FinalP99NS']/1000:,.2f}" for r in (a,b,c))])
        table(md, ['Bytes / workers', *(LABEL[i] for i in impls), 'vs Watermill', 'vs native',
                   'Wego P99', 'Watermill P99', 'Native P99'], cells)
        md += ['Throughput columns show Ack/s. Each comparison has the same maximum number '
               'of outstanding publications. See the raw rows for client and Redis CPU.']
    md += ['', '## Selected configurations', '',
           'CPU is client process time per publication in µs. Commands count Redis client calls '
           'per publication, excluding operations internal to Lua.']
    for case in ('ack', 'fanout', 'compete', 'retry'):
        md += ['', '### ' + {'ack':'Single group','fanout':'Two groups','compete':'Competing readers',
                               'retry':'One immediate retry'}[case] + ' · 128 B, C8']
        table(md, ['Implementation','Ack/s','Range','P50','P95','P99','P99.9','B/msg',
                   'Allocs/msg','CPU µs','Commands'], [detail(r) for r in stats.values()
                    if r['Scenario']==case and r['Size']==128 and r['Workers']==8])
    md += ['### Publish without subscribers · 128 B, C8', '',
           'Memory discards these publications. Redis stores them. No native channel row is '
           'shown because there is no receiver. Compare within each backend only.']
    table(md, ['Implementation','Publish/s','P50 µs','P99 µs','B/msg'],
          ([LABEL[b], f"{r['PublishS']:,.0f}", f"{r['PublishP50NS']/1000:.2f}",
            f"{r['PublishP99NS']/1000:.2f}", f"{r['BytesPerMsg']:,.0f}"]
           for (b,c,_,_),r in stats.items() if c=='publish'))
    md += ['### Blocked handlers · 2,048 messages, 128 B, C8', '',
           'All handlers wait until the last publish returns. Drain time starts when the gate '
           'opens. This bounded burst does not establish an overload limit.']
    table(md, ['Implementation','Drain ms','Min ms','Max ms','Peak RSS MiB'],
          ([LABEL[b], *(f"{r[k]:.2f}" for k in ['DrainMS','DrainMSMin','DrainMSMax']),
            f"{r['PeakRSSKiB']/1024:.1f}"] for (b,c,_,_),r in stats.items() if c=='burst'))
    if ('channel', 'ownership', 128, 8) in stats:
        md += ['## Sender buffer reuse · C8', '',
               'A separate study allows the sender to reuse its buffer after Publish. '
               'GoChannel and the native channel clone the payload once on the publish path. '
               'Wego already takes ownership of a copy. A single read-only handler compares '
               'the full payload against a distinct slice in all three paths. The two sets '
               'of runs are independent, so small differences can reflect host variability.']
        cells = []
        for size in (128, 4096, 65536):
            for b in BACKENDS[:3]:
                orig = stats[b,'ack',size,8]
                owned = stats[b,'ownership',size,8]
                cells.append([f'{size} B / {LABEL[b]}', f"{orig['AckS']:,.0f}",
                              f"{owned['AckS']:,.0f}", f"{owned['FinalP99NS']/1000:.2f}",
                              f"{owned['BytesPerMsg']:,.0f}", f"{owned['AllocsPerMsg']:.2f}"])
        table(md, ['Payload / adapter', 'Default Ack/s','Reuse Ack/s','Reuse P99 µs',
                   'Reuse B/msg','Reuse allocs/msg'], cells)
    md += ['## Ten-minute stability runs', '',
           '60 consecutive ten-second windows per implementation, 128 B and C8. '
           'Rate uses total completions divided by total measurement time. Peak RSS is the '
           'process high-water mark. Redis memory is the largest window-end reading in MiB.']
    soak = []
    for b in BACKENDS:
        data = [r for r in rows if r['Scenario']=='soak' and r['Backend']==b]
        r = stats[b,'soak',128,8]
        n = sum(x['Count'] for x in data)
        soak.append([LABEL[b],f'{n:,}',f"{n/sum(x['Seconds'] for x in data):,.0f}",
                     f"{r['FinalP99NS']/1000:,.2f}", f"{r['FinalP99NSMax']/1000:,.2f}",
                     f"{r['CPUPercent']:.1f}",f"{r['PeakRSSKiBMax']/1024:.1f}",
                     f"{r['RedisBytesMax']/1048576:.1f}" if r['RedisBytesMax'] else '—',
                     f"{r['GoroutinesMin']}–{r['GoroutinesMax']}", sum(x['GC'] for x in data)])
    table(md, ['Implementation','Completions','Ack/s','P99 µs','Worst P99 µs','CPU %',
               'RSS MiB','Redis MiB','Goroutines','GC cycles'],soak)
    md += ['Every retained run completed its ID, attempt, payload and drain checks. No '
           'unexpected duplicate or missing completion was observed in these runs. '
           'These checks do not cover broker crashes, message persistence or network partitions.']
    return '\n'.join(md)+'\n'


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('source', type=Path, help='run directory or results.csv')
    parser.add_argument('output', type=Path)
    args = parser.parse_args()
    rows = samples(args.source)
    stats = summarize(rows)
    args.output.mkdir(parents=True, exist_ok=True)
    write_csv(args.output/'results.csv', rows, KEY + RAW + LATENCIES + METRICS)
    write_csv(args.output/'summary.csv', stats.values())
    (args.output/'REPORT.md').write_text(report(rows, stats))
    print(f'Validated {len(rows)} windows, {len(stats)} configurations')


if __name__ == '__main__':
    main()
