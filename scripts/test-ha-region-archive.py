"""Actual signed files and WAL headers, Linux and PostgreSQL stand-ins."""
import hashlib
import importlib.util
import json
from pathlib import Path
import struct
import subprocess
import tempfile
import unittest


def module(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + ".py"))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


m = module("ha-region-archive")


def segment(tli, n, sysid=123):
    return struct.pack("<HHIQ8xQII", 0xD116, 2, tli, n*m.SEG, sysid, m.SEG, 8192).ljust(m.SEG, b"\0")


def filename(tli, n):
    return f"{tli:08X}{n//256:08X}{n%256:08X}"


class Archive(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = root = Path(tmp.name).resolve()
        key = root/"key"
        key.write_text("a"*64)
        key.chmod(0o600)
        directory = root/"repo"
        directory.mkdir(mode=0o700)
        self.cfg = dict(projectId="project", systemId="123", binding="e"*64,
                        prefix="restore", image="sha256:"+"f"*64, contexts=dict(A="A", B="B", C="C"),
                        repository=str(directory), key=str(key))
        self.repo = m.Archive(self.cfg)
        self.repo.store(".repository", self.repo.domain)
        self.spools = dict(A={}, B={}, C={})
        self.lost = False
        self.primary = "A"
        self.offline = None

    def docker(self, ctx, *cmd):
        if ctx == self.offline:
            raise TimeoutError()
        files = self.spools[ctx]
        if cmd[:2] == ("container", "inspect"):
            return json.dumps([dict(Id=ctx.lower()*64, Name="/restore-"+ctx.lower(),
                Image=self.cfg["image"], Config=dict(Labels={m.LABEL:self.cfg["binding"]+ctx}),
                State=dict(Running=True))]).encode()
        self.assertEqual(cmd[:4], ("exec", "--user", "postgres", ctx.lower()*64))
        if cmd[4] == "psql":
            return b"123|always|" + (b"f" if ctx == self.primary else b"t") + b'|/rebuild/archive-commit "%p" "%f"|t'
        if cmd[4] == "ls":
            return "\n".join(files).encode()
        if cmd[7] == "read":
            return files[Path(cmd[8]).name]
        self.assertEqual(cmd[7], "ack")
        if self.lost:
            raise TimeoutError()
        body = files[Path(cmd[8]).name]
        self.assertEqual(hashlib.sha256(body).hexdigest(), cmd[9])
        del files[Path(cmd[8]).name]

    def test_collection_resumes_and_follows_role(self):
        key = filename(1, 0)
        self.spools["A"][key] = segment(1, 0)
        self.lost = True
        self.assertEqual(m.collect(self.repo, self.docker)["phase"], "degraded")
        self.assertIn(key, self.spools["A"])
        self.lost = False
        self.assertEqual(m.collect(self.repo, self.docker)["phase"], "collected")
        self.assertFalse(self.spools["A"])
        self.offline = "A"
        self.primary = "B"
        self.spools["B"]["00000002.history"] = b"1\t0/1000000\tend\n"
        self.spools["B"][filename(2, 1)] = segment(2, 1)
        result = m.collect(self.repo, self.docker)
        self.assertEqual(result["phase"], "degraded")
        self.assertTrue(result["seats"]["B"]["primary"])
        self.assertFalse(self.spools["B"])
        self.assertEqual(self.repo.load(filename(2, 1)), segment(2, 1))

    def test_no_ack_on_foreign_or_divergent_wal(self):
        key = filename(1, 0)
        self.spools["A"][key] = segment(1, 0, 456)
        m.collect(self.repo, self.docker)
        self.assertIn(key, self.spools["A"])
        self.assertFalse((self.repo.root/key).exists())
        self.repo.store(key, segment(1, 0))
        self.spools["A"][key] = segment(1, 0)[:-1]+b"x"
        m.collect(self.repo, self.docker)
        self.assertIn(key, self.spools["A"])
        self.assertEqual(self.repo.load(key), segment(1, 0))

    def test_detect_tamper_and_attempt_change(self):
        self.repo.store("00000002.history", b"1 0/1000000 promotion\n")
        with self.assertRaises(ValueError):
            m.Archive(dict(self.cfg, binding="0"*64)).load(".repository")
        (self.repo.root/"00000002.history").write_bytes(b"1 0/1000000 changed")
        with self.assertRaises(ValueError):
            self.repo.load("00000002.history")

    def test_replay_across_promotion(self):
        base = self.root/"base"
        pgdata = base/"pgdata"
        base.mkdir(mode=0o700)
        pgdata.mkdir(mode=0o700)
        raw = json.dumps({"WAL-Ranges":[{"Timeline":1, "End-LSN":"0/1000000"}]}).encode()
        sha = hashlib.sha256(raw).hexdigest()
        (pgdata/"backup_manifest").write_bytes(raw)
        (pgdata/"backup_manifest").chmod(0o600)
        (base/"backup.json").write_text(json.dumps(dict(phase="database-backup", pgMajor=17,
            manifestSHA256=sha, systemId="123", projectId="project")))
        (base/"backup.json").chmod(0o600)
        self.repo.store("00000002.history", b"1 0/2010000 promotion\n")
        self.repo.store(filename(1, 1), segment(1, 1))
        self.repo.store(filename(1, 2)+".partial", segment(1, 2))
        with self.assertRaises(FileNotFoundError):
            m.verify(self.repo, base, sha, 2, "0/2020000")
        self.repo.store(filename(2, 2), segment(1, 2))
        def replay(cfg, data, wal, timeline, target, pin):
            self.assertEqual({f.name for f in wal.iterdir()},
                             {"00000002.history", filename(1, 1), filename(2, 2)})
            return "123|t|paused|0/2020008|2"
        result = m.verify(self.repo, base, sha, 2, "0/2020000", replay)
        self.assertEqual(result["phase"], "replay-verified")
        for bad in ["123|t|paused|0/1020000|2", "123|f|paused|0/2020008|2", "123|t|paused|0/2020008|1"]:
            with self.assertRaises(ValueError):
                m.verify(self.repo, base, sha, 2, "0/2020000", lambda *_: bad)
        with self.assertRaises(ValueError):
            m.verify(self.repo, base, sha, 2, "0/2000000", replay)

    def test_rebuild_explicit_spool_flag_on_all_three_members(self):
        rig = module("test-ha-rebuild").Rebuild()
        self.addCleanup(rig.doCleanups)
        rig.setUp()
        rig.cfg["archive"] = True
        rig.a.config.write_text(json.dumps(rig.cfg))
        created = []
        def engine(ctx, *cmd, **kwargs):
            if cmd[0] == "run":
                self.assertEqual(cmd[cmd.index("rebuild")+5], "on")
                created.append(ctx)
            return rig.engine(ctx, *cmd, **kwargs)
        module("ha-rebuild").execute(rig.a, engine, wait=0)
        self.assertEqual(created, list("ABC"))

    def test_shell_and_rebuild(self):
        boot = module("ha-rebuild").BOOT
        self.assertIn("archive_mode=always", boot)
        for code in (boot, m.REPLAY):
            subprocess.run(["bash", "-n"], check=True, input=code.encode())
        spool = self.root/"spool"
        spool.mkdir()
        code = boot.split("<<'ARCHIVE'\n")[1].split("\nARCHIVE")[0].replace("/rebuild/wal-out", str(spool))
        code = code.replace('sync -f "$tmp" || sync','true').replace('sync -f '+str(spool)+' || sync','true')
        src = self.root/"source"
        src.write_bytes(b"part")
        args = ["bash", "-c", code, "archive", str(src), filename(1, 1)]
        subprocess.run(args, check=True)
        src.write_bytes(b"conflict")
        self.assertNotEqual(subprocess.run(args, stderr=subprocess.DEVNULL).returncode, 0)
        self.assertEqual((spool/filename(1, 1)).read_bytes(), b"part")


if __name__ == "__main__":
    unittest.main()
