"""Verify stage isolation, matched pairs and CSV replay rejection."""
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

import reuse


class ReuseTests(unittest.TestCase):
    def test_matrix(self):
        controls = list(reuse.controls())
        self.assertEqual(len(controls), len(set(controls)))
        for extra in (False, True):
            with patch.object(reuse, 'extra_rounds', return_value=extra):
                cases = list(reuse.acceptance(lambda cfg: cfg))
            self.assertEqual(len(cases), len(set(cases)))
            self.assertTrue(set(cases).isdisjoint(controls))
            start = 0
            for family, matrix in [('memory', reuse.MEMORY), ('redis', reuse.REDIS)]:
                for case, size, workers, count in matrix:
                    for i in range(1, count + 1 + 5*extra):
                        order = ['before', 'final'] if i % 2 else ['final', 'before']
                        self.assertEqual(cases[start:start+2],
                                         [(v+'-'+family, case, size, workers, i) for v in order])
                        start += 2
            self.assertEqual(start, len(cases))

    def test_missing_sample(self):
        with patch.object(reuse, 'load', return_value=[]):
            with self.assertRaisesRegex(ValueError, 'missing sample'):
                reuse.replay(None)

    def test_resume_preserves_completed_sample(self):
        from summarize import KEY, RAW, LATENCIES, METRICS, derive, write_csv

        cfg = next(reuse.controls())
        row = dict.fromkeys(RAW + LATENCIES, 0)
        row.update(dict(zip(KEY + ['Repeat'], cfg)))
        row.update(Count=1, Deliveries=1, Acks=1, Seconds=3, FinalP50NS=1, Window=1)
        with TemporaryDirectory() as folder:
            out = Path(folder)
            write_csv(out / 'results.csv', [derive(row)], KEY + RAW + LATENCIES + METRICS)
            with patch.object(reuse, 'controls', return_value=[cfg]), \
                 patch.object(reuse, 'acceptance', return_value=[]), \
                 patch.object(reuse, 'SOAK', []), patch.object(reuse, 'measure') as call:
                self.assertEqual(len(reuse.collect({}, out, resume=True)), 1)
                call.assert_not_called()
