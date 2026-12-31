"""Validate and report P0 samples, keeping the original comparison separate."""
import argparse
from pathlib import Path

from p0 import BASE, EXTRAS, FAMILIES, SIZES, VARIANTS, WORKERS, archived_cases, cases
from summarize import KEY, RAW, LATENCIES, METRICS, derive, load, require, summarize, table, validate, write_csv


def samples(source, partial=False):
    expected = {(b, c, s, w, rep, i) for b, c, s, w, rep in archived_cases()
                for i in range(1, 61 if c == 'soak' else 2)}
    rows = []
    for row in load(source):
        key = validate(row)
        require(key in expected, f'unexpected or duplicate sample {key}')
        expected.remove(key)
        rows.append(derive(row))
    require(partial or not expected, f'{len(expected)} missing samples')
    return sorted(rows, key=lambda r: tuple(r[k] for k in KEY + ['Repeat', 'Window']))


def four(stats, family, size=128, workers=8, case='ack'):
    return [stats[f'{v}-{family}', case, size, workers] for v in VARIANTS]


def change(x, y):
    return f'{(x/y - 1)*100:+.1f}%'


def report(rows, stats):
    md = ['# Archived P0 experiments', '',
          'These prototypes were removed. See the [current results](../auto/REPORT.md).', '',
          'See [method](../README.md#p0-experiments), [raw measurements](results.csv), '
          '[summary](summary.csv) and [中文分析](FINDINGS.zh-CN.md).', '',
          f'Before uses `{BASE[:12]}`. Default and Fast use the same new binary. '
          'Fast selects read-only delivery bytes in Memory and a 5 ms recovery poll in Redis. '
          'Watermill uses the same shared, read-only source buffer as the first comparison. '
          'Each rate is the median of five runs unless noted. '
          'C is the number of publishers and the worker limit per subscription.']
    for family in FAMILIES:
        name = 'Memory' if family == 'memory' else 'Redis Streams'
        md += ['', f'## {name}', '', 'Throughput in confirmed messages per second. '
               'P99 is end-to-end time in microseconds. The percentage change compares '
               'Fast to Default. The ratio compares Fast to Watermill.']
        cells, costs = [], []
        key = 'BytesPerMsg' if family == 'memory' else 'CmdsPerMsg'
        fmt = ',.0f' if family == 'memory' else '.3f'
        for size in SIZES:
            for w in WORKERS:
                variants = four(stats, family, size, w)
                before, default, fast, wm = variants
                label = f'{size} B / {w}'
                cells.append([label, *(f"{r['AckS']:,.0f}" for r in variants),
                              change(fast['AckS'], default['AckS']),
                              f"{fast['AckS']/wm['AckS']:.2f}×",
                              *(f"{r['FinalP99NS']/1000:,.2f}" for r in variants)])
                costs.append([label, *(format(r[key], fmt) for r in variants),
                              *(f"{r['CPUusPerMsg']:.2f}" for r in (default, fast)),
                              *(f"{r['AllocsPerMsg']:.2f}" for r in (default, fast)),
                              f"{fast['AckSMin']:,.0f}–{fast['AckSMax']:,.0f}"])
        table(md, ['Size / C','Before','Default','Fast','Watermill','Change','Ratio',
                   'P99 before','P99 default','P99 fast','P99 WM'], cells)
        metric = 'allocated bytes' if family == 'memory' else 'Redis client commands'
        md += [f'The first four values are {metric} per message. CPU is process time in '
               'microseconds per publication. The range is the minimum and maximum Fast Ack/s.']
        table(md, ['Size / C','Before','Default','Fast','Watermill','CPU default','CPU fast',
                   'Allocs default','Allocs fast','Fast range'], costs)
    md += ['## Extended scenarios', '',
           '128 B and C8. Fanout counts publications confirmed by both groups. '
           'Retry rejects the first attempt. Watermill Redis retries locally while Wego '
           'parks the message in Redis. Burst measures the time to drain after releasing '
           '2,048 blocked messages. Lower drain time is better.']
    cells = []
    for family in FAMILIES:
        for case in EXTRAS:
            variants = four(stats, family, case=case)
            key, unit = ('DrainMS', 'ms') if case == 'burst' else ('PublishS', 'msg/s')
            cells.append([f'{family} {case} ({unit})', *(f'{r[key]:,.2f}' for r in variants),
                          change(variants[2][key], variants[1][key])])
    table(md, ['Scenario','Before','Default','Fast','Watermill','Fast vs default'], cells)
    md += ['## Fast stability runs', '',
           'Each process completed 60 ten-second windows at 128 B and C8. '
           'Throughput uses total confirmed deliveries divided by measured wall time. '
           'P99 is the median or maximum of the window P99s.']
    cells = []
    for family in FAMILIES:
        backend = 'fast-' + family
        data = [r for r in rows if r['Scenario'] == 'soak' and r['Backend'] == backend]
        r = stats[backend, 'soak', 128, 8]
        n = sum(d['Acks'] for d in data)
        cells.append([family, f'{n:,}', f"{n/sum(d['Seconds'] for d in data):,.0f}",
                      f"{r['FinalP99NS']/1000:,.2f}", f"{r['FinalP99NSMax']/1000:,.2f}",
                      f"{r['PeakRSSKiBMax']/1024:.1f}",
                      f"{r['GoroutinesMin']}–{r['GoroutinesMax']}",
                      f"{r['CPUPercent']:.1f}", sum(d['GC'] for d in data)])
    table(md, ['Fast backend','Confirmed','Ack/s','P99 µs','Worst P99 µs','RSS MiB',
               'Goroutines','CPU %','GC cycles'], cells)
    md += ['The runner verified each ID, attempt, payload and final acknowledgement. '
           'All Redis groups drained with zero pending and zero lag. '
           'This tests a closed loop against a local server without AOF or snapshots. '
           'The separate crash test uses AOF.']
    return '\n'.join(md)+'\n'


