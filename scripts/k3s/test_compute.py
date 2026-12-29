from contextlib import ExitStack
import json
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import TestCase, mock

import compute as c


class Compute(TestCase):
    def setUp(self):
        stack = ExitStack()
        self.addCleanup(stack.close)
        root = stack.enter_context(TemporaryDirectory())
        self.journal = stack.enter_context(c.checkpoint.locked(Path(root) / "state"))
        self.cfg = dict(cluster="cluster-a", workers=[], minNodes=1, maxNodes=3,
                        upWindows=1, downWindows=1, cooldown=5)
        self.cloud = mock.Mock()
        self.cloud.inventory.return_value = []
        self.cloud.quote.return_value = 100
        self.inventory = [dict(name="server", schedulable=True, control=True)]
        for method in ("discover", "prefer_removal", "verify", "resume", "drain", "drained", "remove"):
            setattr(self, method, stack.enter_context(mock.patch.object(c.nodes, method)))
        self.discover.return_value = self.inventory
        self.observe = stack.enter_context(mock.patch.object(c.capacity, "observe", return_value={"signal": "up"}))
        stack.enter_context(mock.patch.object(c, "credentials", return_value=b"secret-token"))

    def pool(self):
        return c.Pool(mock.Mock(), self.journal, self.cfg, "lab", "shop", self.cloud)

    def enable(self):
        self.cfg.update(ecs=dict(maxHourlyCents=100), join={}, maxMonthlyCents=74400)

    def test_existing_spare_first(self):
        worker = dict(name="worker", ip="10.0.0.2", uid="a")
        self.cfg["workers"].append(worker)
        c.validate(self.cfg)
        self.inventory.append(dict(worker, control=False, schedulable=False, ready=True, cordoned=True))
        self.assertEqual(self.pool().tick(100)["action"], "resuming-complete")
        self.resume.assert_called_once()
        self.cloud.ensure.assert_not_called()
        self.inventory[-1].update(uid="changed")
        with self.assertRaisesRegex(ValueError, "replaced"):
            self.pool().tick(200)

    def test_budget_and_inventory(self):
        self.enable()
        self.cfg.update(maxMonthlyCents=74399)
        with self.assertRaisesRegex(ValueError, "monthly"):
            self.pool().tick(100)
        self.cloud.quote.return_value = 101
        with self.assertRaisesRegex(ValueError, "hourly"):
            self.pool().tick(110)
        self.cloud.inventory.return_value = [dict(id="id", operation="op", hostname="host", ip="ip")]
        with self.assertRaisesRegex(ValueError, "drift"):
            self.pool().tick(120)
        self.cloud.ensure.assert_not_called()

    @mock.patch.object(c, "join_worker")
    def test_recover_purchase_and_release(self, join):
        self.enable()
        self.cloud.ensure.side_effect = [ValueError("lost"), {"id": "i-one"}]
        with self.assertRaisesRegex(ValueError, "lost"):
            self.pool().tick(100)
        self.assertEqual(self.pool().tick(110)["action"], "joining")
        calls = self.cloud.ensure.call_args_list
        self.assertEqual(calls[0], calls[1])
        self.assertEqual(self.pool().data["reserved"], 74400)
        self.cloud.inspect.return_value = dict(ip="10.0.0.2", status="Running")
        self.verify.return_value = dict(schedulable=True, uid="u")
        self.assertEqual(self.pool().tick(120)["action"], "joining-complete")
        join.assert_called_once()
        self.inventory.append(dict(self.pool().data["workers"][0], control=False, ready=True, schedulable=True))
        self.observe.return_value = dict(signal="down")
        self.drain.side_effect = [False, True]
        self.cloud.release.side_effect = [False, True]
        self.assertEqual(self.pool().tick(130)["action"], "draining")
        self.cloud.release.assert_not_called()
        self.assertEqual(self.pool().tick(140)["action"], "releasing")
        self.remove.assert_not_called()
        self.cloud.inspect.return_value = None
        self.assertEqual(self.pool().tick(150)["action"], "removing-complete")
        self.assertEqual(self.pool().data["workers"], [])
        self.assertEqual(self.pool().data["reserved"], 74400)

    def test_cluster_claim(self):
        system = mock.Mock()
        system.side_effect = lambda *args, body=None: body or b""
        self.pool().claim(system)
        obj = json.loads(system.call_args.kwargs["body"])
        system.side_effect = None
        system.return_value = json.dumps(obj)
        self.pool().claim(system)
        obj["data"]["operation"] = "other"
        system.return_value = json.dumps(obj)
        with self.assertRaisesRegex(ValueError, "different"):
            self.pool().claim(system)

    @mock.patch.object(c.subprocess, "run")
    def test_ssh(self, run):
        cfg = dict(server="https://internal:6443", digest="a"*64, identityFile="/id", knownHosts="/hosts")
        c.join_worker(cfg, "sbi-" + "a"*16, "10.0.0.2")
        self.assertIn("join-agent", run.call_args.args[0][-1])
        c.join_worker(cfg, "sbi-" + "a"*16, "10.0.0.2", server=True)
        self.assertIn("join-server", run.call_args.args[0][-1])
        self.assertNotIn("secret-token", str(run.call_args.args))
        self.assertEqual(run.call_args.kwargs["input"], b"secret-token")
        with self.assertRaises(ValueError):
            c.join_worker(cfg, "sbi-" + "a"*16, "8.8.8.8")

    def test_authorization_missing(self):
        with TemporaryDirectory() as root:
            policy = Path(root) / "policy"
            policy.write_text(json.dumps(dict(self.cfg, ecs={})))
            argv = ["compute", "tick", "--namespace", "lab", "--name", "shop",
                    "--policy", str(policy), "--state", root, "--kubeconfig", "/kube"]
            with mock.patch.object(c.sys, "argv", argv), mock.patch.object(c, "validate"), \
                    mock.patch.object(c.ecs, "ECS") as adapter, mock.patch.object(c.sys, "stderr") as err:
                with self.assertRaises(SystemExit):
                    c.main()
                self.assertIn("explicit cluster authorization", str(err.write.call_args_list))
                adapter.assert_not_called()

    def test_unconfirmed_purchase_expires(self):
        self.enable()
        self.cloud.ensure.side_effect = ValueError("lost")
        with self.assertRaisesRegex(ValueError, "lost"):
            self.pool().tick(100)
        with self.assertRaisesRegex(ValueError, "stale"):
            self.pool().tick(1900)
        self.cloud.ensure.assert_called_once()

    def anchor(self):
        self.cfg["anchor"] = dict(name="server", uid="initial", ip="10.0.0.1")
        self.inventory[0].update(self.cfg["anchor"], ready=True)
        c.validate(self.cfg)

    def test_anchor_cannot_be_enrolled_or_replaced(self):
        self.anchor()
        self.cfg["workers"].append(dict(self.cfg["anchor"], name="other"))
        with self.assertRaisesRegex(ValueError, "duplicate"):
            c.validate(self.cfg)
        self.cfg["workers"].clear()
        self.inventory[0]["uid"] = "replacement"
        with self.assertRaisesRegex(ValueError, "initial server"):
            self.pool().tick(100)
        self.prefer_removal.assert_not_called()

    def test_plan_no_mutations(self):
        self.anchor()
        self.enable()
        pool = self.pool()
        before = json.dumps(pool.data)
        system = mock.Mock(return_value="")
        pool.claim(system, preview=True)
        self.assertEqual(system.call_count, 1)
        result = pool.tick(100, preview=True)
        self.assertEqual(result["action"], "create")
        self.assertEqual(result["afterCents"], 74400)
        self.assertEqual(result["remainingCents"], 0)
        self.assertEqual(before, json.dumps(pool.data))
        self.assertIsNone(self.journal.read())
        self.cloud.ensure.assert_not_called()
        self.prefer_removal.assert_not_called()
        self.cfg["maxMonthlyCents"] -= 1
        with self.assertRaisesRegex(ValueError, "monthly"):
            self.pool().tick(110, preview=True)
        self.assertIsNone(self.journal.read())

    def test_pause_across_restart_with_missing_receipt(self):
        self.anchor()
        self.enable()
        self.cloud.ensure.side_effect = [ValueError("lost"), {"id": "i-one"}]
        with self.assertRaisesRegex(ValueError, "lost"):
            self.pool().tick(100)
        self.assertEqual(self.pool().tick(105, preview=True)["action"], "reconcile")
        self.pool().pause(True, 110)
        self.pool().pause(True, 111)
        self.discover.reset_mock()
        self.assertEqual(self.pool().tick(120)["action"], "paused")
        self.discover.assert_not_called()
        self.cloud.ensure.assert_called_once()
        self.pool().pause(False, 130)
        self.assertEqual(self.pool().tick(140)["action"], "joining")
        self.assertEqual(*self.cloud.ensure.call_args_list)
        self.assertEqual(self.pool().data["reserved"], 74400)
        self.assertEqual([x["action"] for x in self.pool().data["events"]],
                         ["creating", "paused", "resumed", "joining"])
        self.cloud.inspect.return_value = dict(ip="10.0.0.1", status="Running")
        with mock.patch.object(c, "join_worker") as join:
            with self.assertRaisesRegex(ValueError, "protected"):
                self.pool().tick(150)
            join.assert_not_called()

    def test_no_scale_down_of_anchor_or_unowned_node(self):
        self.anchor()
        self.inventory.append(dict(name="foreign", schedulable=True))
        self.observe.return_value = {"signal": "down"}
        self.assertEqual(self.pool().tick(100)["action"], "hold")
        self.drain.assert_not_called()
        self.cloud.release.assert_not_called()

    def test_cli_plan_then_pause_resume(self):
        self.anchor()
        root = self.journal.path.parent
        policy = root / "policy"
        policy.write_text(json.dumps(self.cfg))
        state = root / "pool"
        call = mock.Mock(return_value=json.dumps({"metadata": {"uid": "cluster-a"}}))
        def run(action):
            argv = ["compute", action, "--namespace", "lab", "--name", "shop",
                    "--policy", str(policy), "--state", str(state), "--kubeconfig", "/kube"]
            with mock.patch.object(c.sys, "argv", argv), mock.patch.object(c.release, "kubectl", return_value=call), \
                    mock.patch("builtins.print") as output:
                c.main()
                return json.loads(output.call_args.args[0])
        self.assertTrue(run("plan")["preview"])
        self.assertFalse(state.exists())
        self.assertTrue(run("pause")["paused"])
        call.reset_mock()
        self.assertEqual(run("tick")["action"], "paused")
        call.assert_not_called()
        self.assertFalse(run("resume")["paused"])
        self.assertEqual(run("tick")["action"], "hold")

    def test_single_server_default_is_unpaid(self):
        self.anchor()
        cfg = c.initial_policy(self.cfg["cluster"], self.inventory)
        self.assertNotIn("ecs", cfg)
        self.assertEqual(cfg["anchor"], self.cfg["anchor"])
        with self.assertRaisesRegex(ValueError, "single"):
            c.initial_policy("cluster-a", self.inventory * 2)
        self.inventory[0]["ready"] = False
        with self.assertRaisesRegex(ValueError, "ready"):
            c.initial_policy("cluster-a", self.inventory)

    def test_reconcile_when_metrics_unavailable(self):
        self.anchor()
        self.enable()
        self.cloud.ensure.side_effect = ValueError("missing response")
        with self.assertRaisesRegex(ValueError, "missing response"):
            self.pool().tick(100)
        self.observe.return_value = dict(signal="hold")
        self.assertEqual(self.pool().tick(110)["action"], "hold")
        self.cloud.ensure.assert_called_once()
        w = self.pool().data["pending"]["worker"]
        self.cloud.inventory.return_value = [dict(operation=w["operation"], hostname=w["name"], id="i-1")]
        self.assertEqual(self.pool().tick(120)["action"], "joining")
        self.cloud.ensure.assert_called_once()
        self.assertEqual(self.pool().data["reserved"], 74400)

    @mock.patch.object(c, "join_worker")
    def test_single_to_three_and_back(self, join):
        self.anchor()
        self.enable()
        self.cfg["maxMonthlyCents"] *= 2
        for i in (1, 2):
            self.cloud.ensure.return_value = dict(id="i-" + str(i))
            self.assertEqual(self.pool().tick(100*i)["action"], "joining")
            ip = "10.0.0." + str(i+1)
            self.cloud.inspect.return_value = dict(ip=ip, status="Running")
            self.verify.return_value = dict(schedulable=True, uid="w"+str(i))
            self.assertEqual(self.pool().tick(100*i+10)["action"], "joining-complete")
            w = self.pool().data["workers"][-1]
            self.inventory.append(dict(w, control=False, ready=True, schedulable=True))
            self.cloud.inventory.return_value.append(dict(w, hostname=w["name"]))
        self.assertEqual(self.pool().tick(300)["action"], "hold")
        self.observe.return_value = dict(signal="down")
        self.drain.return_value = self.drained.return_value = self.remove.return_value = True
        self.cloud.release.return_value = True
        for i in (2, 1):
            self.assertEqual(self.pool().tick(500-50*i)["action"], "removing-complete")
            self.inventory.pop()
        self.assertEqual(self.pool().tick(500)["action"], "hold")
        self.assertEqual(self.cloud.ensure.call_count, 2)
        self.assertEqual(self.cloud.release.call_count, 2)
        self.assertEqual(self.pool().data["workers"], [])
        self.assertEqual(self.pool().data["reserved"], 148800)

    def test_operator_limits_persist_and_revocation_blocks_new_purchases(self):
        self.anchor()
        self.enable()
        pool = self.pool()
        pool.save()
        def send(action, **fields):
            live = self.pool()
            return c.compute_control.apply(live, self.cfg, dict(action=action,
                operation=live.data["operation"], revision=live.data.get("revision", 0), **fields))
        for maximum, monthly in [(4, 100), (2, 74401), (True, 0), (2, -1)]:
            with self.assertRaises(ValueError):
                send("limits", maxNodes=maximum, monthly=monthly)
        result = send("limits", maxNodes=2, monthly=100)
        self.assertEqual(result["maxNodes"], 2)
        self.assertEqual(result["ceiling"], 3)
        with self.assertRaisesRegex(ValueError, "monthly"):
            self.pool().tick(110)
        send("limits", maxNodes=3, monthly=74400)
        self.assertFalse(send("revoke")["purchases"])
        self.assertEqual(self.pool().tick(120)["reason"], "purchases revoked")
        self.cloud.ensure.assert_not_called()
        with self.assertRaisesRegex(ValueError, "stale"):
            c.compute_control.apply(self.pool(), self.cfg, dict(action="resume", revision=0,
                                    operation=pool.data["operation"]))

    def test_revocation_after_lost_reply(self):
        self.anchor()
        self.enable()
        self.cloud.ensure.side_effect = ValueError("lost")
        with self.assertRaisesRegex(ValueError, "lost"):
            self.pool().tick(110)
        pool = self.pool()
        c.compute_control.apply(pool, self.cfg, dict(action="revoke", revision=0, operation=pool.data["operation"]))
        self.assertEqual(self.pool().tick(115)["action"], "hold")
        self.cloud.ensure.assert_called_once()
        w = pool.data["pending"]["worker"]
        self.cloud.inventory.return_value = [dict(operation=w["operation"], hostname=w["name"], id="i-one")]
        self.assertEqual(self.pool().tick(120)["action"], "joining")
        self.cloud.ensure.assert_called_once()

    def test_template_switch_fenced_by_active_workers_and_pause(self):
        from test_ecs import CONFIG
        self.anchor()
        alt = dict(CONFIG, instanceType="ecs.g8y.xlarge", maxHourlyCents=200)
        self.cfg.update(ecs=CONFIG, ecsTemplates={"large":alt}, maxMonthlyCents=200000,
            join=dict(server="https://10.0.0.1:6443", digest="a"*64, tokenFile="/a", identityFile="/b", knownHosts="/c"))
        c.validate(self.cfg)
        pool = self.pool()
        def switch(label):
            return c.compute_control.apply(pool, self.cfg, dict(action="template", template=label,
                operation=pool.data["operation"], revision=pool.data.get("revision", 0)))
        with self.assertRaises(ValueError):
            switch("large")
        pool.pause(True, 100)
        pool.data["workers"].append({})
        with self.assertRaises(ValueError):
            switch("large")
        pool.data["workers"].clear()
        with self.assertRaises(ValueError):
            switch("unknown")
        result = switch("large")
        self.assertEqual(result["nextReservation"], 148800)
        self.assertEqual(pool.cloud.cfg["instanceType"], alt["instanceType"])
        result = c.compute_control.apply(pool, self.cfg, dict(action="limits", operation=pool.data["operation"],
            revision=result["revision"], maxNodes=2, monthly=150000))
        self.assertEqual(result["nextReservation"], 148800)
        self.assertNotIn(CONFIG["profile"], json.dumps(result))
        self.assertNotIn(CONFIG["keyPairName"], json.dumps(result))
        self.assertEqual(self.pool().cloud.cfg["instanceType"], "ecs.g8y.xlarge")
        with self.assertRaises(ValueError):
            c.validate(dict(self.cfg, ecsTemplates={"large":dict(alt, currency="USD")}))

    def test_starter_is_opt_in_and_never_drains_the_pair(self):
        self.anchor()
        with self.assertRaisesRegex(ValueError, "protected pair"):
            c.validate(dict(self.cfg,starter=True))
        single = c.initial_policy("lab",self.inventory)
        self.assertNotIn("starter",single)
        self.assertEqual(single["minNodes"],1)
        self.assertEqual(c.initial_policy("lab",self.inventory,starter=True),dict(single,starter=True,minNodes=2))
        self.cfg.update(starter=True,minNodes=2)
        c.validate(self.cfg)
        core = dict(name="backup",uid="second",ip="10.0.0.2")
        self.inventory.append(dict(core,control=True,ready=True,schedulable=True))
        pool = self.pool()
        pool.pause(True,100)
        pool.call.return_value = b"ok"
        pool.bind_cores([core],110)
        pool.pause(False,120)
        self.observe.return_value = dict(signal="down")
        self.assertEqual(pool.tick(130)["action"],"hold")
        self.drain.assert_not_called()
        self.cloud.release.assert_not_called()

    def test_bind_control_members_and_reject_drift(self):
        self.anchor()
        cores = [dict(name="core-"+str(i), uid="uid-"+str(i), ip="10.0.0."+str(i)) for i in (2, 3)]
        self.inventory.append(dict(cores[0], control=True, ready=True, schedulable=True))
        pool = self.pool()
        with self.assertRaisesRegex(ValueError, "membership"):
            pool.tick(100)
        with self.assertRaisesRegex(ValueError, "pause"):
            pool.bind_cores(cores, 110)
        pool.pause(True, 120)
        with self.assertRaisesRegex(ValueError, "number of cores"):
            pool.bind_cores(cores[:1],125)
        with self.assertRaisesRegex(ValueError, "membership"):
            pool.bind_cores(cores, 130)
        self.inventory.append(dict(cores[1], control=True, ready=True, schedulable=True))
        pool.call.return_value = b"failed"
        with self.assertRaisesRegex(ValueError, "not ready"):
            pool.bind_cores(cores, 140)
        pool.call.return_value = b"ok"
        pool.bind_cores(cores, 150)
        revision = pool.data["revision"]
        pool.bind_cores(cores[::-1], 151)
        self.assertEqual(pool.data["revision"], revision)
        pool = self.pool()
        self.assertEqual(pool.data["cores"], cores)
        pool.pause(False, 155)
        self.observe.return_value = dict(signal="down")
        self.assertEqual(self.pool().tick(160)["action"], "hold")
        self.inventory[-1].update(uid="replaced")
        with self.assertRaisesRegex(ValueError, "core unavailable"):
            self.pool().tick(170)
        self.drain.assert_not_called()
        self.cloud.release.assert_not_called()

    def test_never_release_stopped_worker_promoted_to_server(self):
        self.anchor()
        self.enable()
        worker = dict(name="worker", ip="10.0.0.2", uid="worker-uid", operation="op", id="i-one")
        self.inventory.append(dict(worker, control=True, ready=False, schedulable=False))
        self.pool().start("releasing", worker, 100)
        self.cloud.inspect.return_value = dict(status="Stopped", ip=worker["ip"])
        with self.assertRaisesRegex(ValueError, "membership"):
            self.pool().tick(120)
        self.cloud.release.assert_not_called()


