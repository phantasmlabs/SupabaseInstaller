from argparse import Namespace
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
import project_servers as ps


class ElasticHA(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        args = Namespace(ess=False, state=Path(directory.name), cluster="cluster", project="shop",
                         namespace="sbi-shop", namespace_uid="ns", operation="a"*32,
                         digest="b"*64, server="10.1.0.1",excluded={"10.1.0.1"}, guard_socket="guard")
        self.service = ps.Console(args)
        self.targets = [dict(host="10.1.0."+n, user="root", port=22, role=role,
                             fingerprint="SHA256:"+n*43, privateKey="secret-marker"*8)
                        for n,role in (("2","mixed"), ("3","witness"))]
        self.nodes = [dict(name="a", uid="uid-a", ip=args.server, ready=True, role="primary")]
        self.live = dict(phase="single",available=True,entry=dict(phase="available"))
        self.actions = []

        def preview(args, target, key, **kwargs):
            self.assertEqual(key, self.targets[0]["privateKey"])
            return target["role"]

        def guard(args, action, **kwargs):
            if action == "starterStatus":
                return dict(self.live)
            if action == "entryDeploy":
                self.assertEqual(kwargs, {"uid":"uid-witness"})
                self.actions.append("entry")
                self.live["entry"] = dict(phase="ready")
            return True

        for obj, name, fn in [(ps.cluster_join,"_guard",guard),
                              (ps.cluster_join,"status",lambda args: list(self.nodes)),
                              (ps.cluster_join,"preview",preview),
                              (ps.cluster_join,"join",self.join),
                              (ps.project_network,"plan",lambda *_:None),
                              (ps.aliyun_boot,"release_digest",lambda: "version")]:
            mock = patch.object(obj,name,side_effect=fn)
            mock.start()
            self.addCleanup(mock.stop)

    def join(self, args, target, key, hostname):
        self.actions.append(hostname)
        if hostname == "mixed":
            self.live.update(phase="awaiting-witness",synchronous=True,standby="mixed")
        else:
            self.live.update(phase="protected",automatic=True,witness="witness")
        node = dict(ip=target["host"],name=hostname,uid="uid-"+hostname,role=hostname,ready=True)
        self.nodes.append(node)
        return node

    def request(self, action, **kw):
        return self.service.request(dict(self.service.binding,request=dict(action=action,**kw)))

    def test_cli_and_manager_share_the_same_socket_and_replay(self):
        import contextlib
        import io
        import socketserver
        import threading
        import standard_deploy as cli
        record = dict(name="shop", namespace="sbi-shop", operation="a"*32, identity=dict(cluster="cluster"))
        path = str(self.service.args.state/"test.sock")
        with socketserver.UnixStreamServer(path, ps.Handler) as server, patch.object(
                cli, "SOCKET", path), contextlib.redirect_stdout(io.StringIO()) as output:
            server.console = self.service
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                cli.deploy(record, self.targets, True)
                cli.deploy(record, self.targets, True)
            finally:
                server.shutdown()
                thread.join()
        self.assertEqual(self.actions, ["mixed","witness","entry"])
        self.assertNotIn("secret-marker", output.getvalue())
        self.assertIn("already protected", output.getvalue())

    def deploy(self):
        plan = self.request("haPlan",targets=self.targets)["haPlan"]
        self.assertNotIn("privateKey",str(plan))
        self.assertNotIn("secret-marker",self.service.path.read_text())
        for approval, targets in (("old",self.targets),(plan["approval"],[dict(t,port=2022) for t in self.targets])):
            with self.assertRaises(ValueError):
                self.request("haApply",approval=approval,targets=targets)
        changed = self.targets[:-1] + [dict(self.targets[-1],privateKey="different-marker"*8)]
        with self.assertRaises(ValueError):
            self.request("haApply",approval=plan["approval"],targets=changed)
        with patch.object(ps.threading, "Thread") as thread:
            kw = dict(approval=plan["approval"],targets=self.targets)
            self.assertTrue(self.request("haApply",**kw)["busy"])
            with self.assertRaises(ValueError):
                self.request("haApply",**kw)
            self.assertTrue(self.request("status")["busy"])
            self.assertNotIn("secret-marker",self.service.path.read_text())
            task = thread.call_args.kwargs
            task["target"](*task["args"])
            self.assertEqual(task["args"][1],{})
        self.assertNotIn("secret-marker",self.service.path.read_text())
        return self.request("status")

    def test_mixed_rollout_failure_stops_before_evolution_and_witness(self):
        ps.cluster_join.join.side_effect = lambda *args: dict(self.join(*args),placementFailed=True)
        self.deploy()
        self.assertEqual(self.service.record["phase"],"failed")
        self.assertEqual(self.actions,["mixed"])
        self.assertNotIn("starterStart",[c.args[1] for c in ps.cluster_join._guard.call_args_list])

    def test_simultaneous_approval_starts_only_one_ha_operation(self):
        from concurrent.futures import ThreadPoolExecutor
        from threading import Barrier, Event
        plan = self.request("haPlan",targets=self.targets)["haPlan"]
        gate, started = Barrier(2), Event()
        def submit():
            gate.wait(timeout=5)
            try:
                return self.request("haApply",approval=plan["approval"],targets=self.targets)["busy"]
            except ValueError:
                return False
        # Leave the single admitted operation in joining until both callers return.
        with patch.object(self.service,"execute_ha",side_effect=lambda *_:started.set()) as launch:
            with ThreadPoolExecutor(2) as pool:
                results = [pool.submit(submit) for _ in range(2)]
                self.assertEqual(sorted(f.result(timeout=10) for f in results),[False,True])
            self.assertTrue(started.wait(5))
            launch.assert_called_once()
        self.assertNotIn("secret-marker",self.service.path.read_text())

    def test_combined_plan(self):
        result = self.deploy()
        self.assertEqual(result["phase"],"joined")
        self.assertEqual(result["haStage"],"complete")
        self.assertEqual(self.actions,["mixed","witness","entry"])
        self.assertTrue(ps.cluster_join.preview.call_args_list[1].kwargs["future_witness"])

    def test_existing_mixed(self):
        self.join(None,self.targets.pop(0),None,"mixed")
        self.actions.clear()
        self.assertEqual(self.deploy()["phase"],"joined")
        self.assertEqual(self.actions,["witness","entry"])

    def test_stop_on_lost_sync(self):
        def lost(*args):
            result = self.join(*args)
            self.live["synchronous"] = False
            return result
        ps.cluster_join.join.side_effect = lost
        self.assertEqual(self.deploy()["phase"],"failed")
        self.assertEqual(self.actions,["mixed"])

    def test_missing_entry_or_duplicate_host(self):
        with self.assertRaises(ValueError):
            self.request("haPlan",targets=[self.targets[0],dict(self.targets[0],role="witness")])
        self.live.pop("entry")
        with self.assertRaisesRegex(ps.ssh.CheckFailure,"HTTPS"):
            self.request("haPlan",targets=self.targets)
        ps.cluster_join.preview.assert_not_called()
