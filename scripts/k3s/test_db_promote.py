import json
import unittest
from unittest.mock import Mock

import db_promote as db


class Promotion(unittest.TestCase):
    def setUp(self):
        self.leader = dict(fsync="on", system="7245", timeline="0000000A",
                           sync='FIRST 1 ("db-b")', commit="on",
                           sender=[dict(user="replicator", state="streaming", sync="sync",
                                        flush="1/20")])
        self.standby = dict(fsync="on", system="7245", started=100, recovery=True,
                            paused="not paused", replay="1/21", receive="1/21",
                            receiver=dict(host="db-a", state="streaming", timeline=10))
        self.fence = Mock(return_value=True)
        self.commands = []
        self.record = db.sample(self.run_db, "db-a", "db-b")
        self.commands.clear()

    def run_db(self, node, *argv):
        self.commands.append((node, argv[0]))
        if argv[0] == "pg_ctl":
            self.assertEqual(node, "db-b")
            self.assertEqual(argv[-1], "promote")
            self.standby.update(recovery=False, history="9\t0/50\tprev\n10\t1/21\tbranch\n")
            return ""
        return json.dumps(self.leader if node == "db-a" else self.standby)

    def promote(self):
        return db.promote(self.run_db, self.fence, self.record)

    def test_success_and_lost_reply(self):
        self.standby["receiver"] = None
        self.assertEqual(self.promote(), "db-b")
        self.assertEqual(self.promote(), "db-b")
        self.assertEqual(self.commands.count(("db-b", "pg_ctl")), 1)
        self.assertEqual(self.fence.call_count, 2)
        self.fence.assert_called_with("db-a")

    def test_reject_ambiguous_sender(self):
        for change in (dict(sync='ANY 1 ("db-b","db-c")'), dict(sync="*"),
                       dict(commit="remote_write"), dict(commit="local"), dict(fsync="off"),
                       dict(sync="db-c"), dict(sender=[]), dict(sender=self.leader["sender"] * 2),
                       dict(sender=[dict(self.leader["sender"][0], sync="async")])):
            with self.subTest(change=change), self.assertRaises(ValueError):
                orig = self.leader
                self.leader = dict(orig, **change)
                try:
                    db.sample(self.run_db, "db-a", "db-b")
                finally:
                    self.leader = orig

    def test_sampling_needs_live_receiver(self):
        self.standby["receiver"] = None
        with self.assertRaises(ValueError):
            db.sample(self.run_db, "db-a", "db-b")

    def test_no_fence_no_promotion(self):
        for result in (False, None, 1, "true"):
            self.fence.return_value = result
            with self.assertRaises(ValueError):
                self.promote()
        self.assertEqual(self.commands, [])

    def test_never_promote_unsafe_candidate(self):
        for change in (dict(started=99), dict(system="1"), dict(fsync="off"),
                       dict(paused="pause requested"), dict(receive="1/1F"),
                       dict(replay="1/20"), dict(replay="0/FFFFFFFF"),
                       dict(receiver=dict(self.standby["receiver"], host="db-c")),
                       dict(receiver=dict(self.standby["receiver"], timeline=11)),
                       dict(recovery=False), dict(recovery=False, history="10 1/1F"),
                       dict(recovery=False, history="9 1/20")):
            with self.subTest(change=change), self.assertRaises(ValueError):
                orig = self.standby
                self.standby = dict(orig, **change)
                try:
                    self.promote()
                finally:
                    self.standby = orig
        self.assertNotIn(("db-b", "pg_ctl"), self.commands)

    def test_cannot_fence_on_malformed_intent(self):
        for change in (dict(primary="db-b"), dict(candidate="db-b'"), dict(flush="0/0"),
                       dict(timeline=True), dict(system=""), dict(started=0)):
            with self.assertRaises(ValueError):
                db.promote(self.run_db, self.fence, dict(self.record, **change))
        self.fence.assert_not_called()
