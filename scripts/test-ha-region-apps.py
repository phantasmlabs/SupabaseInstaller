"""Exercise release binding and stop/retry with a Docker engine test double."""
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("apps", Path(__file__).with_name("ha-region-apps.py"))
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)


class Apps(unittest.TestCase):
    def setUp(self):
        d = tempfile.TemporaryDirectory()
        self.addCleanup(d.cleanup)
        root = Path(d.name).resolve()
        self.path = root / "services.json"
        state = root / "state"
        state.mkdir(mode=0o700)
        self.s3 = dict(endpoint="https://target.example", bucket="store", tenant="a"*32, region="eu")
        self.req = dict(direction="region", challenge="b"*32, attempt="d"*32, plan="a"*64,
                        projectId="demo", systemId="123", signingSHA256=m.digest(b"s"*40),
                        pgsodiumSHA256="c"*64, manifest="e"*64, fence="term42", origin="https://app.example",
                        catalog="f"*64, destination=m.digest(self.s3), objects=12, clone="/candidate",
                        operation="start", seal=None)
        self.db = dict(projectId="demo", systemId="123", pgsodiumSHA256="c"*64,
                       destination=m.digest(self.s3), contexts={"A": "primary"}, image="sha256:"+"3"*64,
                       prefix="restore", network="5"*25)
        self.cfg = dict(state=str(state), context="node", target="10.2.3.4:8000", plan="a"*64,
                        rebuild=self.db, s3=self.s3, databaseNetwork="recovery", edgeNetwork="edge",
                        edgeId="6"*64, release=str(self.path))
        ident = {k: self.req[k] for k in ("projectId", "systemId", "destination", "objects", "catalog",
                                        "attempt", "fence", "pgsodiumSHA256")}
        ident.update(manifestSHA256=self.req["manifest"])
        self.label = m.digest([self.db, ident])+"A"
        self.services = {}
        for name in ["gateway", "rest", "storage", "functions", "auth"]:
            env = {}
            svc = dict(image="example/"+name+"@sha256:"+"1"*64, environment=env,
                       healthcheck={"test": ["CMD", "/usr/local/bin/health"]})
            self.services[name] = svc
            if name in m.ROLES:
                key, jwt, role = m.ROLES[name]
                env[key] = ("postgresql://" + role + ":pass@restore-a:5432/postgres?sslmode=verify-full"
                            "&sslrootcert=/tls/ca&sslcert=/tls/crt&sslkey=/tls/key")
                env[jwt] = "s"*40
                svc["volumes"] = [dict(type="bind", source="/etc/supabase-recovery/"+f, target="/tls/"+f,
                                       read_only=True) for f in ["ca", "crt", "key"]]
        self.services["storage"]["environment"].update(STORAGE_BACKEND="s3", GLOBAL_S3_ENDPOINT=self.s3["endpoint"],
            GLOBAL_S3_BUCKET="store", TENANT_ID="a"*32, REGION="eu", AWS_ACCESS_KEY_ID="test",
            AWS_SECRET_ACCESS_KEY="test", AWS_EC2_METADATA_DISABLED="true")
        self.services["functions"]["environment"]["HA_EDGE_JWT_SECRET"] = "s"*40
        self.services["auth"]["environment"]["API_EXTERNAL_URL"] = self.req["origin"]
        self.save()
        self.rows = {}
        self.dbrow = "123|f|t"
        self.up = 0

    def save(self):
        self.path.write_text(json.dumps(self.services))
        self.path.chmod(0o600)
        self.cfg["releaseSHA256"] = m.digest(self.path.read_bytes())

    def engine(self, context, *args, body=None):
        self.assertNotIn("pass@", str(args))
        if args[:2] == ("network", "inspect"):
            private = args[2] == "recovery"
            return json.dumps([dict(Name=args[2], Id=self.db["network"] if private else self.cfg["edgeId"],
                                    Internal=private)])
        if args[:2] == ("container", "ls"):
            return "\n".join(self.rows)
        if args[:2] == ("container", "inspect"):
            if context == "primary":
                return json.dumps([dict(Config=dict(Labels={"io.supabase-installer.rebuild":self.label}),
                    State=dict(Running=True), Id="8"*64, Image=self.db["image"])])
            return json.dumps([self.rows[args[2]]])
        if args[0] == "exec":
            self.assertEqual(context, "primary")
            return self.dbrow
        if args[0] == "image":
            return "sha256:"+"2"*64
        if args[0] == "stop":
            self.rows[args[-1]]["State"]["Running"] = False
            return ""
        self.assertEqual(args[0], "compose")
        if not self.up:
            self.assertIn("--no-recreate", args)
        self.up += 1
        for i, (name, s) in enumerate(json.loads(body)["services"].items()):
            cid = str(i)*64
            labels = {**s["labels"], "com.docker.compose.service": name}
            ports = {"8000/tcp":[dict(HostIp="10.2.3.4", HostPort="8000")]} if name == "gateway" else {}
            networks = {k: dict(NetworkID=self.cfg["edgeId"] if k=="edge" else self.db["network"]) for k in s["networks"]}
            self.rows[cid] = dict(Id=cid, Image="sha256:"+"2"*64, HostConfig=dict(PortBindings=ports),
                NetworkSettings=dict(Networks=networks), State=dict(Running=True, Health=dict(Status="healthy")),
                Config=dict(Labels=labels, Env=[k+"="+v for k,v in s["environment"].items()]))
        return ""

    def go(self, action):
        return m.run(action, self.cfg, self.req, self.engine)

    def test_release_inspection_and_revocation(self):
        self.assertEqual(self.go("start")["phase"], "running")
        self.assertEqual(self.go("inspect")["challenge"], self.req["challenge"])
        self.assertEqual(self.up, 1)
        self.assertEqual(self.go("stop")["phase"], "stopped")
        self.assertFalse(any(r["State"]["Running"] for r in self.rows.values()))
        with self.assertRaises(ValueError):
            self.go("start")

    def test_rebind_after_election(self):
        self.db.update(autoFailover=True, contexts=dict(A="primary", B="primary"))
        ident = {k: self.req[k] for k in ("projectId", "systemId", "destination", "objects", "catalog",
                                        "attempt", "fence", "pgsodiumSHA256")}
        ident.update(manifestSHA256=self.req["manifest"])
        self.label = m.digest([self.db, ident])+"A"
        self.go("start")
        self.req.update(operation="active", primary="B", writerEpoch="42")
        self.label = self.label[:-1] + "B"
        self.go("rebind")
        self.go("inspect")
        self.assertEqual(self.up, 2)
        for row in self.rows.values():
            for line in row["Config"]["Env"]:
                if line.startswith(("PGRST_DB_URI=", "DATABASE_URL=", "GOTRUE_DB_DATABASE_URL=")):
                    self.assertIn("@restore-b:5432/", line)
        self.req.update(primary="A", writerEpoch="0")
        with self.assertRaises(ValueError):
            self.go("inspect")

    def test_fail_before_deployment_on_wrong_database(self):
        self.dbrow = "123|t|t"
        with self.assertRaises(ValueError):
            self.go("start")
        self.assertEqual(self.up, 0)

    def test_fail_on_repointed_storage_or_key(self):
        env = self.services["storage"]["environment"]
        for key in ("AUTH_JWT_SECRET", "GLOBAL_S3_ENDPOINT", "TENANT_ID", "DATABASE_URL"):
            old = env[key]
            env[key] = "changed"
            self.save()
            with self.assertRaises(ValueError):
                self.go("start")
            env[key] = old
        self.assertEqual(self.up, 0)

    def test_reject_old_term_and_missing_health(self):
        self.go("start")
        self.req["fence"] = "term43"
        with self.assertRaises(ValueError):
            self.go("inspect")
        self.req["fence"] = "term42"
        self.rows["0"*64]["State"]["Health"]["Status"] = "unhealthy"
        with self.assertRaises(ValueError):
            self.go("inspect")

    def test_reject_missing_app_tls(self):
        self.dbrow = "123|f|f"
        with self.assertRaises(ValueError):
            self.go("start")
        self.assertEqual(self.up, 1)
        self.go("stop")


if __name__ == "__main__":
    unittest.main()
