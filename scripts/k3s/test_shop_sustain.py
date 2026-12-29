import unittest
from unittest.mock import patch, Mock
from itertools import count

import shop_sustain as s


class Sustained(unittest.TestCase):
    def test_unique_across_windows(self):
        ids, a, b = set(), s.Sample(), s.Sample()
        self.assertIsNone(s.record(a, ids, 2, 123456, 10))
        self.assertEqual(s.record(b, ids, 2, 123456, 2), "integrity")
        self.assertEqual(b.errors, {"duplicate": 1})
        a.merge(b)
        self.assertEqual(a.failed, [0, 0, 1])
        self.assertEqual(a.ops, [0, 0, 1])

    def test_percentiles_use_all_successes(self):
        a, b = s.Sample(), s.Sample()
        for ms in range(101):
            (a if ms < 100 else b).add(1, 0, ms)
        b.add(2, "503", 9999)
        a.merge(b)
        report = a.report("total", 0, 20, 4)
        self.assertEqual((report["p95"], report["p99"], report["qps"]), (95, 99, 5.05))
        self.assertEqual(report["errors"], {"503": 1})

    def simulate(self, duration, latency, error=None):
        clock = [0]
        calls = []
        orders = count(100001)
        def request(conn, path, token, user, op, sku):
            calls.append(conn)
            if len(calls) <= 6:
                return 0
            clock[0] += latency
            if error:
                return error
            return next(orders) if op == 2 else 0
        events = []
        with patch.object(s, "request", request), patch.object(s, "emit", events.append), \
                patch.object(s.time, "monotonic", lambda: clock[0]), \
                patch.object(s.http.client, "HTTPConnection", side_effect=lambda *a, **k: Mock()) as connect:
            success = s.run("/rpc/test", 123, ["unused"]*1000, 1, duration)
        self.assertEqual(connect.call_count, 2)
        self.assertEqual(events[0]["kind"], "warmup")
        self.assertEqual(events[-1]["kind"], "total")
        self.assertEqual(sum(r["orders"] for r in events[1:-1]), events[-1]["orders"])
        self.assertEqual(sum(sum(r["ops"])+sum(r["failed_ops"]) for r in events[1:-1]), len(calls)-6)
        return success, events[1:-1], events[-1]

    def test_continuous_ten_minutes(self):
        ok, windows, total = self.simulate(600, .25)
        self.assertTrue(ok)
        self.assertEqual(len(windows), 60)
        self.assertEqual(total["qps"], 4)
        self.assertEqual(sum(total["ops"]), 2400)
        self.assertEqual(sum(r["elapsed"] for r in windows), 600)

    def test_stop_severe_latency(self):
        ok, windows, total = self.simulate(600, 1.5)
        self.assertFalse(ok)
        self.assertEqual(total["stop_reason"], "sustained_latency")
        self.assertLess(total["elapsed"], 40)

    def test_stop_error_limit(self):
        ok, windows, total = self.simulate(600, .125, "503")
        self.assertFalse(ok)
        self.assertEqual(total["stop_reason"], "errors")
        self.assertEqual(sum(total["failed_ops"]), 8)
        self.assertEqual(total["errors"], {"503": 8})

    def test_pacer_does_not_catch_up(self):
        now = [10.]
        stop = Mock()
        stop.is_set.return_value = False
        stop.wait.side_effect = lambda dt: now.__setitem__(0, now[0]+dt)
        with patch.object(s.time, "monotonic", lambda: now[0]):
            pacer = s.Pacer(8)
            self.assertTrue(pacer.acquire(stop, 20))
            now[0] += 8
            self.assertTrue(pacer.acquire(stop, 20))
            self.assertTrue(pacer.acquire(stop, 20))
            self.assertEqual(now[0], 18.125)
            self.assertFalse(pacer.acquire(stop, 18.25))
            stop.set()
            stop.is_set.return_value = True
            self.assertFalse(pacer.acquire(stop, 20))

    def test_busy_includes_failure_and_excludes_pacing(self):
        a, b = s.Sample(), s.Sample()
        a.add(1, 0, 400)
        b.add(2, "503", 600)
        a.merge(b)
        row = a.report("total", 0, 2, 32, 20)
        self.assertEqual(row["avg_inflight"], .5)
        self.assertEqual(row["rate"], 20)
        self.assertEqual(row["qps"], .5)

    def test_global_cap_across_clients(self):
        events = []
        orders = count(100001)
        def request(conn, path, token, user, op, sku):
            return next(orders) if op == 2 else 0
        with patch.object(s, "request", request), patch.object(s, "emit", events.append), \
                patch.object(s.http.client, "HTTPConnection", side_effect=lambda *a, **k: Mock()):
            self.assertTrue(s.run("/rpc/test", 123, ["unused"]*1000, 8, .25, rate=40))
        self.assertLessEqual(sum(events[-1]["ops"]), 10)
        self.assertGreater(sum(events[-1]["ops"]), 1)
        self.assertEqual(events[-1]["rate"], 40)
