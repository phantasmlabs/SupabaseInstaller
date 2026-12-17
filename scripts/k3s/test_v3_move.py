import tempfile
from pathlib import Path
from unittest import TestCase, mock

import checkpoint
import v3_move as move


class Move(TestCase):
    def test_gap_or_foreign_backup(self):
        base=dict(system="123",timeline=3)
        backup=dict(base,startLSN="0/FF",endLSN="0/100")
        snap=dict(base,flush="0/101")
        arm=dict(base,floor="0/102")
        move.continuity(backup,snap,arm)
        for bad in [dict(endLSN="0/102"),dict(startLSN="0/101"),dict(system="7"),dict(timeline=2)]:
            with self.assertRaises(ValueError):
                move.continuity(dict(backup,**bad),snap,arm)
        with self.assertRaises(ValueError):
            move.continuity(backup,snap,dict(arm,floor="0/100"))

    def test_exclusive_with_reader_state(self):
        with tempfile.TemporaryDirectory() as temp:
            path=Path(temp)/"project"
            with checkpoint.locked(path) as outer,checkpoint.locked(path/"readers"):
                outer.write(dict(name="shop"))
            with checkpoint.locked(path,reader_journal=True) as active:
                self.assertEqual(active.read()["name"],"shop")
                with self.assertRaises(ValueError):
                    with checkpoint.locked(path,reader_journal=True):
                        self.fail("second controller")
            with self.assertRaises(ValueError):
                with checkpoint.locked(path):
                    self.fail("unexpected child directory")

    def setUp(self):
        self.ctl=mock.Mock(prepared=True,old="pg",s=dict(generation=1,phase="route"))
        self.journal=mock.Mock()
        self.move=dict(phase="switch",generation=1,primary="pg",winner="pg-b",before={})
        self.journal.read.return_value=dict(migration=self.move)
        control=mock.patch.object(move.core_failover,"Controller",return_value=self.ctl)
        control.start()
        self.addCleanup(control.stop)

    def test_failed_audit_never_routes_or_cancels(self):
        with mock.patch("v3_audit.snapshot",return_value={}),self.assertRaises(ValueError):
            move.step(None,self.journal)
        self.assertNotIn("after",self.move)
        self.ctl.tick.assert_not_called()
        self.journal.write.assert_not_called()
        with self.assertRaises(ValueError):
            move.cancel(None,self.journal)

    def test_term_mismatch(self):
        self.move["generation"]=0
        with self.assertRaises(ValueError):
            move.step(None,self.journal)
        self.ctl.tick.assert_not_called()

    def test_stop_failure_never_elects(self):
        self.move["phase"]="stop"
        self.ctl.s.update(phase="watch",uid="original")
        self.ctl.stop.side_effect=RuntimeError()
        with self.assertRaises(RuntimeError):
            move.step(None,self.journal)
        self.assertEqual(self.ctl.s["phase"],"watch")
        self.assertEqual(self.move["phase"],"stop")
        self.ctl.elect.assert_not_called()

    def test_only_requested_peer(self):
        self.ctl.s.update(phase="elect")
        move.step(None,self.journal)
        self.ctl.elect.assert_called_once_with(preferred="pg-b")
        self.ctl.tick.assert_not_called()