class ReadOnlyObserver(TestCase):
    argv = ["compute", "observe-run", "--namespace", "shop-private", "--name", "shop",
            "--kubeconfig", "/kube", "--interval", "10", "--cluster-uid", "cluster-a"]

    def test_read_only_rechecks_cluster_and_emits_three_samples(self):
        ids = iter(["cluster-a", "cluster-a", "cluster-a", "other"])
        def get(verb, *args):
            self.assertEqual(verb, "get")
            return json.dumps({"metadata": {"uid": next(ids)}})
        with mock.patch.object(c.sys, "argv", self.argv), mock.patch.object(c.sys, "stderr"), \
                mock.patch.object(c.release, "kubectl", return_value=get), \
                mock.patch.object(c.capacity, "observe", return_value=dict(signal="up")) as observe, \
                mock.patch.object(c.time, "time", side_effect=[100, 110, 120]), \
                mock.patch.object(c.time, "sleep"), mock.patch("builtins.print") as out, \
                mock.patch.object(c, "provider") as provider, mock.patch.object(c, "Pool") as pool:
            with self.assertRaises(SystemExit):
                c.main()
            rows = [json.loads(call.args[0]) for call in out.call_args_list]
            self.assertEqual([r["action"] for r in rows], ["hold", "hold", "up"])
            self.assertEqual([r["windows"] for r in rows], [1, 2, 3])
            self.assertTrue(all(r["preview"] for r in rows))
            self.assertTrue(observe.call_args.kwargs["proactive"])
            with self.assertRaisesRegex(ValueError, "only permits get"):
                observe.call_args.args[0]("patch", "deployment/shop-rest")
            pool.assert_not_called()
            provider.assert_not_called()

    def test_reject_mutation_flags_or_missing_identity(self):
        for argv in [self.argv[:-2], self.argv + ["--policy", "/x"], self.argv + ["--state", "/x"],
                     self.argv + ["--authorize-ecs", "cluster-a"], self.argv + ["--manager-socket", "/x"]]:
            with mock.patch.object(c.sys, "argv", argv), mock.patch.object(c.sys, "stderr"), \
                    mock.patch.object(c, "observe_run") as loop, self.assertRaises(SystemExit):
                c.main()
            loop.assert_not_called()

    def test_idle_elapsed_time_and_interruption(self):
        cfg = dict(proactive=True, downWindows=1)
        obs = dict(signal="down")
        history = {}
        for t in range(0, 600, 10):
            action, history = c.decision(obs, history, t, cfg)
            self.assertEqual(action, "hold")
        self.assertEqual(c.decision(obs, history, 600, cfg)[0], "down")
        self.assertEqual(c.decision(obs, history, 700, cfg)[0], "hold")
        _, interrupted = c.decision(dict(signal="hold"), history, 600, cfg)
        self.assertEqual(c.decision(obs, interrupted, 610, cfg)[0], "hold")
        self.assertEqual(c.decision(obs, {}, 0, dict(downWindows=1))[0], "down")

    def test_real_pool_uses_proactive_only_when_enabled(self):
        cfg = dict(cluster="cluster-a", minNodes=1, maxNodes=2, workers=[])
        with self.assertRaisesRegex(ValueError, "proactive"):
            c.validate(dict(cfg, proactive=1))
        for enable in [False, True]:
            if enable:
                cfg.update(proactive=True)
            c.validate(cfg)
            with mock.patch.object(c.nodes, "discover", return_value=[]), \
                    mock.patch.object(c.capacity, "observe", return_value={"signal":"hold"}) as obs:
                pool = c.Pool(None, None, cfg, "lab", "shop")
                pool.tick(100, preview=True)
                self.assertEqual(obs.call_args.kwargs["proactive"], enable)


class SchedulingDelay(TestCase):
    @mock.patch.object(c.time, "sleep")
    @mock.patch.object(c.nodes, "verify")
    def test_wait_same_node_only(self, verify, sleep):
        pending = dict(uid="u", schedulable=False, cordoned=False)
        ready = dict(pending, schedulable=True)
        verify.side_effect = [pending, pending, ready]
        self.assertEqual(c.wait_schedulable(None, "n", "10.0.0.1"), ready)
        self.assertEqual(verify.call_args_list[1:], [mock.call(None,"n","10.0.0.1","u")]*2)
        verify.side_effect = [pending, ValueError("identity mismatch")]
        with self.assertRaisesRegex(ValueError,"identity mismatch"):
            c.wait_schedulable(None,"n","10.0.0.1")
        verify.side_effect = [dict(pending, cordoned=True)]
        with self.assertRaisesRegex(ValueError,"cordoned"):
            c.wait_schedulable(None,"n","10.0.0.1")
        verify.side_effect = [pending]
        with mock.patch.object(c.time,"monotonic",side_effect=[0,60]), self.assertRaisesRegex(ValueError,"60s"):
            c.wait_schedulable(None,"n","10.0.0.1")
