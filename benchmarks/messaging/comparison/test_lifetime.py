"""Guard the boundaries between ownership controls and acceptance runs."""
import unittest

import lifetime


class LifetimeTest(unittest.TestCase):
    def test_unique_controls(self):
        controls = list(lifetime.controls())
        self.assertEqual(len(controls), len(set(controls)))
        for case in ('ack', 'compare', 'clone'):
            self.assertEqual(9, sum(row[:2] == ('wm-memory', case) for row in controls))

    def test_rounds(self):
        from unittest.mock import patch

        for repeat in (False, True):
            with patch.object(lifetime, 'extra_rounds', return_value=repeat):
                configs = lifetime.acceptance(lambda cfg: cfg)
            self.assertEqual(len(configs), len(set(configs)))
            self.assertTrue(set(configs).isdisjoint(lifetime.controls()))
            for family, matrix in [('memory', lifetime.MEMORY), ('redis', lifetime.REDIS)]:
                for case, size, workers, n in matrix:
                    for version in ('before', 'final'):
                        reps = [row[-1] for row in configs if row[:4] == (version+'-'+family, case, size, workers)]
                        self.assertEqual(list(range(1, n + 1 + 5*repeat)), reps)
