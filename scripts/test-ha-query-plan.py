#!/usr/bin/env python3
import json
from pathlib import Path
import subprocess
import sys
import unittest


class PlanSummary(unittest.TestCase):
    def run_tool(self, text):
        result = subprocess.run(
            [sys.executable, Path(__file__).with_name("ha-query-plan.py")],
            input=text, capture_output=True, text=True, check=False,
        )
        self.assertNotIn("SENSITIVE", result.stdout + result.stderr)
        return result

    def test_inclusive_buffers_estimates_and_spills(self):
        plan = [{"Plan": {"Node Type": "Sort", "Shared Hit Blocks": 10,
                          "Sort Space Type": "Disk", "Actual Rows": 12,
                          "Plans": [{"Node Type": "Index Scan", "Index Cond": "SENSITIVE",
                                     "Plan Rows": 120, "Actual Rows": 12, "Actual Loops": 10,
                                     "Shared Hit Blocks": 10},
                                    {"Node Type": "Seq Scan", "Actual Loops": 0,
                                     "Actual Rows": 0, "Plan Rows": 1000}]},
                 "Execution Time": 3.1}]
        result = self.run_tool(json.dumps(plan) + '\n[{"Plan":{"Node Type":"Bitmap Index Scan"}}]')
        self.assertEqual(result.returncode, 0)
        a, b = json.loads(result.stdout)
        self.assertEqual(a["shared_hits"], 10)
        self.assertEqual(a["estimate_mismatches"], 1)
        self.assertEqual(a["spill_nodes"], 1)
        self.assertEqual(a["sort_nodes"], 1)
        self.assertEqual(a["index_scans"], 1)
        self.assertEqual(a["seq_scans"], 1)
        self.assertEqual(a["execution_ms"], 3.1)
        self.assertEqual(b["index_scans"], 1)
        self.assertIsNone(b["execution_ms"])
        self.assertIsNone(b["shared_hits"])

    def test_malformed_input_never_echoed(self):
        for text in ("", "[]", "SENSITIVE", "[{}]", '[{"Plan":{"Node Type":"Sort","Actual Rows":"SENSITIVE"}}]',
                     '[{"Plan":{"Node Type":"Scan","Plans":"SENSITIVE"}}]'):
            with self.subTest(text=text):
                result = self.run_tool(text)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, "")

    def test_limit_can_stop_index_scan_early(self):
        plan = [{"Plan": {"Node Type": "Limit",
                          "Plans": [{"Node Type": "Index Scan", "Actual Loops": 1,
                                     "Actual Rows": 10, "Plan Rows": 100}]}}]
        result = self.run_tool(json.dumps(plan))
        self.assertEqual(json.loads(result.stdout)[0]["estimate_mismatches"], 0)


if __name__ == "__main__":
    unittest.main()
