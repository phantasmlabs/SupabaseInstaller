import contextlib
from datetime import datetime, timezone
import importlib.util
import io
from pathlib import Path
import tempfile
import unittest


spec = importlib.util.spec_from_file_location("history", Path(__file__).with_name("ha-object-history.py"))
h = importlib.util.module_from_spec(spec)
spec.loader.exec_module(h)


class Versioned:
    def __init__(self, bucket):
        self.bucket = bucket
        self.prefix = "a"*32 + "/"
        self.client = self
        self.rows = []
        self.versioning = "Enabled"
        self.drift = False

    def get_bucket_versioning(self, **kwargs):
        return {"Status": self.versioning}

    def get_paginator(self, name):
        assert name == "list_object_versions"
        return self

    def paginate(self, Bucket, Prefix):
        latest = set()
        for row in reversed(self.rows):
            key = row["Key"]
            kind = "DeleteMarkers" if row["data"] is None else "Versions"
            yield {kind: [dict(row, IsLatest=key not in latest)]}
            latest.add(key)

    def put_object(self, Key, Body, **kwargs):
        vid = self.bucket + str(len(self.rows))
        self.rows.append(dict(Key=Key, data=Body, VersionId=vid,
                              LastModified=datetime.fromtimestamp(len(self.rows), tz=timezone.utc)))
        return dict(VersionId=vid)

    def delete_object(self, Key, **kwargs):
        return dict(self.put_object(Key, None), DeleteMarker=True)

    def get_object(self, Key, VersionId, **kwargs):
        row, = [r for r in self.rows if r["Key"] == Key and r["VersionId"] == VersionId]
        data = row["data"]
        if self.drift:
            self.drift = False
            self.delete_object(Key)
        return dict(Body=io.BytesIO(data), ContentLength=len(data), ContentType="text/plain", VersionId=VersionId)


class History(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.path = self.root/"archive"
        self.secret = b"private"*5
        self.source = Versioned("source")
        self.target = Versioned("target")
        self.cfg = dict(projectId="p", systemId="123", source=dict(tenant="a"*32, bucket="source", service="s"))
        self.dest = dict(projectId="p", systemId="123", target=dict(tenant="a"*32, bucket="target", service="t"))
        self.key = self.source.prefix + "media/file"
        for body in (b"secret old payload", b"overwritten", None, b"current"):
            self.source.put_object(self.key, body)
        self.source.put_object(self.key+"2", b"hidden")
        self.source.delete_object(self.key+"2")
        info = h.storage.describe(b"current", {"content-type":"text/plain"})
        self.catalog = ("123", [], [dict(bucket_id="media", name="file",
                                         metadata=dict(eTag=info["md5"], size=7, mimetype="text/plain"))])

    @contextlib.contextmanager
    def freeze(self, service):
        yield self.catalog

    def backup(self):
        self.pin = h.backup(self.cfg, self.source, self.path, self.secret, "db1", "d"*64, self.freeze)
        self.manifest = h.verify(self.path, self.secret, self.pin, "p", "db1")

    def replay(self):
        return h.restore(self.dest, self.target, self.path, self.secret, self.manifest, self.freeze)

    def test_database_binding(self):
        path = self.root/"database.json"
        record = dict(systemId="123", projectId="p", backupId="db1", format="postgres17-base-v1", sha256="a"*64)
        path.write_bytes(h.encode(dict(backup=record, signature="signed")))
        path.chmod(0o600)
        pin = h.sha(path.read_bytes())
        h.database(path, pin, self.cfg, "db1")
        self.assertRaises(ValueError, h.database, path, "b"*64, self.cfg, "db1")
        self.assertRaises(ValueError, h.database, path, pin, self.cfg, "other")
        self.assertRaises(ValueError, h.database, path, pin, dict(self.cfg, systemId="999"), "db1")

    def test_replay_preserves_history_and_tombstones(self):
        self.backup()
        self.assertEqual(len(self.replay()), 64)
        self.assertEqual([(r["Key"], r["data"]) for r in self.source.rows],
                         [(r["Key"], r["data"]) for r in self.target.rows])
        for file in self.path.iterdir():
            self.assertNotIn(b"secret old payload", file.read_bytes())
        self.assertRaises(ValueError, self.replay)
        self.assertRaises(ValueError, self.backup)

    def test_corruption_cross_project_and_wrong_key(self):
        self.backup()
        for key, project, db in ((b"wrong","p","db1"),(self.secret,"other","db1"),(self.secret,"p","other")):
            self.assertRaises(ValueError, h.verify, self.path, key, self.pin, project, db)
        file = self.path/"000000.enc"
        file.write_bytes(file.read_bytes()[:-1])
        self.assertRaises(ValueError, h.verify, self.path, self.secret, self.pin, "p", "db1")

    def test_drift_disabled_versioning_and_timeline_ambiguity(self):
        self.source.versioning = "Suspended"
        self.assertRaises(ValueError, self.backup)
        self.source.versioning = "Enabled"
        self.source.drift = True
        self.assertRaises(ValueError, self.backup)
        self.source.rows[2]["LastModified"] = self.source.rows[1]["LastModified"]
        self.assertRaises(ValueError, self.backup)
        self.assertFalse(self.path.exists())

    def test_mismatched_catalog_and_wrong_bucket_refuse_before_mutation(self):
        self.backup()
        self.dest["target"]["bucket"] = "source"
        self.assertRaises(ValueError, self.replay)
        self.dest["target"]["bucket"] = "target"
        self.catalog[1].append("drift")
        self.assertRaises(ValueError, self.replay)
        self.assertEqual(self.target.rows, [])


if __name__ == "__main__":
    unittest.main()