def current_samples(source):
    expected = {(*case, 1) for case in cases()}
    rows = []
    for row in load(source):
        key = validate(row)
        require(key in expected, f'unexpected or duplicate sample {key}')
        expected.remove(key)
        rows.append(derive(row))
    require(not expected, f'{len(expected)} missing samples')
    return sorted(rows, key=lambda r: tuple(r[k] for k in KEY + ['Repeat']))


def current_report(rows, stats):
    md = ['# Wego Messaging 自动优化复测', '',
          f'使用同一套驱动对照提交 `{BASE[:12]}` 和当前实现，两组均使用默认消息语义。'
          '两版轮换执行顺序，每轮预热 1 秒、测量 3 秒，每项 3 轮，Memory 64 KiB、128 并发追加 6 轮。表中为全部轮次的中位数。'
          '并发数同时限制发布者和单组处理器数量。吞吐单位为 Ack/s，P99 单位为 µs。'
          '内存开销为每条消息的分配字节数，Redis 开销为每条消息的客户端命令数。']
    cells = []
    for (backend, scenario, size, workers), before in stats.items():
        if not backend.startswith('before-'):
            continue
        family = backend.split('-')[1]
        current = stats['current-' + family, scenario, size, workers]
        name = 'Memory' if family == 'memory' else ('Redis 私有订阅' if scenario == 'private' else 'Redis 命名组')
        metric = 'BytesPerMsg' if family == 'memory' else 'CmdsPerMsg'
        fmt = ',.0f' if family == 'memory' else '.3f'
        cells.append([f'{name} / {size} B / {workers}', f"{before['AckS']:,.0f}", f"{current['AckS']:,.0f}",
                      change(current['AckS'], before['AckS']),
                      *(f"{r['FinalP99NS']/1000:,.2f}" for r in (before, current)),
                      *(format(r[metric], fmt) for r in (before, current))])
    table(md, ['场景 / 大小 / 并发', '原吞吐', '当前吞吐', '变化', '原 P99', '当前 P99', '原开销', '当前开销'], cells)
    md += ['## 高并发复查', '']
    stress = [r for r in rows if r['Workers'] == 128]
    for title, first in [('最初 3 轮', True), ('追加 6 轮', False)]:
        subset = summarize([r for r in stress if (r['Repeat'] <= 3) == first])
        before, current = [subset[v + '-memory', 'ack', 65536, 128]['AckS'] for v in ('before', 'current')]
        md.append(f'- {title}，64 KiB、128 并发下吞吐由 {before:,.0f} 变为 {current:,.0f} Ack/s，变化 {change(current, before)}。')
    md += ['', '## 适用范围', '',
           '- Memory 在单队列、1 至 64 KiB、含当前批次最多 8 条待确认消息时，可以复用框架内部的重试副本。'
           '每个流最多保留 1,016 KiB 的空闲缓冲区。大批次在锁外复制，消费者始终可以修改或保留收到的载荷。',
           '- Redis 命名组仍在每次读取前检查跨实例重试。没有延迟任务且无需回收时，Lua 脚本省去时间查询和到期任务查询。'
           '这些操作在 Redis 内部执行，表中的客户端命令数不包含它们。',
           '- Redis 私有订阅只有一个读取者，可以短暂复用空检查。提交重试会使检查结果失效。'
           '两类订阅均使用原有 API，框架自动选择读取路径。', '',
           '每轮排空后检查消息数量、载荷和确认结果，Redis 积压与待确认均为零。'
           '同机 Redis 测试关闭 AOF 和快照，样本较少，小幅差异可能来自环境波动。'
           '详见[原始数据](results.csv)、[汇总表](summary.csv)和[复现步骤](../README.md#p0-experiments)。']
    return '\n'.join(md) + '\n'


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('source', type=Path)
    parser.add_argument('output', type=Path)
    parser.add_argument('--archive', action='store_true', help='replay the retired prototype measurements')
    args = parser.parse_args()
    rows = samples(args.source) if args.archive else current_samples(args.source)
    stats = summarize(rows)
    args.output.mkdir(parents=True, exist_ok=True)
    write_csv(args.output/'results.csv', rows, KEY + RAW + LATENCIES + METRICS)
    write_csv(args.output/'summary.csv', stats.values())
    (args.output/'REPORT.md').write_text(report(rows, stats) if args.archive else current_report(rows, stats))
    print(f'Validated {len(rows)} windows, {len(stats)} configurations')


if __name__ == '__main__':
    main()
