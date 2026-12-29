import calendar
from copy import deepcopy
from unittest import TestCase, mock

import compute as c
import ess_budget as b


NOW = calendar.timegm((2026, 12, 18, 0, 0, 0))
RATE = 57


class Budget(TestCase):
    def setUp(self):
        self.pool = mock.Mock(app="app", cfg=dict(ecs=dict(maxHourlyCents=RATE)))
        self.pool.group.check_group.return_value = dict(TotalCapacity=0)
        self.data = self.pool.data = dict(month="2026-12", reserved=127224, events=[],
                                          workers=[], pending=None)
        for index in range(3):
            t = NOW - 3000 + index * 300
            for off, action in enumerate(["creating", "provisioning", "joining", "joining-complete",
                                          "draining", "releasing", "removing", "removing-complete"]):
                self.data["events"].append(dict(at=t + 30*off, action=action,
                                                name=f"op{index}" if off < 2 else f"worker{index}"))

    def test_historical_settlement_retains_costs_once(self):
        self.assertTrue(b.migrate(self.pool, NOW))
        self.assertEqual(self.data["estimatedCents"], 12)
        self.assertEqual(self.data["reserved"], 12)
        self.assertEqual(len(self.data["settlements"]), 3)
        self.assertEqual(self.data["legacyHeldCents"], 127224)
        self.assertFalse(b.migrate(self.pool, NOW))
        self.pool.event.assert_called_once()
        self.assertLess(self.data["reserved"] + b.next_reservation(RATE, NOW), 42408)

    def test_interrupted_bootstrap_and_regular_release_in_one_ledger(self):
        events = self.data["events"]
        self.data["events"] = []
        for i, (duration, sequence) in enumerate(((70,[0,1,2,7]), (102,[0,1,2,4,5,6,7]),
                                                (121,list(range(8))))):
            base = NOW - 900 + 200 * i
            for j in sequence:
                event = events[i*8+j]
                self.data["events"].append(dict(event, at=base+(duration if j==7 else j)))
        self.data["events"].append(dict(action="paused", name="app", at=NOW))
        self.assertTrue(b.migrate(self.pool, NOW))
        self.assertEqual(self.data["reserved"], 6)
        self.assertEqual(self.data["estimatedCents"], 6)
        self.assertEqual(self.data["legacyHeldCents"], 127224)

    def test_ambiguous_status_keeps_all_holds(self):
        for change in (dict(reserved=42408), dict(workers=[{}]), dict(pending={"action":"releasing"}),
                       dict(events=self.data["events"][:-1]), dict(events=self.data["events"][1:])):
            with mock.patch.dict(self.data, change):
                before = deepcopy(self.data)
                self.assertFalse(b.migrate(self.pool, NOW))
                self.assertEqual(before, self.data)
        self.pool.group.check_group.return_value = dict(TotalCapacity=1)
        self.assertFalse(b.migrate(self.pool, NOW))

    def test_release_retries_and_multiple_workers(self):
        cfg = dict(ecs=dict(maxHourlyCents=RATE), ess={"groupId":"bound"}, cluster="uid")
        journal = mock.Mock()
        journal.read.return_value = None
        pool = c.Pool(None, journal, cfg, "ns", "app")
        pool.group = mock.Mock()
        worker = dict(heldCents=b.next_reservation(RATE, NOW), started=NOW,
                      name="node", ip="10.1.0.1", uid="uid", id="i-test", operation="op")
        hold = worker["heldCents"]
        pool.data.update(month="2026-12", reserved=2*hold, workers=[worker, dict(worker, name="other")])
        pool.group.inspect_worker.return_value = None
        pool.group.remove_worker.side_effect = [False, True]
        pool.start("releasing", worker, NOW+10)
        self.assertEqual(pool.advance(NOW+15), "releasing")
        self.assertEqual(pool.data["reserved"], 2*hold)
        with mock.patch.object(c.nodes, "remove", side_effect=[False,True]):
            self.assertEqual(pool.advance(NOW+20), "removing")
            self.assertEqual(pool.data["reserved"], 2*hold)
            self.assertEqual(pool.advance(NOW+30), "removing-complete")
        self.assertEqual(pool.data["reserved"], hold+1)
        self.assertEqual(pool.data["estimatedCents"], 1)

    def test_leap_year_and_rollover(self):
        feb = calendar.timegm((2028, 2, 1, 0, 0, 0))
        self.assertEqual(b.next_reservation(RATE, feb), 29*24*RATE)
        worker = dict(name="node", operation="op", started=NOW)
        self.data["workers"] = [worker]
        self.assertEqual(b.current(self.data, RATE, feb+60), (29*24*RATE, 0))
        b.settle(self.data, worker, RATE, feb+90)
        self.assertEqual(b.current(self.data, RATE, feb+90), (2,2))
        with self.assertRaises(ValueError):
            b.current(self.data, RATE, NOW)
