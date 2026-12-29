import gzip
import io
import json
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import unittest

import worker_space as w


def mounts(available, separate=None):
    rows = {p:[0, available] for p in w.PATHS}
    if separate is not None:
        rows[w.OPT] = [1, separate]
    return lambda _:json.dumps(rows)


class WorkerSpace(unittest.TestCase):
    measurement = dict(phases={"transfer":{w.OPT:1200*w.MiB},
                               "import":{w.OPT:600*w.MiB, w.DATA:900*w.MiB}})

    def test_combines_by_device_before_taking_max(self):
        summary = w.probe(mounts(2012*w.MiB), self.measurement)
        row, = summary["filesystems"]
        self.assertEqual(row["requiredBytes"], 2012*w.MiB)
        self.assertEqual(summary["peakBytes"], 1500*w.MiB)
        self.assertTrue(summary["warning"])
        self.assertFalse(w.probe(mounts(5*w.GiB), self.measurement)["warning"])
        with self.assertRaisesRegex(w.SpaceError, "2012 MiB free for import"):
            w.probe(mounts(2012*w.MiB-1), self.measurement)

    def test_separate_filesystems(self):
        summary = w.probe(mounts(1500*w.MiB, 1300*w.MiB),self.measurement)
        self.assertEqual([g["phase"] for g in summary["filesystems"]], ["transfer","import"])
        with self.assertRaisesRegex(w.SpaceError, "/opt needs 1264 MiB"):
            w.probe(mounts(20*w.GiB,1200*w.MiB), self.measurement)
        with self.assertRaisesRegex(w.SpaceError, "import"):
            w.probe(mounts(w.GiB,100*w.GiB), self.measurement)

    def test_fail_closed(self):
        for raw in ("not json","{}", '{"x":[0,0]}', json.dumps({k:[0,True] for k in w.PATHS})):
            with self.assertRaises(w.SpaceError):
                w.probe(lambda _:raw,self.measurement)

    @unittest.skipUnless(shutil.which("zstd"),"zstd CLI required to generate test archive")
    def test_layers_and_staging(self):
        def compress(data):
            return subprocess.check_output(["zstd", "-q","-c"],input=data)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            raw = b"A" * (2*w.MiB)
            archive = io.BytesIO()
            blobs = [b"small",gzip.compress(raw), compress(raw), raw]
            with tarfile.open(fileobj=archive,mode="w:") as tar:
                for i,blob in enumerate(blobs):
                    entry = tarfile.TarInfo(str(i))
                    entry.size = len(blob)
                    tar.addfile(entry,io.BytesIO(blob))
            core = root/"k3s-airgap-images-amd64.tar.zst"
            core.write_bytes(compress(archive.getvalue()))
            (root/"workloads.tar").write_bytes(archive.getvalue())
            (root/"manifest.json").write_text('{"arch":"amd64"}')
            (root/"install.sh").write_text("install")
            (root/"k3s").write_text("binary")
            info = w.measure(root,4*w.MiB)
            self.assertEqual(info["contentBytes"],2*sum(map(len,blobs)))
            self.assertEqual(info["expandedBytes"],2*(5+len(raw)*3))
            self.assertEqual(info["phases"]["transfer"][w.OPT],8*w.MiB)
            self.assertEqual(w.check(mounts(3*w.GiB),root,4*w.MiB)["warning"],"")
            (root/"workloads.tar").unlink()
            self.assertEqual(w.measure(root)["contentBytes"],sum(map(len,blobs)))
            db = w.measure(root,database_bytes=w.GiB)
            self.assertEqual(db["phases"]["import"]["/var/lib/sbi/elastic-pg"],4*w.GiB)
            def small_db(script):
                self.assertIn("/var/lib/sbi/elastic-pg",script)
                rows=json.loads(mounts(10*w.GiB)(script))
                rows["/var/lib/sbi/elastic-pg"]=[1,w.GiB]
                return json.dumps(rows)
            with self.assertRaisesRegex(w.SpaceError,"elastic-pg"):
                w.probe(small_db,db)
            core.write_bytes(core.read_bytes()[:-2])
            with self.assertRaises(w.SpaceError):
                w.measure(root)
