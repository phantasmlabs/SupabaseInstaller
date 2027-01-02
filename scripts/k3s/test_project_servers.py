from argparse import Namespace
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
import project_servers as ps


class ProjectServers(unittest.TestCase):
    def setUp(self):
        state = tempfile.TemporaryDirectory()
        self.addCleanup(state.cleanup)
        args = Namespace(ess=False, state=Path(state.name), cluster="cluster", project="shop",
                         namespace="sbi-shop", namespace_uid="ns", operation="a"*32,
                         digest="b"*64, server="10.1.0.1",excluded={"10.1.0.1"})
        self.service = ps.Console(args)
        for obj, name, value in [(ps.cluster_join,"_guard",True),(ps.cluster_join,"status",[]),(ps.cluster_join,"preview","worker"),
                                 (ps.aliyun_boot,"release_digest","version")]:
            mock=patch.object(obj,name,return_value=value)
            mock.start()
            self.addCleanup(mock.stop)

    def request(self,**req):
        return self.service.request(dict(self.service.binding,request=req))

    def test_confirm_only_original_witness_with_current_evidence(self):
        import copy
        old = dict(phase="failed", error=ps.UNCONFIRMED_START)
        self.service.save(old)
        now = int(ps.time.time())
        pins = [dict(name=name, ip="10.1.0."+str(i), uid=name+"-uid")
                for i,name in enumerate(("a","b","w"),1)]
        status = dict(phase="failed", error=old["error"], control=self.service.control, runtimeState="running",
                      nodes=[dict(n,ready=True) for n in pins],
                      starter=dict(phase="protected", automatic=True, synchronous=True,
                                   primary="a",standby="b",witness="w"),
                      health=dict(at=now, heartbeat=now, controller="recorded", writer="a",holder="a",
                                  term=1,quorum="ready",voters=3,sync=1,expected=1))
        proof = dict(members=pins, term=1, controller="ctrl", operation="a"*32, digest="b"*64)
        guard=ps.cluster_join._guard
        for field,value in (("term",2),("operation","foreign"),("digest","changed"),("members",pins[:-1])):
            guard.return_value=dict(proof, **{field:value})
            self.service.confirm_witness(copy.deepcopy(status))
            self.assertEqual(self.service.record,old)
        guard.return_value=proof
        for field,value in (("heartbeat",now-80),("sync",0),("blocked","identity"),("quorum","failed")):
            self.service.confirm_witness(dict(status,health=dict(status["health"],**{field:value})))
            self.assertEqual(self.service.record,old)
        wrong=copy.deepcopy(status)
        wrong["nodes"][2]["uid"]="replacement"
        self.service.confirm_witness(wrong)
        self.assertEqual(self.service.record,old)
        self.service.save(dict(old,stopped=True))
        self.service.confirm_witness(status)
        self.assertEqual(self.service.record,dict(old,stopped=True))
        self.service.save(old)
        self.service.confirm_witness(status)
        self.assertEqual(status["phase"],"joined")
        self.assertNotIn("error",status)
        self.assertEqual(ps.read(self.service.path)["previous"],old)
        self.assertEqual(self.service.record["node"]["uid"],"w-uid")

    def test_pinned_configuration_skips_only_the_display_inventory(self):
        self.service.args.guard_socket = "/run/test.sock"
        guard, status = ps.cluster_join._guard, ps.cluster_join.status
        guard.return_value = {"revision": 2}
        req = dict(action="configurationView", controlRelease=self.service.control["release"])
        self.assertEqual(self.request(**req)["settings"], {"revision": 2})
        guard.assert_called_once_with(self.service.args, **req)
        status.assert_not_called()
        guard.return_value = {"busy": True}
        self.assertTrue(self.request(**req)["busy"])
        for change in [dict(controlRelease="other"), dict(extra=True)]:
            with self.assertRaises(ValueError):
                self.request(**(req | change))
        for phase in ("joining", "draining", "planned", "failed"):
            self.service.record = dict(phase=phase)
            with self.assertRaises(ValueError):
                self.request(**req)
        self.assertEqual(guard.call_count, 2)
        self.service.record = dict(phase="idle")
        self.request(action="configurationView")
        status.assert_called_once_with(self.service.args)
        guard.assert_called_with(self.service.args, action="configurationView")

    def test_lifecycle_excludes_active_membership_changes(self):
        for phase in ("joining", "draining", "planned", "failed"):
            self.service.record = dict(phase=phase)
            with self.assertRaises(ValueError):
                self.request(action="lifecyclePlan", operation="stop")
        ps.cluster_join._guard.assert_not_called()
        self.service.record = dict(phase="planned", plan=dict(expires=1))
        ps.cluster_join._guard.return_value = dict(proof="proof", operation="stop", count=5)
        result = self.request(action="lifecyclePlan", operation="stop",controlProtocol=1)
        self.assertEqual(result["phase"], "idle")
        self.assertEqual(len(result["lifecycle"]["approval"]), 64)

    def test_negotiation_reuses_status_and_blocks_foreign_manager_or_guard(self):
        self.service.args.guard_socket = "guard"
        good = self.service.control
        for descriptor in (None, good, dict(good,release="0"*64)):
            health = dict(at=1)
            if descriptor:
                health["control"] = descriptor
            ps.cluster_join._guard.side_effect = [dict(phase="awaiting-witness"),"running",health]
            if descriptor and descriptor!=good:
                with self.assertRaises(ValueError):
                    self.request(action="status")
            else:
                reply = self.request(action="status")
                self.assertEqual(reply.get("control"),descriptor)
                self.assertEqual(reply["health"],dict(at=1))
        ps.cluster_join._guard.reset_mock()
        for invalid in ({},dict(controlProtocol=True),dict(controlProtocol=2),
                        dict(controlProtocol=1,controlRelease="f"*64)):
            with self.assertRaises(ValueError):
                self.request(action="lifecyclePlan",operation="clean",**invalid)
        ps.cluster_join._guard.assert_not_called()

    def test_reject_wrong_project_and_self(self):
        with self.assertRaises(ValueError):
            self.service.request(dict(self.service.binding,project="other",request={"action":"status"}))
        with patch.object(ps.ssh,"scan") as scan, self.assertRaises(ValueError):
            self.request(action="fingerprint",host="10.1.0.1",port=22)
        scan.assert_not_called()

    def test_entry_dispatch_pinned_to_live_witness(self):
        args = self.service.args
        args.guard_socket = "guard"
        ps.cluster_join.status.return_value = [dict(name="c",role="witness",ready=True,uid="live")]
        for req in (dict(uid="old"),dict(uid="live",host="10.1.0.2")):
            with self.assertRaises(ValueError):
                self.request(action="entryDeploy",**req)
        self.service.record["phase"]="planned"
        with self.assertRaises(ValueError):
            self.request(action="entryDeploy",uid="live")
        ps.cluster_join._guard.assert_not_called()
        self.service.record["phase"]="idle"
        ps.cluster_join._guard.side_effect=[True,dict(phase="protected",entry=dict(phase="deploying"))]
        result=self.request(action="entryDeploy",uid="live")
        self.assertEqual(result["starter"]["entry"]["phase"],"deploying")
        ps.cluster_join._guard.assert_any_call(args,action="entryDeploy",uid="live")

    def test_key_never_persisted_and_approval_consumed_before_start(self):
        key = "private-key-marker"
        req = dict(action="plan",provider="ssh",host="10.1.0.2",port=22,user="root",fingerprint="fp",privateKey=key)
        old = self.request(**req)["plan"]
        current = self.request(**req)["plan"]
        self.assertNotIn(key,self.service.path.read_text())
        with self.assertRaises(ValueError):
            self.request(action="apply",approval=old["approval"],privateKey=key)
        with patch.object(ps.threading,"Thread") as thread:
            command = dict(action="apply",approval=current["approval"],privateKey=key)
            self.assertTrue(self.request(**command)["busy"])
            with self.assertRaises(ValueError):
                self.request(**command)
            thread.return_value.start.assert_called_once()
        self.assertNotIn(key,self.service.path.read_text())
        restarted = ps.Console(self.service.args)
        self.assertEqual(restarted.status([])["phase"],"failed")

    def test_ess_policy_is_project_bound_and_independent(self):
        with patch.object(ps, "ess_request", return_value={"region":"cn-hangzhou"}) as request:
            self.assertEqual(self.request(action="essStatus")["ess"]["region"], "cn-hangzhou")
            request.assert_called_once_with(self.service.args, {"action":"essStatus"})
            self.assertEqual(self.request(action="scalingStatus")["policy"]["maxWorkers"], 0)
            self.service.save(dict(phase="joining"))
            with self.assertRaises(ValueError):
                self.request(action="essApply",approval="0"*64)
            request.assert_called_once()

    def test_local_failures_do_not_blame_credentials_or_expose_details(self):
        req = dict(action="plan",provider="ssh",host="10.1.0.2",port=22,user="root",fingerprint="fp",privateKey="secret")
        with patch.object(ps.aliyun_boot,"release_digest",side_effect=PermissionError("private path")), \
                self.assertRaisesRegex(ps.ssh.CheckFailure, "offline installer") as err:
            self.request(**req)
        self.assertNotIn("private",str(err.exception))
        with patch.object(ps.cluster_join,"_guard",side_effect=ValueError("secret")), \
                self.assertRaisesRegex(ps.ssh.CheckFailure, "placement") as err:
            self.request(**req)
        self.assertNotIn("secret",str(err.exception))

    def test_no_manual_purchase(self):
        with self.assertRaises(ValueError):
            self.request(action="plan",provider="aliyun")
        self.assertFalse(self.request(action="status")["aliyun"])
        self.assertFalse(self.request(action="scalingStatus")["policy"]["enabled"])

    def test_forget_only_verified_worker_and_clear_matching_history(self):
        worker = dict(name="gone",uid="uid",ip="10.1.0.2",removable=True)
        self.service.save(dict(phase="joined",node=worker))
        request = dict(action="forgetReleased",node="gone",uid="uid",host=worker["ip"])
        with patch.object(ps.cluster_join,"status",side_effect=[[worker],[worker],[]]), \
                patch.object(ps.cluster_join,"_guard",return_value=True) as guard:
            with self.assertRaises(ValueError):
                self.request(**dict(request,uid="stale"))
            guard.assert_not_called()
            result = self.request(**request)
            guard.assert_called_once_with(self.service.args,**request)
            self.assertEqual(result["nodes"],[])
            self.assertEqual(result["phase"],"idle")

    def prepare_drain(self):
        node = dict(name="worker",ip="10.1.0.2",uid="worker-uid",ready=True,control=False,drainable=True)
        ps.cluster_join.status.return_value=[node]
        return dict(action="drain",node=node["name"],uid=node["uid"],host=node["ip"],
                    user="root",port=22,fingerprint="SHA256:"+"a"*43,privateKey="private-test-key")

    def test_drain_rejects_control_and_replacement_before_scan(self):
        req=self.prepare_drain()
        for field,value in [("uid","changed"),("host","10.1.0.1"),("node","replacement")]:
            with self.assertRaises(ValueError):
                self.request(**dict(req,**{field:value}))
        ps.cluster_join.status.return_value[0]["control"]=True
        with patch.object(ps.ssh,"scan") as scan, self.assertRaises(ValueError):
            self.request(**{k:req[k] for k in ("node","host","uid","port")},action="drainFingerprint")
        scan.assert_not_called()

    def synchronous(self, req):
        with patch.object(ps.threading,"Thread") as thread:
            self.assertTrue(self.request(**req)["busy"])
            with self.assertRaises(ValueError):
                self.request(**req)
            kw=thread.call_args.kwargs
            kw["target"](*kw["args"])
        self.assertNotIn("private-test-key",self.service.path.read_text())
        return self.request(action="status")

    def test_drain_rollback_after_stop_error(self):
        req=self.prepare_drain()
        with patch.object(ps.project_departure,"remote") as remote:
            remote.stop.side_effect=ValueError("private-test-key")
            self.assertEqual(self.synchronous(req)["phase"],"failed")
            remote.resume.assert_called_once()
        self.assertEqual([c.args[1] for c in ps.cluster_join._guard.call_args_list],
                         ["drainCheck","drainMove","drainRollback"])

    def test_drain_resume_without_secrets_or_second_stop(self):
        req=self.prepare_drain()
        ps.cluster_join._guard.side_effect=[True,True,ValueError(),True]
        with patch.object(ps.project_departure,"remote") as remote:
            self.assertEqual(self.synchronous(req)["resumeUID"],req["uid"])
            self.service=ps.Console(self.service.args)
            with self.assertRaises(ValueError):
                self.request(**req)
            retry={k:req[k] for k in ("node","uid","host")}
            self.assertEqual(self.synchronous(dict(retry,action="drainFinish"))["phase"],"drained")
            remote.stop.assert_called_once()
            remote.resume.assert_not_called()

    def test_failed_migration_never_stops_agent(self):
        req=self.prepare_drain()
        ps.cluster_join._guard.side_effect=[True,ValueError()]
        with patch.object(ps.project_departure,"remote") as remote:
            self.assertEqual(self.synchronous(req)["phase"],"failed")
            remote.stop.assert_not_called()
