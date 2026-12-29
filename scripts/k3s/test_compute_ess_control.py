import json
import os
from pathlib import Path
import socket
from tempfile import TemporaryDirectory
from unittest import TestCase, mock

import compute as c


class ServerPolicy(TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.state = self.root/"ledger"
        self.path = self.root/"control"
        self.cfg = dict(cluster="uid", ess={"groupId":"asg-test"}, ecs=dict(region="region", instanceType="small", maxHourlyCents=57),
                        minNodes=1, maxNodes=3, maxMonthlyCents=90000)
        self.command = dict(cluster="uid", namespace="ns", application="app")
        self.request = dict(enabled=True, maxWorkers=1, template="default", budgetCents=42408,
                            upWindows=1, downWindows=12, cooldown=0)
        self.control = c.compute_control.ESSControl()
        with c.checkpoint.locked(self.state) as journal:
            pool = self.pool(journal)
            pool.data.update(month="", reserved=500)
            pool.pause(True, 123)

    def pool(self, journal):
        return c.Pool(None, journal, self.cfg, "ns", "app")

    def cmd(self, action, **fields):
        with c.checkpoint.locked(self.state) as journal:
            return self.control.handle(self.pool(journal), self.cfg, dict(self.command, action=action, **fields))["ess"]

    def test_atomic_redeploy_restart_and_replay(self):
        before = c.checkpoint.snapshot(self.state)
        plan = self.cmd("essPlan", **self.request)["preview"]
        self.assertEqual(c.checkpoint.snapshot(self.state), before)
        self.cmd("essApply", approval=plan["approval"])
        with self.assertRaises(ValueError):
            self.cmd("essApply", approval=plan["approval"])
        self.control = c.compute_control.ESSControl()
        self.assertEqual(self.cmd("essStatus")["policy"], self.request)
        new = dict(self.request, enabled=False, maxWorkers=2, cooldown=300)
        plan = self.cmd("essPlan", **new)["preview"]
        self.cmd("essApply", approval=plan["approval"])
        self.assertEqual(self.cmd("essStatus")["policy"], new)
        after = c.checkpoint.snapshot(self.state)
        self.assertEqual(after["revision"], before["revision"]+2)
        for key in ("operation", "identity", "month", "reserved", "workers"):
            self.assertEqual(before[key], after[key])

    def test_policy_and_fences(self):
        for diff in (dict(maxWorkers=3), dict(maxWorkers=True), dict(template="big"), dict(enabled=1),
                     dict(budgetCents=0), dict(budgetCents=90001), dict(cooldown=-1), dict(upWindows=61),
                     dict(downWindows=0), dict(other="bad")):
            with self.subTest(diff=diff), self.assertRaises(ValueError):
                self.cmd("essPlan", **dict(self.request, **diff))
        plan = self.cmd("essPlan", **self.request)["preview"]
        with mock.patch.object(c.time, "time", return_value=plan["expires"]), self.assertRaises(ValueError):
            self.cmd("essApply", approval=plan["approval"])
        with c.checkpoint.locked(self.state) as journal:
            pool = self.pool(journal)
            pool.data["revision"] += 1
            pool.save()
        with self.assertRaises(ValueError):
            self.cmd("essApply", approval=plan["approval"])
        with c.checkpoint.locked(self.state) as journal:
            pool = self.pool(journal)
            pool.data["purchases"] = False
            pool.save()
        with self.assertRaises(ValueError):
            self.cmd("essPlan", **self.request)

    def test_resume_requires_remaining_monthly_budget(self):
        with c.checkpoint.locked(self.state) as journal:
            pool = self.pool(journal)
            pool.data.update(month=c.timestamp(c.time.time()), reserved=127224)
            pool.save()
        self.assertEqual(self.cmd("essStatus")["reserved"], 127224)
        with self.assertRaises(c.compute_control.InsufficientBudget):
            self.cmd("essPlan", **self.request)
        with c.checkpoint.locked(self.state) as journal:
            pool = self.pool(journal)
            pool.data.update(workers=[{"name":"active"}])
            pool.save()
        self.cmd("essPlan", **self.request)
        self.assertEqual(c.checkpoint.snapshot(self.state)["reserved"], 127224)
        with mock.patch.object(c.time, "time", return_value=c.time.time()+86400*32):
            self.assertEqual(self.cmd("essStatus")["reserved"], c.ess_budget.next_reservation(57, c.ess_budget._start(c.time.time())))

    def test_socket_isolation(self):
        def send(action, **fields):
            with socket.socket(socket.AF_UNIX) as client:
                client.settimeout(3)
                client.connect(str(self.path))
                client.sendall(json.dumps({**self.command, "action": action, **fields}).encode()+b"\n")
                return json.loads(client.recv(16384))
        with mock.patch.object(c.os, "chown"), c.compute_control.serve(
                self.path, self.state, self.pool, self.cfg, ess_only=True, uid=os.getuid()):
            for field in self.command:
                self.assertTrue(send("essStatus", **{field:"another"})["blocked"])
            self.assertTrue(send("resume")["blocked"])
            self.assertFalse(send("essStatus")["ess"]["policy"]["enabled"])
            self.assertEqual(send("essPlan", **dict(self.request, budgetCents=1)), {"blocked":True, "reason":"budget"})
            plan = send("essPlan", **self.request)["ess"]["preview"]
            self.assertTrue(send("essApply", approval=plan["approval"])["ess"]["policy"]["enabled"])

    def test_ephemeral_credentials_are_only_issued_for_join(self):
        for f in ("hosts", "id"):
            (self.root/f).write_text("mock")
            (self.root/f).chmod(0o600)
        join = dict(identityFile=str(self.root/"id"), knownHosts=str(self.root/"hosts"),
                    tokenFile=str(self.root/"missing"), digest="a"*64, server="https://anchor:6443")
        self.cfg["join"] = join
        self.state = self.root/"ephemeral"
        token = b"K10"+b"a"*64+b"::abcdef.0123456789abcdef"
        with self.assertRaises(FileNotFoundError):
            c.credentials(join)
        with mock.patch.object(c.subprocess, "run") as run, c.checkpoint.locked(self.state) as journal:
            pool = self.pool(journal)
            pool.ephemeral_kubeconfig = "/kube"
            pool.cloud = mock.Mock()
            pool.cloud.inventory.return_value = []
            pool.cloud.quote.return_value = 57
            pool.budget(c.time.time())
            run.assert_not_called()
            run.return_value = mock.Mock(returncode=0, stdout=token)
            c.join_worker(join, "sbi-"+"a"*16, "10.0.0.4", ephemeral_kubeconfig="/kube")
            self.assertEqual(run.call_args_list[0].args[0], ["k3s","token","create","--ttl","15m","--kubeconfig","/kube"])
            self.assertEqual(run.call_args.kwargs["input"], token)
            self.assertNotIn(token.decode(), str(run.call_args.args))
            self.assertFalse(Path(join["tokenFile"]).exists())
            run.return_value.stdout = b"K10"+b"a"*64+b"::server:long-lived"
            with self.assertRaises(ValueError):
                c.join_worker(join, "sbi-"+"a"*16, "10.0.0.4", ephemeral_kubeconfig="/kube")
            self.assertEqual(run.call_count, 3)
            with self.assertRaises(ValueError):
                c.join_worker(join, "sbi-"+"a"*16, "10.0.0.4", server=True, ephemeral_kubeconfig="/kube")

    def test_ephemeral_requires_ess_control(self):
        argv = ["compute.py", "run", "--namespace", "ns", "--name", "app", "--ephemeral-join-token"]
        with mock.patch.object(c.sys, "argv", argv), mock.patch.object(c.sys, "stderr") as stderr, \
                mock.patch.object(c.os, "umask"), self.assertRaises(SystemExit):
            c.main()
        self.assertIn("require paused ESS startup", str(stderr.write.call_args))

    def test_controller_start_paused(self):
        self.state = self.root/"new"
        policy = self.root/"policy.json"
        policy.write_text(json.dumps(dict(self.cfg, anchor={})))
        argv = ["compute.py", "run", "--start-paused", "--authorize-ecs", "uid", "--manager-socket", str(self.path),
                "--namespace", "ns", "--name", "app", "--kubeconfig", "file", "--state", str(self.state),
                "--policy", str(policy)]
        with mock.patch.object(c.sys, "argv", argv), mock.patch.object(c, "validate"), \
                mock.patch.object(c, "os", wraps=os) as system, mock.patch.object(c.release, "kubectl") as kubectl, \
                mock.patch.object(c, "provider", return_value=mock.Mock(spec=c.ess.ESS, identity_anchor=None)), \
                mock.patch.object(c.compute_control, "serve") as serve, mock.patch("builtins.print"), \
                mock.patch.object(c.time, "sleep", side_effect=SystemExit), self.assertRaises(SystemExit):
            system.geteuid.return_value = 0
            system.umask = mock.Mock()
            with mock.patch.object(Path, "lstat", autospec=True, side_effect=self._policy_stat(policy)):
                c.main()
        serve.assert_called_once()
        kubectl.return_value.assert_not_called()
        self.assertTrue(c.checkpoint.snapshot(self.state)["paused"])

    def _policy_stat(self, policy):
        lstat = Path.lstat
        def stat(path):
            if path == policy:
                return mock.Mock(st_uid=0, st_mode=0o100600)
            info = lstat(path)
            return info
        return stat
