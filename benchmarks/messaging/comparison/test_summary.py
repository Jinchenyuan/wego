"""Check matrix coverage and reject incomplete performance data."""
import tempfile
import unittest
from collections import Counter
from pathlib import Path

import p0
import p0_report
import p1
import p1_report
from run import cases
from summarize import RAW, LATENCIES, samples, validate


class SummaryTest(unittest.TestCase):
    def test_plan(self):
        scheduled = list(cases('full'))
        self.assertEqual(len(set(scheduled)), 611)
        self.assertEqual(Counter(row[1] for row in scheduled), {
            'ack': 480, 'fanout': 30, 'compete': 20, 'retry': 20,
            'publish': 25, 'burst': 30, 'soak': 6,
        })
        self.assertEqual(len(set(cases('ownership'))), 45)

    def test_p0_plan(self):
        scheduled = list(p0.cases())
        self.assertEqual(len(set(scheduled)), 54)
        self.assertEqual(len(list(p0.cases(quick=True))), 26)
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(ValueError, '54 missing samples'):
                p0_report.current_samples(Path(directory))
        scheduled = list(p0.archived_cases())
        self.assertEqual(len(scheduled), len(set(scheduled)))
        self.assertEqual(Counter(r[1] for r in scheduled), {
            'ack': 640, 'fanout': 40, 'retry': 40, 'burst': 40, 'soak': 2,
        })
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(ValueError, '880 missing samples'):
                p0_report.samples(Path(directory))

    def test_p1_plan(self):
        scheduled = list(p1.cases())
        self.assertEqual(len(scheduled), 196)
        self.assertEqual(len(set(scheduled)), 196)
        self.assertEqual(len(set(p1.cases('p1-race'))), 40)
        self.assertEqual(len(set(p1.cases('p1-soak'))), 2)
        with tempfile.TemporaryDirectory() as directory:
            (Path(directory) / 'p1').mkdir()
            (Path(directory) / 'p1-soak').mkdir()
            with self.assertRaisesRegex(ValueError, '316 missing samples'):
                p1_report.samples(Path(directory))

    def test_incomplete_set(self):
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(ValueError, '965 missing samples'):
                samples(Path(directory))

    def test_retry(self):
        row = dict.fromkeys(RAW + LATENCIES, 0)
        row.update(Backend='wego-memory', Scenario='retry', Size=128, Workers=8,
                   Repeat=1, Window=1, Count=10, Deliveries=20, Acks=10, Seconds=3,
                   FinalP50NS=100)
        validate(row)
        for bad in (dict(Deliveries=10), dict(Acks=9), dict(Lag=1), dict(Pending=1),
                    dict(Seconds=2.9), dict(CPU=float('nan'))):
            with self.assertRaises(ValueError):
                validate(dict(row, **bad))


if __name__ == '__main__':
    unittest.main()
