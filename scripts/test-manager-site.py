"""Exercise OCF transitions without contacting Docker or a cluster."""
import json
import os
from pathlib import Path
import runpy
import tempfile
import unittest
from unittest.mock import patch
import xml.etree.ElementTree as ET

agent = runpy.run_path(str(Path(__file__).resolve().parents[1] / "deploy/ocf/manager"))
action = agent["action"]
UUID = "12345678-1234-1234-1234-123456789abc"


class Site(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        data = Path(tmp.name)
        (data / "manager.db").write_bytes(b"fixture")
        self.db = data / "manager.db"
        self.ids = []
        self.up = 0
        self.host = "10.1.1.1"
        self.mount = UUID + " ext4 rw,relatime"
        self.xml = ('<pacemaker-result><summary><current_dc present="true" with_quorum="true"/>'
                    '<cluster_options stonith-enabled="true" no-quorum-policy="stop"/>'
                    '</summary></pacemaker-result>')
        for ctx in (patch.dict(action.__globals__, DATA=data, run=self.run_cmd, compose=self.compose),
                    patch.dict(os.environ, OCF_RESKEY_fs_uuid=UUID, OCF_RESOURCE_INSTANCE="fixture")):
            ctx.start()
            self.addCleanup(ctx.stop)

    def run_cmd(self, *args):
        if args[0] == "findmnt":
            return self.mount
        if args[0] == "crm_mon":
            return self.xml
        self.assertEqual(args[:2], ("docker", "inspect"))
        return "\n".join(json.dumps({"Status":"running","Health":{"Status":"healthy"}}) for _ in self.ids)

    def compose(self, op, *args, **kwargs):
        if op == "config":
            services = {k:{"restart":"no"} for k in agent["SERVICES"]}
            services["manager"]["ports"] = [{"host_ip":self.host,"target":8443,"published":"8443"}]
            return json.dumps({"services":services})
        if op == "ps":
            return "\n".join(self.ids)
        if op == "up":
            self.up += 1
            self.ids = ["1","2","3"]
        else:
            self.assertEqual(op, "stop")  # simulate a failed stop

    def test_lifecycle(self):
        ET.fromstring(agent["META"])
        self.assertEqual(action("validate-all"), 0)
        self.assertEqual(action("monitor"), 7)
        self.assertEqual(action("start"), 0)
        self.assertEqual(action("start"), 0)
        self.assertEqual(self.up, 1)
        self.assertEqual(action("stop"), 1)
        self.ids.pop()
        self.assertEqual(action("start"), 1)
        self.assertEqual(self.up, 1)

    def test_cluster(self):
        xml = self.xml
        for key in ("present", "with_quorum", "stonith-enabled", "stop"):
            self.xml = xml.replace(key, "missing")
            self.assertEqual(action("start"), 1)
        self.assertEqual(self.up, 0)

    def test_mount(self):
        good = self.mount
        for mount in ("", UUID+" nfs rw", UUID+" xfs ro", "wrong ext4 rw"):
            self.mount = mount
            self.assertEqual(action("start"), 1)
        self.mount = good
        self.db.unlink()
        self.assertEqual(action("start"), 1)
        self.assertEqual(self.up, 0)

    def test_binding(self):
        self.host = "0.0.0.0"
        self.assertEqual(action("validate-all"), 6)
        self.assertEqual(action("start"), 1)
        self.assertEqual(self.up, 0)


if __name__ == "__main__":
    unittest.main()
