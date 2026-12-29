import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import aliyun_host as host
import checkpoint


class AnchorTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name).resolve()
        self.p = dict(name="demo", origin="https://demo.test", mode="single", irrelevant="never-deliver")
        self.names = {"data-a": "db1"}
        self.ns = None
        self.calls = []
        self.state = root / "state/demo"
        (root / "demo").mkdir()
        for mock in [patch.multiple(host, CONFIG=root, STATES=self.state.parent, UNITS=root,
                                    ROOT=Path(__file__).resolve().parent, _run=self.run_command),
                     patch.object(host.release, "kubectl", return_value=self.kube)]:
            mock.start()
            self.addCleanup(mock.stop)

    def node(self, name="db1"):
        return dict(metadata=dict(name=name, uid="uid-"+name, labels={
            "kubernetes.io/os":"linux", "kubernetes.io/hostname":name}),
            spec=dict(podCIDR="10.42.0.0/24"),
            status=dict(conditions=[dict(type="Ready",status="True")],
                        addresses=[dict(type="InternalIP",address="172.25.162.239")]))

    def kube(self, action, resource, *args, body=None):
        if resource == "nodes":
            return json.dumps(dict(items=[self.node(name) for name in self.names.values()]))
        if resource == "namespace/kube-system":
            return b'{"metadata":{"uid":"cluster"}}'
        if action == "create":
            self.assertIsNone(self.ns)
            self.ns = json.loads(body)["metadata"]
            self.ns.update(uid="myuid")
        return json.dumps({"metadata": self.ns}).encode() if self.ns else b""

    def run_command(self, *cmd):
        self.calls.append(cmd)
        if cmd[0] == "systemctl" and cmd[1] == "show":
            return b"a"*32
        if cmd[0] == "journalctl":
            return b"watch\n"
        if "install" in cmd:
            with checkpoint.locked(self.state) as journal:
                journal.write(dict(operation="op", name="demo", namespace="sbi-demo", installed=True,
                                   identity=dict(cluster="cluster", namespaceUID="myuid")))

    def deploy(self):
        return host.install(self.p, self.names, "cluster")

    def test_once_and_reject_replacement(self):
        self.assertEqual(self.deploy(), "installed")
        self.assertEqual(self.deploy(), "installed")
        self.assertEqual([cmd[4] for cmd in self.calls], ["plan", "install"])
        self.ns["uid"] = "different"
        with self.assertRaises(ValueError):
            self.deploy()
        self.ns["uid"] = "myuid"
        self.p["origin"] = "https://unexpected.test"
        with self.assertRaises(ValueError):
            self.deploy()

    def test_cluster_and_namespace(self):
        with self.assertRaises(ValueError):
            host.install(self.p, self.names, "different")
        self.ns = dict(name="sbi-demo", uid="not-ours")
        with self.assertRaises(ValueError):
            self.deploy()
        self.assertFalse(self.calls)

    def test_ha_and_elastic(self):
        self.names.update({"app-a": "app", "data-b": "db2", "data-c": "db3"})
        self.p.update(mode="ha")
        self.assertNotIn("readerNodes", host._profile(self.p, self.names, "cluster"))
        self.names["read-a"] = "reader"
        self.p.update(mode="elastic")
        self.deploy()
        self.deploy()
        unit = (host.UNITS / "sbi-aliyun-ha-demo.service").read_text()
        self.assertIn("watch --state /var/lib/sbi/v3/demo", unit)
        self.assertNotIn("--management", unit)
        self.assertEqual(sum("install" in cmd for cmd in self.calls), 1)
        cfg = json.loads((host.CONFIG / "demo/v3.json").read_text())
        self.assertEqual(cfg["readerNodes"], ["reader"])
        self.assertEqual(cfg["replicaNodes"], ["db2", "db3"])

    def test_cold_start_waits_for_network_and_taints(self):
        first, second, third = self.node(), self.node(), self.node()
        first["spec"] = {"taints":[dict(key=key,effect="NoSchedule") for key in
            ("node.cloudprovider.kubernetes.io/uninitialized","node.kubernetes.io/not-ready")]}
        second["spec"] = {}
        third["spec"]["taints"] = first["spec"]["taints"][1:]
        with patch.object(host.compute_nodes.topology, "_items", side_effect=[[n] for n in (first, second, third, self.node())]), \
                patch.object(host.time, "sleep") as sleep:
            self.deploy()
        self.assertEqual(sleep.call_count, 3)
        self.assertEqual([cmd[4] for cmd in self.calls], ["plan", "install"])

    def test_fail_closed_on_timeout_cordon_or_replacement(self):
        node = self.node()
        node["spec"] = {}
        with patch.object(host.compute_nodes.topology, "_items", return_value=[node]):
            with self.assertRaises(host.DeploymentFailure):
                host._wait_nodes(self.kube, self.names, timeout=0)
        for change in ("cordon","replacement","removed"):
            other = self.node()
            if change == "cordon":
                other["spec"]["unschedulable"] = True
            else:
                other["metadata"]["uid"] = "other"
            with patch.object(host.compute_nodes.topology, "_items", side_effect=[[node], [] if change=="removed" else [other]]), \
                    patch.object(host.time, "sleep"), self.assertRaises(ValueError):
                self.deploy()
        self.assertFalse(self.calls)

    def test_safe_phase_errors(self):
        import aliyun_console
        for code, responses in [(72, []), (73, [b"plan"])]:
            failure = subprocess.CalledProcessError(1, "private", stderr=b"sensitive")
            with patch.object(host, "_run", side_effect=responses+[failure]), self.assertRaises(host.DeploymentFailure) as ctx:
                self.deploy()
            self.assertEqual(aliyun_console.public_error("apply",ctx.exception), host.FAILURES[code])

    def test_script(self):
        script = host.script(self.p, self.names, "cluster")
        self.assertNotIn("never-deliver", script)
        subprocess.run(["bash", "-n"], input=script, text=True, check=True)
        with self.assertRaises(ValueError):
            host.script(self.p, {"data-a": "$(touch foo)"}, "cluster")

    def test_database_probe_error_is_bound_to_operation(self):
        failure = subprocess.CalledProcessError(1, "private", stderr=b"sensitive")
        def kube(action, resource, *args, **kwargs):
            if resource != "pods":
                return self.kube(action, resource, *args, **kwargs)
            self.assertIn("sbi-v3-database="+"a"*32, args)
            return json.dumps({"items":[{"status":{"containerStatuses":[
                {"name":"postgres","lastState":{"terminated":{"exitCode":74}}}]}}]})
        with patch.object(host.release, "kubectl", return_value=kube), \
                patch.object(host, "_run", side_effect=[b"plan",failure]), \
                patch.object(host.checkpoint, "snapshot", return_value=dict(
                    operation="a"*32,identity=dict(namespaceUID="myuid"))), \
                self.assertRaises(host.DeploymentFailure) as ctx:
            self.deploy()
        self.assertEqual(ctx.exception.code, 74)
