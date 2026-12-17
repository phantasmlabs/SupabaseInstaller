"""Offline checks for shared retries and the post-stop observation window."""
from concurrent.futures import ThreadPoolExecutor
import io
from pathlib import Path
import sys
import threading
import unittest
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts/ha-lab"))
from fixture import Failure
from seat_load import RetryGate, _cohort, _stream
import staged


class ComparisonSettings(unittest.TestCase):
    def test_rejects_incomplete_drills_before_opening_cache_or_docker(self):
        args = ["staged.py", "--cache", ".", "--report", "unused.json", "--compare-retries"]
        with patch("staged.dependencies") as dependencies:
            for flag, error in (("--allocated", "--compare-retries requires --dcs-tls"),
                                ("--dcs-tls", "--dcs-tls requires --allocated")):
                with patch.object(sys, "argv", args + [flag]), patch.object(sys, "stderr", io.StringIO()) as err:
                    with self.assertRaises(SystemExit) as stopped:
                        staged.main()
                    self.assertEqual(stopped.exception.code, 2)
                    self.assertIn(error, err.getvalue())
            dependencies.assert_not_called()


class GateTests(unittest.TestCase):
    def test_backoff_ceiling_and_success_unblock_the_queue(self):
        gate = RetryGate()
        send = Mock(side_effect=[None] * 4 + ["created", "recovered"])
        cancel = Mock()
        cancel.is_set.return_value = False
        now = [10.0]
        waits = []

        def advance(delay):
            waits.append(round(delay, 3))
            now[0] += delay

        cancel.wait.side_effect = advance
        with patch("seat_load.time") as clock, patch("seat_load.random.uniform", side_effect=lambda low, high: high):
            clock.monotonic.side_effect = lambda: now[0]
            replies = [gate.retry(send, cancel, 30) for _ in range(6)]
        self.assertEqual(waits, [0.35, 0.7, 1.4, 1.5, 1.5, 0])
        self.assertEqual(replies[-2:], ["created", "recovered"])
        self.assertEqual(gate.failures, 0)

    def test_cancellation_and_deadline_release_lock_without_sending(self):
        gate, send, cancel = RetryGate(), Mock(), threading.Event()
        with patch("seat_load.time") as clock:
            clock.monotonic.side_effect = [10, 10, 10.1]
            with patch.object(cancel, "wait") as wait:
                self.assertRaises(Failure, gate.retry, send, cancel, 10.1)
                self.assertAlmostEqual(wait.call_args.args[0], 0.1)
            clock.monotonic.side_effect = [10, 10]
            with patch.object(cancel, "wait", side_effect=lambda _: cancel.set()):
                self.assertIsNone(gate.retry(send, cancel, 20))
        self.assertFalse(gate.lock.locked())
        send.assert_not_called()

    def test_busy_probe_prevents_another_send_and_allows_cancellation(self):
        gate = RetryGate()
        started, release, cancel = threading.Event(), threading.Event(), threading.Event()
        gate.next_probe = 1

        def first():
            started.set()
            if not release.wait(3):
                raise AssertionError("did not release probe")
            return "created"

        second = Mock()
        with ThreadPoolExecutor(2) as pool:
            task = pool.submit(gate.retry, first, threading.Event(), float("inf"))
            try:
                self.assertTrue(started.wait(1))
                self.assertTrue(gate.lock.locked())
                other = pool.submit(gate.retry, second, cancel, float("inf"))
                cancel.set()
                self.assertIsNone(other.result(timeout=1))
                second.assert_not_called()
            finally:
                release.set()
            self.assertEqual(task.result(timeout=1), "created")

    def test_only_uncertain_writes_enter_gate(self):
        lab, gate, cancel = Mock(), Mock(), Mock()
        lab.query.side_effect = ["created", None, "recovered", "created", "created"]
        gate.retry.side_effect = lambda send, *_: send()
        cancel.is_set.return_value = False
        trace, finish = [], threading.Event()
        finish.set()
        result = _stream(lab, 1, threading.Event(), finish, cancel, gate, trace)
        gate.retry.assert_called_once()
        self.assertEqual(lab.query.call_args_list[1], lab.query.call_args_list[2])
        self.assertEqual([t[2] for t in trace], [False, False, True, False, False])
        self.assertEqual(result[2:], (1, 1))


class WindowTests(unittest.TestCase):
    def test_late_ack_and_recovered_row_do_not_count_as_new_writes(self):
        window = {"start": 10, "fenced": 11}
        trace = [(10.9, 11.1, False, "created"), (11.2, 11.3, False, None),
                 (11.5, 11.6, True, None), (12, 12.1, True, None),
                 (12.5, 12.6, True, "recovered"), (13, 13.2, False, "created")]
        result = ([11.1, 12.6, 13.2], [.2, 1.4, .2], 3, 1)
        report = _cohort([result], [trace], window)
        self.assertEqual(report["firstNewWriteByClientMs"], [3200])
        self.assertEqual(report["peakRetriesPerSecond"], 2)
        self.assertEqual(report["attemptsPerRow"], 2)
        self.assertEqual(report["totalRetryWaitMs"], 1000)
        self.assertEqual(report["totalQueryMs"], 800)
        self.assertRaisesRegex(Failure, "missing post-fence", _cohort, [result], [trace[:-1]], window)
        self.assertRaisesRegex(Failure, "counts diverged", _cohort, [result], [trace[1:]], window)
