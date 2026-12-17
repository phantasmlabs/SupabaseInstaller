from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import TestCase, mock

import database as db


class Controller(TestCase):
    def setUp(self):
        temp = TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.cfg = dict(pool="db", nodes=["db-a", "db-b", "db-c"], proxy="db-proxy",
                        directory=temp.name, readConnections=4, maxLagBytes=8192, failureWindows=2)
        for name in ("inspect", "db_route.disable", "db_route.reconcile", "db_promote.sample",
                     "db_promote.promote", "db_replica.seed", "Pool.identity", "Pool.stopped", "Pool.sql"):
            patcher = mock.patch("database." + name)
            setattr(self, name.split(".")[-1], patcher.start())
            self.addCleanup(patcher.stop)
        self.inspect.return_value = {"db-a": "id"}
        self.identity.return_value = self.seed.return_value = "99"
        self.reconcile.return_value = dict(readers=["db-b"])
        self.sample.return_value = dict(primary="db-a", candidate="db-b", system="99")
        self.sql.side_effect = lambda n,q: 'FIRST 1 ("db-b")' if q.startswith("SHOW") else "2"
        self.stopped.return_value = True

    def step(self, state="state"):
        with db.checkpoint.locked(self.root / state) as journal:
            return db.Pool(self.cfg, journal).tick()

    def test_demand(self):
        self.step()
        self.step()
        self.seed.assert_called_once()
        self.sql.side_effect = lambda n,q: 'FIRST 1 ("db-b")' if q.startswith("SHOW") else "4"
        self.assertEqual(self.step()["action"], "expanded")
        self.assertEqual(self.step()["action"], "routed")
        self.assertEqual(self.seed.call_count, 2)

    def test_no_fallback_or_early_promotion(self):
        self.step()
        self.identity.side_effect = ValueError("unavailable")
        self.assertEqual(self.step()["action"], "suspect")
        with self.assertRaisesRegex(ValueError, "three-node"):
            self.step()
        self.promote.assert_not_called()
        self.assertEqual(self.disable.call_count, 2)

    def test_duplicate_owner_and_identity(self):
        self.step()
        with self.assertRaisesRegex(ValueError, "ledger"):
            self.step("second")
        self.inspect.return_value = {"db-a": "replacement"}
        with self.assertRaisesRegex(ValueError, "container"):
            self.step()

    def test_persistent_intent_on_lost_response(self):
        self.cfg["readConnections"] = 2
        self.step()
        self.identity.side_effect = [ValueError(), ValueError(), "99"]
        self.step()
        self.promote.side_effect = ValueError("response lost")
        for _ in range(2):
            with self.assertRaisesRegex(ValueError, "response lost"):
                self.step()
        self.assertEqual(self.promote.call_count, 2)
        self.assertEqual(db.checkpoint.snapshot(self.root / "state")["phase"], "promoting")
        self.assertEqual(self.seed.call_count, 2)

    def test_sql_failure_cannot_kill_running_node(self):
        self.cfg["readConnections"] = 2
        self.step()
        self.stopped.return_value = False
        self.identity.side_effect = ValueError("full")
        self.step()
        with mock.patch.object(db.Pool, "run", side_effect=ValueError("alive")):
            with self.assertRaisesRegex(ValueError, "alive"):
                self.step()
        self.promote.assert_not_called()

    def test_preprovision_for_ha(self):
        self.cfg["minStandbys"] = 2
        self.assertEqual(self.step()["action"], "expanded")
        self.assertEqual(self.seed.call_count, 2)
        self.cfg["minStandbys"] = 3
        with self.assertRaisesRegex(ValueError, "minimum"):
            db.validate(self.cfg)
