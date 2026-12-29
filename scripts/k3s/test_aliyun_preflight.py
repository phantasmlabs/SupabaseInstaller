import base64
from pathlib import Path
import shutil
import sys
import tempfile
import subprocess
import unittest
from unittest.mock import patch, Mock

import aliyun_boot
import aliyun_preflight as checks
import supabase_sql
from test_supabase_sql import sql_fixture


class Adoption(unittest.TestCase):
    def test_sql_payload(self):
        with tempfile.TemporaryDirectory() as tmp, sql_fixture(Path(tmp)):
            paths = set(aliyun_boot.sources())
            self.assertTrue(set(supabase_sql.sources()) <= paths)
            self.assertTrue(all(p.is_file() and not p.is_symlink() for p in paths))

    def test_isolated_ess_payload_imports(self):
        # Import only from the deployed payload, not the surrounding checkout.
        with tempfile.TemporaryDirectory() as root:
            for source in aliyun_boot.sources():
                if source.suffix == ".py":
                    shutil.copyfile(source, Path(root)/source.name)
            subprocess.run([sys.executable, "-IB", "-c",
                            "import sys;sys.path.insert(0,sys.argv[1]);"
                            "import compute,compute_control,ess_budget,project_ess_cloud,v3_joint,v3_dispatcher,v3_function_logs", root],
                           cwd=root, check=True, timeout=15)

    def test_probe_contains_checks(self):
        client = Mock()
        client.execute.return_value = "testserver"
        aliyun_boot.probe(client, "i-12345", "testserver", fresh=True)
        script = client.execute.call_args.args[1]
        self.assertIn("inspect_host()", script)
        self.assertLess(len(base64.b64encode(script.encode())), 24 * 1024)

    @patch.object(checks.shutil, "which", return_value="/usr/bin/docker")
    def test_live_docker(self, _):
        def run(*args):
            if args[0] == "ip":
                return '[{"dst":"default"},{"dst":"172.25.0.0/16"}]'
            if args[0] == "ss":
                return "tcp LISTEN 0 4096 [::]:443 [::]:*"
            self.assertEqual(args[1], "--host=unix:///var/run/docker.sock")
            self.assertNotIn("Env", str(args))
            if args[2:4] == ("network", "inspect"):
                return '[{"Subnet":"172.17.0.0/16"}]'
            if args[2] == "inspect":
                return 'false "bridge"\n{"4873/tcp":[{"HostPort":"4873"}]}\n"/srv/verdaccio"'
            return "abc"
        checks.inspect_host(run)
        for reply in ("udp UNCONN 0 0 *:8472 *:*", "tcp LISTEN 0 8 [::]:6443 *:*"):
            with self.assertRaisesRegex(ValueError, "port conflict"):
                checks.inspect_host(lambda *a: reply if a[0] == "ss" else run(*a))
        with self.assertRaises(subprocess.TimeoutExpired):
            checks.inspect_host(Mock(side_effect=subprocess.TimeoutExpired("ip", 20)))

    def test_conflicts(self):
        for cidr in ("10.42.1.0/24", "10.43.0.2", "10.0.0.0/8"):
            with self.assertRaisesRegex(ValueError, "CIDR"):
                checks.check_network(cidr)
        base = dict(privileged=False, network="bridge", sources=[], ports={})
        for changed in (dict(privileged=True), dict(network="host"), dict(sources=["/opt"]),
                        dict(sources=["/var/lib/sbi/data"]),
                        dict(ports={"80/tcp": [{"HostPort": "30443"}]})):
            with self.subTest(changed=changed), self.assertRaises(ValueError):
                checks.check_container({**base, **changed})
