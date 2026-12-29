import json
import threading
import unittest
from unittest.mock import patch

import aliyun_console as bridge
import test_aliyun_auto as flow

REGION = flow.fixtures.REGION
PLAN = dict(action="plan", name="shop", region=REGION, mode="single", instanceType=flow.fixtures.TYPE,
            diskGiB=100, maxWorkers=0, budgetCents=900, origin="https://shop.test")


class ConsoleTest(unittest.TestCase):
    def setUp(self):
        f = self.flow = flow.Flow()
        f.setUp()
        self.addCleanup(f.doCleanups)
        self.console = self.open()

    def open(self, digest="a"*64):
        return bridge.Console(self.flow.root, self.flow.root/"offline", digest, "test", self.cli)

    def cli(self, argv):
        if argv[2] == "DescribeInstances" and "--InstanceIds" not in argv:
            return dict(RequestId="req", TotalCount=1, Instances=dict(Instance=[self.flow.inv.anchor]))
        return self.flow.run_cli(argv)

    def request(self, **req):
        result = self.console.handle(req)
        self.assertTrue(result.get("busy"), result)
        self.console.thread.join(5)
        state = self.console.handle(dict(action="status"))
        self.assertFalse(state["busy"])
        self.assertNotIn("hidden", json.dumps(state))
        return state

    def connect(self):
        state = self.request(action="connect", region=REGION)
        self.assertTrue(state["connected"], state)
        self.assertEqual(state["hosts"][0]["id"], "i-host")

    def test_manager_blocks_purchase_and_old_approval(self):
        self.connect()
        self.assertTrue(bridge.manager_request(self.console,PLAN)["blocked"])
        old = self.request(**PLAN)["projects"][0]
        self.assertTrue(bridge.manager_request(self.console,dict(action="apply",name="shop",approval=old["approval"]))["blocked"])

    def test_preview_approval_resume_and_ops(self):
        self.connect()
        result = self.request(**PLAN)
        self.assertNotIn("error", result)
        project = result["projects"][0]
        self.assertNotIn("publicKey", project)
        self.assertEqual(project["fixedCents"], 115)
        self.assertTrue(all(c[2].startswith(("Get","Describe","Validate")) for c in self.flow.calls))
        req = dict(action="apply", name="shop", approval=project["approval"])
        self.assertTrue(self.open("b"*64).handle(req)["blocked"])
        self.console = self.open()
        with patch("aliyun_ops.operate", return_value={"healthy": True}), patch.object(flow.boot,"package"), patch.object(flow.boot,"probe"), \
                patch.object(flow.boot,"install",return_value=("cluster","ssh-rsa AAAA")):
            state = self.request(**req)
        self.assertEqual(state["projects"][0]["stage"], "installed", state)
        self.assertTrue(state["projects"][0]["health"]["healthy"])
        self.assertTrue(self.console.handle(req)["blocked"])
        with patch("aliyun_ops.operate",return_value={"healthy":True}) as operate:
            self.request(action="inspect", name="shop")
            self.request(**dict(req, action="restart"))
            self.assertEqual(operate.call_count, 2)
        self.assertEqual(self.request(action="disconnect")["projects"], [])
        self.assertTrue(self.console.handle(req)["blocked"])

    def test_adopt_existing_and_account_change(self):
        self.connect()
        result = self.request(**dict(PLAN, existing="i-host", budgetCents=0))
        self.assertNotIn("error", result)
        project = result["projects"][0]
        self.assertEqual(project["nodes"], [])
        self.assertEqual(project["peakCents"], 0)
        self.flow.inv.account = "1234567890321"
        state = self.request(action="apply", name="shop", approval=project["approval"])
        self.assertIn("Account changed", state["error"])
        self.assertFalse(self.flow.stacks)

    def test_previous_cli_deployment_registered_in_place(self):
        self.flow.apply(self.flow.plan("--existing", "i-host", "--max-workers", "0"))
        self.console = bridge.Console(self.flow.root/"new", self.flow.root/"offline", "a"*64, "test",
                                      self.cli, ledgers=[self.flow.root])
        state = self.request(action="connect", region=REGION)
        self.assertEqual(state["projects"][0]["stage"], "installed")
        self.assertEqual(state["hosts"], [])
        with patch("aliyun_ops.operate", return_value={"healthy": True}) as remote:
            self.request(action="inspect", name="shop")
            self.assertEqual(remote.call_args.args[0], self.flow.root)
        self.assertIn("error", self.request(**PLAN))

    def test_inventory_only(self):
        self.console = bridge.Console(self.flow.root, None, None, "test", self.cli, inventory_region=REGION)
        self.connect()
        self.assertTrue(self.console.status()["inventoryOnly"])
        for cmd in (PLAN, dict(action="connect",region="cn-beijing"), dict(action="inspect", name="shop"),
                    dict(action="apply",name="shop",approval="a"*64),dict(action="restart",name="shop",approval="a"*64)):
            self.assertTrue(self.console.handle(cmd)["blocked"])
        with self.assertRaises(ValueError):
            self.console.run(["aliyun","ros","CreateStack"])
        self.assertFalse(self.flow.stacks)

    def test_busy_and_safe_errors(self):
        wait = threading.Event()
        def fail(*args):
            wait.wait(3)
            raise ValueError("hidden")
        with patch.object(self.console, "identity", fail):
            req = dict(action="connect", region=REGION)
            self.assertTrue(self.console.handle(req)["busy"])
            self.assertTrue(self.console.handle(req)["blocked"])
            wait.set()
            self.console.thread.join(5)
        self.assertNotIn("hidden", self.console.status()["error"])
        for cmd in (dict(PLAN, token="hidden"), dict(PLAN, maxWorkers=True), dict(PLAN, name="../x")):
            with self.assertRaises(ValueError):
                self.console.handle(cmd)
        bridge.auto.save(self.console.job, {"busy": True})
        self.assertIn("interrupted", self.open().status()["error"])


