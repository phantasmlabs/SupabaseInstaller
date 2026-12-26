import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import checkpoint
import supabase_sql
from test_supabase_sql import sql_fixture
import elastic_pg
import standard_binding
import standard_install as install


class Anchor(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.state = Path(directory.name) / "shop"
        self.args = SimpleNamespace(project="shop", namespace="lab", project_origin="https://shop.test",
                                    s3_files=self.state.parent, entry_config=None)
        self.resources = {
            "namespace/kube-system": dict(uid="cluster"),
            "node/data": dict(uid="node"),
            "deployment/shop-pg": dict(uid="postgres", annotations={elastic_pg.OWNER: "a"*32}),
        }
        self.calls = 0

    def api(self, action, resource, *args, body=None):
        if action == "create":
            self.assertNotIn("namespace/lab", self.resources)
            self.resources["namespace/lab"] = dict(json.loads(body)["metadata"], uid="namespace")
            resource = "namespace/lab"
        if resource not in self.resources and "--ignore-not-found" in args:
            return b""
        return json.dumps(dict(metadata=self.resources[resource])).encode()

    def provision(self, call, args, journal):
        self.calls += 1
        self.assertTrue(args.single and args.init_supabase)
        self.assertEqual(args.authorize_cluster, "cluster")
        self.assertEqual(args.application_node, args.database_node)
        journal.write(dict(operation="a"*32, name="shop", namespace="lab", installed=True,
                           identity=dict(cluster="cluster", origin=args.project_origin, single=True,
                                         namespaceUID="namespace", db=dict(name="data", uid="node", ip="10.0.0.1"))))

    def apply(self):
        with patch.object(install.v3, "install", self.provision):
            return install.install_project(self.api, self.args, "data", self.state)

    def test_initial_install_and_enrollment_rerun_preserve_ha(self):
        self.apply()
        with checkpoint.locked(self.state) as journal:
            journal.write(dict(journal.read(), evolution={"phase": "complete"}, pairedController={"uid": "peer"}))
        source = (self.state / "checkpoint.json").read_bytes()
        self.args.entry_config = self.state.parent / "entry"
        with patch.object(standard_binding, "install") as bind:
            record = self.apply()
            bind.assert_called_once_with(self.args.entry_config, record)
        self.assertEqual(source, (self.state / "checkpoint.json").read_bytes())
        self.assertEqual(self.calls, 1)
        env, argv = install.join_settings(record, Path("/opt/offline"), "b"*64, 543)
        self.assertEqual(env["SBI_JOIN_NAMESPACE_UID"], "namespace")
        self.assertEqual(argv[argv.index("--server")+1], "10.0.0.1")
        self.assertNotIn("AWS_SECRET_ACCESS_KEY", env)

    def test_failure_after_namespace_is_recoverable(self):
        with patch.object(install.v3, "install", side_effect=RuntimeError("stopped")), self.assertRaises(RuntimeError):
            install.install_project(self.api, self.args, "data", self.state)
        self.assertEqual(self.apply()["operation"], "a"*32)

    def test_never_adopt_or_recreate_namespace(self):
        self.resources["namespace/lab"] = dict(name="lab", uid="other")
        with self.assertRaisesRegex(ValueError, "unmanaged"):
            self.apply()
        del self.resources["namespace/lab"]
        self.apply()
        self.resources["namespace/lab"]["uid"] = "new"
        with self.assertRaisesRegex(ValueError, "foreign"):
            self.apply()
        del self.resources["namespace/lab"]
        with self.assertRaisesRegex(ValueError, "lost"):
            self.apply()
        self.assertEqual(self.calls, 1)

    def test_refuses_database_replacement_and_namespace_escape(self):
        self.apply()
        self.resources["deployment/shop-pg"]["annotations"].clear()
        with self.assertRaisesRegex(ValueError, "database ownership"):
            self.apply()
        for value in ("kube-system", "default", "../demo", "invalid\n"):
            self.args.namespace = value
            with self.assertRaisesRegex(ValueError, "namespace"):
                self.apply()

    def test_standard_images_and_runtime_import(self):
        images = install.required_images(dict(entryVIP=True, cachePublicTable="products"))
        self.assertTrue({"sbi/standard-vip:v1", "sbi/standard-cache:v1", elastic_pg.IMAGE} <= images)
        self.assertEqual(install.required_images(dict(entryHaVip=True), "witness"),
                         {"haproxy:3.0", "redis:7.4-alpine", "sbi/standard-havip:v1"})
        with patch.object(install.subprocess, "check_output", return_value="docker.io/library/haproxy:3.0\n"):
            install.wait_images({"haproxy:3.0"}, 0)
            with self.assertRaisesRegex(ValueError, "image import"):
                install.wait_images(images, 0)

    def test_incomplete_image_archive_and_missing_sql_fail_before_bootstrap(self):
        self.args.bundle = self.state
        with patch.object(install.bundle, "manifest", return_value={"files": {"workloads.tar": "digest"}}), \
                patch.object(install.bundle, "check_workloads", return_value=set()) as images:
            with self.assertRaisesRegex(ValueError, "missing standard images"):
                install.preflight(self.args)
            import v3_metrics
            images.return_value = install.required_images({}) | {v3_metrics.PROMETHEUS}
            with patch.object(supabase_sql, "DIRECTORY", self.state), self.assertRaisesRegex(ValueError, "initialization"):
                install.preflight(self.args)

    def test_installer_archive_runs_without_repository_or_operator_files(self):
        import subprocess
        import sys
        import tarfile
        from standard_airgap import installer
        target = self.state.parent / "installer.tar.gz"
        with sql_fixture(self.state.parent):
            installer.package(target)
        with tarfile.open(target) as archive:
            names = {Path(name).name for name in archive.getnames()}
            self.assertTrue({"v3.py","sbi-v3-backup@.service","v3_manager_backup.py","v3_recovery.py",
                             "v3_joint_drill.py","sbi-drill@.service","sbi-drill@.timer","v3_control.py","sbi-control@.service","sbi-control@.timer","v3_backup.py","v3_archive.py","v3_restore.py","project_worker.py","core_pg.py",
                             "starter_evolve.py","compute_nodes.py","v3_joint.py","v3_joint_assets.py",
                             "v3_docker_runtime.py","v3_docker_drill.py","v3_docker_channel.py",
                             "aliyun_permissions.py","standard_credentials.py","runtime_catalog.py","releases.json",
                             "v3_manager_backup@.service","v3_joint_cut.py","v3_manager_joint.py","v3_joint_objects.py","storage_export.py","v3_joint_storage.cjs"}.issubset(names))
            self.assertNotIn("v3_joint_fixture.cjs",names)
            self.assertNotIn("v3_isolation_probe.py",names)
            self.assertFalse(any("smoke" in name or name.startswith("manager_recovery_") for name in names))
            for item in archive:
                self.assertTrue(item.isfile() and not Path(item.name).is_absolute()
                                and ".." not in Path(item.name).parts)
                self.assertNotIn("test_", Path(item.name).name)
                path = self.state.parent / item.name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(archive.extractfile(item).read())
        for name in ("standard_install", "standard_deploy", "project_servers", "v3_isolation", "demand_adapter"):
            subprocess.run([sys.executable, "-IB", f"scripts/k3s/{name}.py", "--help"],
                           cwd=self.state.parent, stdout=subprocess.DEVNULL, check=True)
        subprocess.run([sys.executable, "-IB", "-c",
                        "import sys;sys.path.insert(0,'scripts/k3s');import project_node_guard,"
                        "standard_binding,business_signals,project_health,project_starter,elastic_pg,v3_manager_settings,"
                        "v3_joint_drill,v3_docker_drill,v3_control,v3_manager_joint,v3_joint_cut,v3_joint,v3_recovery,v3_backup,v3_archive,v3_restore,starter_evolve,project_worker,v3_manager_backup,v3_auth_keys,v3_rotation;"
                        "assert len(elastic_pg.supabase_sql.read()) == 8"],
                       cwd=self.state.parent, check=True)

    def test_project_service_binding_and_foreign_environment(self):
        from contextlib import ExitStack
        from unittest.mock import Mock
        record = self.apply()
        config = self.state.parent / "manager"
        system = self.state.parent / "units"
        system.mkdir()
        sock = self.state.parent / "join.sock"
        with ExitStack() as stack:
            stack.enter_context(patch.object(Path, "is_socket", return_value=True))
            for module, field, value in (
                (install, "SYSTEM", system), (install, "CONFIG", config), (install.standard_deploy, "SOCKET", sock),
                (install, "private_directory", lambda p: p.mkdir(exist_ok=True)),
                (install.grp, "getgrnam", lambda g: SimpleNamespace(gr_gid=2345)),
                (install.subprocess, "run", Mock()),
                (install.runpy, "run_path", lambda _: {"install": Mock()}),
                (install.standard_deploy, "rpc", lambda *a: {"starter": dict(phase="single", available=True)}),
            ):
                stack.enter_context(patch.object(module, field, value))
            install.services(record, Path("/opt/offline"), "b"*64)
            self.assertIn("TemporaryFileSystem=/etc/sbi:ro", (system / "sbi-project-guard@.service").read_text())
            self.assertIn("User=sbi-project-join", (system / "sbi-project-servers.service").read_text())
            self.assertNotIn("kubeconfig", (system / "sbi-project-servers.service").read_text())
            self.assertEqual(install.services(record, Path("/opt/offline"), "b"*64), str(sock))
            with self.assertRaisesRegex(ValueError, "different project"):
                install.services(record, Path("/opt/other"), "b"*64)
