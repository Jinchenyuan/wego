"""Validate all P1 measurements and generate the Chinese comparison report."""
import argparse
from pathlib import Path
from statistics import median

from p0 import BASE
from p1 import cases, MATRIX
from summarize import KEY, RAW, LATENCIES, METRICS, derive, load, require, summarize, table, validate, write_csv


def samples(source):
    expected = {(*case, 1) for case in cases()}
    expected.update((*case, i) for case in cases('p1-soak') for i in range(1, 61))
    rows = []
    sources = [source] if source.is_file() else [source / 'p1', source / 'p1-soak']
    for path in sources:
        for row in load(path):
            key = validate(row)
            require(key in expected, f'unexpected or duplicate sample {key}')
            expected.remove(key)
            rows.append(derive(row))
    require(not expected, f'{len(expected)} missing samples')
    return sorted(rows, key=lambda r: tuple(r[k] for k in KEY + ['Repeat', 'Window']))


def delta(current, before):
    return f'{(current / before - 1) * 100:+.1f}%'


def report(rows, stats):
    md = ['# Wego Messaging P1 性能复测', '',
          f'P0 使用提交 `{BASE[:12]}` 加上[当时工作区的生产代码差异](p0.patch)。'
          'P1 自动复用 Memory 内部缓冲区并合并同一 Redis 消费者的并发确认，应用端无需修改。'
          '详见[复现步骤](../README.md#p1-experiments)、[原始数据](results.csv)、[汇总表](summary.csv)和[分析](FINDINGS.zh-CN.md)。', '',
          '各实现按相同驱动串行运行，P0 和 P1 每轮交换执行顺序。确认测试预热 1 秒、测量 3 秒，最后排空。'
          '并发 32 和 128 各测 9 轮，其他并发各测 5 轮。下表为中位数。'
          '吞吐为每秒确认数，P99 为发布到确认返回的微秒数。']
    ack, burst, cost, goals = [], [], [], []

    def goal(label, a, b, target, lower=False):
        ratio = b/a
        ok = ratio <= 1+target/100 if lower else ratio >= 1+target/100
        goals.append([label, ('≤' if lower else '≥') + f'{target:+d}%', delta(b, a), '通过' if ok else '未达到'])

    for family, scenario, size, workers, refs in MATRIX:
        def get(variant):
            return stats[f'{variant}-{family}', scenario, size, workers]

        a, b = get('p0'), get('p1')
        mem = family == 'memory'
        label = f'{"Memory" if mem else "Redis"} / {size} B / {workers}'
        if scenario == 'burst':
            burst.append([workers, f"{a['DrainMS']:.2f}", f"{b['DrainMS']:.2f}",
                          delta(b['DrainMS'], a['DrainMS']), *(f"{r['CmdsPerMsg']:.3f}" for r in (a, b))])
            goal(f'Redis 排空 / {workers}', a['DrainMS'], b['DrainMS'], -15, True)
            continue
        ack.append([label, f"{a['AckS']:,.0f}", f"{b['AckS']:,.0f}", delta(b['AckS'], a['AckS']),
                    *(f"{r['FinalP99NS']/1000:,.2f}" for r in (a, b)),
                    f"{get('watermill')['AckS']:,.0f}" if 'watermill' in refs else '—'])
        metric, fmt = ('BytesPerMsg', ',.0f') if mem else ('CmdsPerMsg', '.3f')
        cost.append([label, *(format(r[metric], fmt) for r in (a, b)),
                     *(f"{r['CPUusPerMsg']:.2f}" for r in (a, b)),
                     *(f"{r['PauseMS']:.2f}" for r in (a, b))])
        if mem and workers == 128:
            old = get('original')['AckS']
            goal(f'{label} 吞吐，相对 P0 之前的 {old:,.0f}', old, b['AckS'], 0)
        elif mem and size in (128, 65536):
            goal(label + ' 吞吐', a['AckS'], b['AckS'], -3)
        elif not mem and workers >= 32:
            goal(label + ' 吞吐', a['AckS'], b['AckS'], 15)
            goal(label + ' 命令数', a['CmdsPerMsg'], b['CmdsPerMsg'], -20, True)
        elif not mem and workers == 1:
            goal(label + ' 吞吐', a['AckS'], b['AckS'], -3)
            goal(label + ' P99', a['FinalP99NS'], b['FinalP99NS'], 5, True)

    table(md, ['后端 / 消息 / 并发', 'P0', 'P1', '吞吐变化', 'P0 P99', 'P1 P99', 'Watermill 吞吐'], ack)
    md += ['Watermill GoChannel 共享不可变输入，Wego 保留发送缓冲区复用与消费端写隔离。'
           'Watermill Redis 每个工作协程各有一个读者，Wego 每个订阅用一个读者。'
           '这些差异影响结果，空白项未复测。', '', '## Redis 积压排空', '',
           '处理器阻塞时先发布 2,048 条消息，再从解除阻塞开始计时，直到所有确认返回。']
    table(md, ['并发', 'P0 ms', 'P1 ms', '耗时变化', 'P0 命令/条', 'P1 命令/条'], burst)
    md += ['## 资源开销', '',
           'Memory 为每条分配字节数，Redis 为每条客户端命令数，脚本内操作不单独计数。'
           'CPU 为每条消息的进程 CPU 时间，暂停为每个窗口的 GC 暂停总时长。']
    table(md, ['后端 / 消息 / 并发', 'P0 开销', 'P1 开销', 'P0 CPU µs', 'P1 CPU µs',
               'P0 暂停 ms', 'P1 暂停 ms'], cost)
    md += ['## 验收', '', '除明确标示外均相对 P0 计算，目标按未舍入的中位数判定。']
    table(md, ['场景', '变化目标', '实测变化', '结果'], goals)
    md += ['## 10 分钟稳定性测试', '',
           '两个进程同时运行，每个进程 60 个 10 秒窗口。稳态数据单独统计，不参与上述串行性能对照。'
           '每个窗口检查消息 ID、内容、投递次数与确认结果。Redis 排空后核对 Pending 和 Lag 均为零。']
    cells = []
    for backend, scenario, size, workers, _ in cases('p1-soak'):
        data = [r for r in rows if r['Backend'] == backend and r['Scenario'] == scenario]
        count = sum(r['Acks'] for r in data)
        goroutines = [r['Goroutines'] for r in data]
        heap = [r['Heap']/2**20 for r in data]
        cells.append([f'{backend} / {size} B / {workers}', f'{count:,}',
                      f"{count/sum(r['Seconds'] for r in data):,.0f}",
                      f"{median(r['FinalP99NS'] for r in data)/1000:,.2f}",
                      f'{min(goroutines)}–{max(goroutines)}',
                      f'{median(heap[:10]):.1f} → {median(heap[-10:]):.1f}',
                      f"{max(r['PeakRSSKiB'] for r in data)/1024:.1f}"])
    table(md, ['场景', '确认总数', '平均 Ack/s', 'P99 µs', 'goroutine 范围',
               '前后各 10 窗口堆内存中位数 MiB', '峰值 RSS MiB'], cells)
    return '\n'.join(md)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('source', type=Path)
    parser.add_argument('output', type=Path)
    args = parser.parse_args()
    rows = samples(args.source)
    stats = summarize(rows)
    args.output.mkdir(parents=True, exist_ok=True)
    write_csv(args.output / 'results.csv', rows, KEY + RAW + LATENCIES + METRICS)
    write_csv(args.output / 'summary.csv', stats.values())
    (args.output / 'REPORT.md').write_text(report(rows, stats))
    print(f'Validated {len(rows)} windows, {len(stats)} configurations')


if __name__ == '__main__':
    main()
