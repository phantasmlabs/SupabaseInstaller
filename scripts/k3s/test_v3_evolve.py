import copy

from pathlib import Path
import sys
import unittest
from unittest.mock import patch, Mock
import v3
import v3_evolve as ev


class Journal:
    def __init__(self,phase):
        self.data=dict(operation="operation",identity=dict(single=True),evolution=dict(phase=phase,
            ha=dict(operation="operation",name="shop",namespace="lab",keysUID="original",
                    cluster="cluster",identity=dict(replicas=["b","c"]))))

    def read(self):
        return copy.deepcopy(self.data)

    def write(self,data):
        self.data=copy.deepcopy(data)


class Evolve(unittest.TestCase):
    def test_active_requires_commit_and_keeps_original_identity(self):
        journal=Journal("committed")
        self.assertIs(ev.active(journal),journal)
        ev.phase(journal,"complete")
        ha=ev.active(journal)
        state=ha.read()
        state["database"]=dict(failover=dict(generation=2))
        ha.write(state)
        self.assertEqual(ha.read(),state)
        self.assertEqual(journal.read()["identity"],dict(single=True))
        for key in ("operation","identity","name","namespace","cluster","keysUID"):
            with self.assertRaises(ValueError):
                ha.write(dict(state,**{key:"replaced"}))

    def test_failure_boundary_uses_durable_state(self):
        for phase in ("freeze","committed","complete"):
            j=Journal("freeze")
            def fail(call, journal):
                ev.phase(journal,phase)
                raise RuntimeError("lost response")
            with patch.object(ev,"advance",fail),patch.object(ev,"rollback") as rollback:
                with self.assertRaises(RuntimeError):
                    ev.resume(None,j)
                self.assertEqual(rollback.called,phase=="freeze")
            if phase!="freeze":
                with self.assertRaises(ValueError):
                    ev.rollback(None,j)

    def test_cancelled_and_complete_idempotent(self):
        for phase in ("cancelled","complete"):
            j=Journal(phase)
            call=Mock()
            self.assertEqual(ev.resume(call,j),dict(stage=phase))
            call.assert_not_called()

    def test_profile_cli(self):
        path=Path(__file__).resolve().parents[2]/"docs"/"examples"
        for mode in ("single","ha","elastic"):
            profile=path/("v3-"+mode+".json")
            argv=["v3","plan","--profile",str(profile),"--kubeconfig","/lab","--authorize-cluster","uid"]
            with patch.object(sys,"argv",argv),patch.object(v3,"plan",return_value={}) as planner:
                v3.main()
            args=planner.call_args.args[1]
            self.assertEqual(args.single,mode=="single")
            self.assertEqual(args.database_node==args.application_node,mode=="single")
            self.assertEqual(bool(args.reader_node),mode=="elastic")

    def test_refuse_unrelated_cluster(self):
        j=Journal("prepare")
        j.data.update(name="shop",namespace="lab")
        j.data["identity"]["db"]="other"
        args=Mock(namespace="lab")
        args.name="shop"
        call=Mock()
        with patch.object(v3,"plan",return_value=dict(db="db",replicas=["b","c"])):
            with self.assertRaises(ValueError):
                ev.run(call,args,j)
        call.assert_not_called()

    def test_tenant_not_ready_never_replays_business_operations(self):
        calls=Mock(side_effect=[b'{"spec":{"clusterIP":"10.43.0.7"}}', RuntimeError(), b"false", b"true"])
        with patch("core_pg.time.sleep"):
            ev.v3_apps.wait_tenant(calls,"shop")
        self.assertEqual(calls.call_count,4)
        for probe in calls.call_args_list[1:]:
            self.assertIn("realtime-dev/health",probe.args[-2])
            self.assertNotIn("POST",probe.args[-2])
            self.assertEqual(probe.args[-1],"10.43.0.7")

    def test_after_commit_recovery_only_completes_remaining_steps(self):
        j=Journal("committed")
        j.data["name"]="shop"
        j.data["evolution"]["writer"]={"primary":"shop-pg"}
        with patch.object(ev,"_guard",return_value=({"primary":"shop-pg"},{})), \
             patch.object(ev.core_pg,"sql",return_value=ev.core_pg.SYNC), \
             patch.object(ev,"_gate") as gate,patch.object(ev.v3_apps,"wait_tenant") as tenant, \
             patch.object(ev.v3_expand,"undo") as undo:
            tenant.side_effect=[ValueError("not ready"),None]
            with self.assertRaises(ValueError):
                ev.resume(None,j)
            self.assertEqual(j.read()["evolution"]["phase"],"committed")
            self.assertEqual(ev.resume(None,j),{"stage":"complete"})
            self.assertEqual(gate.call_count,2)
            undo.assert_not_called()