def smoke(manager):
    """Opt-in integration check with the compiled Manager, isolated DB and simulated cloud."""
    import argparse
    import http.cookiejar
    import secrets
    import socket
    import tempfile
    import time
    import urllib.request
    from pathlib import Path
    with tempfile.TemporaryDirectory() as tmp, socket.socket() as sock:
        root = Path(tmp).resolve()
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
        sock.close()
        addr = "http://127.0.0.1:" + str(port)
        args = argparse.Namespace(state=root, socket=root/"bridge.sock", manager=Path(manager), web=None, port=port)
        fixture = ConsoleTest()
        fixture.setUp()
        headers = {"Origin":addr, "Content-Type":"application/json"}
        client = urllib.request.build_opener(urllib.request.ProxyHandler({}),
                                            urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))

        def api(path="host/aliyun", body=None):
            data = None if body is None else json.dumps(body).encode()
            with client.open(urllib.request.Request(addr+"/api/"+path, data=data, headers=headers), timeout=5) as res:
                return json.load(res)

        try:
            with bridge.socketserver.UnixStreamServer(str(args.socket), bridge.Handler) as server, \
                    bridge.local_manager(args) as child:
                server.console = fixture.console
                worker = threading.Thread(target=server.serve_forever, daemon=True)
                worker.start()
                try:
                    for _ in range(100):
                        try:
                            api("setup/status")
                            break
                        except urllib.error.URLError:
                            assert child.poll() is None
                            time.sleep(.05)
                    auth = dict(username="admin", password=secrets.token_urlsafe(28))
                    api("setup", auth)
                    headers["X-CSRF-Token"] = api("session", auth)["csrfToken"]
                    assert api("session")["aliyun"]
                    headers["X-CSRF-Token"] = api("session")["csrfToken"]
                    for command in (dict(action="connect", region=REGION), PLAN, dict(PLAN, name="adopt", existing="i-host")):
                        api(body=command)
                        fixture.console.thread.join(5)
                        state = api()
                        assert not state.get("error") and not state["busy"], state
                    assert [p["fixedCents"] for p in state["projects"]] == [0,115]
                finally:
                    server.shutdown()
                    worker.join()
        finally:
            fixture.doCleanups()
