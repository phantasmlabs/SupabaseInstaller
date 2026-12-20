import unittest
from unittest.mock import patch

import shop_compare


class Comparison(unittest.TestCase):
    def test_failures_are_weighted_and_slow_runs_included(self):
        rows = [dict(qps=q, p95=p, ops=[q*10], failed_ops=[e])
                for q, p, e in [(100, 500, 1), (300, 100, 0)]]
        result = shop_compare.summarize(rows)
        self.assertEqual(result["failure_pct"], round(100/4001, 4))
        self.assertEqual(result["qps_cv_pct"], 50)
        self.assertEqual(result["p95_over_target"], 1)
        self.assertEqual(result["mean_p95_ms"], 300)

    def test_incomplete_runs_never_silently_excluded(self):
        with patch("pathlib.Path.read_text", return_value='{"concurrency": 8}'):
            with self.assertRaises(ValueError):
                shop_compare.compare(["a","b"], ["c","d"])
        with self.assertRaises(ValueError):
            shop_compare.compare(["a","b"], ["c"])

    def test_reverse_order_and_ledger_match(self):
        import json
        lines = []
        for arm, speed in (("after", 105), ("before", 100)):
            lines.append(arm)
            for i, n in enumerate((8, 16, 32, 64)):
                lines.append(json.dumps(dict(concurrency=n, orders=i+1, ops=[1000], qps=speed,
                                            p95=123, elapsed=10, errors={}, failed_ops=[0])))
            lines.append("4|4|4 0")
        with patch("pathlib.Path.read_text", return_value="\n".join(lines)):
            data = shop_compare.compare(docker=["a","b"])
            self.assertEqual(data[-1]["after"]["qps"], 105)
        lines[-1] = "4|4|3 0"
        with patch("pathlib.Path.read_text", return_value="\n".join(lines)):
            with self.assertRaises(ValueError):
                shop_compare.compare(docker=["a","b"])
