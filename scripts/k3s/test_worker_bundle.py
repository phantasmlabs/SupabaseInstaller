import hashlib
import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest
from concurrent.futures import ThreadPoolExecutor
from unittest.mock import patch

import bundle
import worker_bundle as worker


class AgentBundle(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        self.source = root / "release"
        self.source.mkdir()
        self.cache = root / "cache"
        (self.source / "install.sh").write_bytes(b"installer")
        (self.source / "k3s").write_bytes(b"\x7fELF\x02\x01"+bytes(12)+b">\0")
        (self.source / "k3s-airgap-images-amd64.tar.zst").write_bytes(b"\x28\xb5\x2f\xfdcore")
        self.images = [
            dict(Config="rest", RepoTags=["docker.io/"+worker.workloads.REST_IMAGE,"alias:old"], Layers=["shared","a"]),
            dict(Config="functions", RepoTags=[worker.workloads.FUNCTIONS_IMAGE], Layers=["shared","b"]),
            dict(Config="database", RepoTags=["postgres:15"], Layers=["shared","extra"])
        ]

    def release(self):
        config = bundle.encode(dict(os="linux",architecture="amd64"))
        with tarfile.open(self.source / "workloads.tar", "w") as dest:
            items = dict(rest=config, functions=config, database=config, shared=b"shared", a=b"a",
                         b=b"b", extra=b"x"*65536)
            items.update({"index.json":b"{}", "manifest.json":bundle.encode(self.images)})
            for name, data in items.items():
                entry = tarfile.TarInfo(name)
                entry.size = len(data)
                dest.addfile(entry, io.BytesIO(data))
        files = {k:bundle.transfer(self.source / k) for k in bundle.assets("amd64") | {"workloads.tar"}}
        raw = bundle.encode(dict(files=files, version="v1.34.1+k3s1", schema=1, arch="amd64"))
        (self.source / "manifest.json").write_bytes(raw)
        return self.source, hashlib.sha256(raw).hexdigest(), self.cache

    def test_only_required_layers_and_pinned_runtime(self):
        args = self.release()
        dest, digest = worker.prepare(*args)
        self.assertNotEqual(digest, args[1])
        self.assertEqual(bundle.check_workloads(dest / "workloads.tar","amd64"),worker.TAGS)
        with tarfile.open(dest / "workloads.tar") as tar:
            self.assertCountEqual(tar.getnames(), ["a","b","rest","functions","shared","manifest.json"])
        for asset in bundle.assets("amd64"):
            self.assertEqual(bundle.transfer(dest / asset), bundle.transfer(self.source / asset))
        self.assertEqual(args[1],bundle.transfer(self.source / "manifest.json"))
        self.assertLess((dest / "workloads.tar").stat().st_size,(self.source / "workloads.tar").stat().st_size)

    def test_legacy_mixed_retains_available_takeover_images(self):
        import elastic_services
        extra = {elastic_services.SOCIAL_AUTH,elastic_services.IMAGES["realtime"]}
        tags = worker.images("mixed") | extra
        self.assertEqual(worker.select("mixed",tags),tags)
        self.assertEqual(worker.select("worker",tags),worker.TAGS)

    def test_standard_roles_only_receive_their_own_images(self):
        from standard_images import required_images
        config = dict(entryVIP=True, entryHaVip=True, cachePublicTable=True)
        self.images[-1]["RepoTags"] = sorted(required_images(config) - worker.TAGS)
        args = self.release()
        for role in ("mixed", "witness", "worker"):
            dest, _ = worker.prepare(*args, role=role)
            expected = worker.TAGS if role == "worker" else required_images(config, role)
            self.assertEqual(bundle.check_workloads(dest / "workloads.tar", "amd64"), expected)

    def test_role_bundles_separate_data_and_witness(self):
        self.images[-1]['RepoTags']=sorted(worker.images('standby'))
        args=self.release()
        roots=set()
        for role in ('worker','mixed','standby','witness'):
            dest,_=worker.prepare(*args,role=role)
            roots.add(dest)
            if role=='witness':
                self.assertFalse((dest/'workloads.tar').exists())
            else:
                self.assertEqual(bundle.check_workloads(dest/'workloads.tar','amd64'),worker.images(role))
        self.assertEqual(len(roots),4)

    def test_parallel_reuse_and_cache_corruption(self):
        args = self.release()
        with ThreadPoolExecutor(max_workers=3) as pool, patch.object(worker,"_build",wraps=worker._build) as build:
            result = list(pool.map(lambda _:worker.prepare(*args),range(3)))
            build.assert_called_once()
            self.assertEqual(len(set(result)),1)
        (result[0][0] / "workloads.tar").write_bytes(b"replaced")
        with self.assertRaisesRegex(ValueError,"digest mismatch"):
            worker.prepare(*args)

    def test_missing_ambiguous_and_corrupt_never_publish(self):
        self.images.append(self.images[0])
        with self.assertRaisesRegex(ValueError,"ambiguous"):
            worker.prepare(*self.release())
        self.images = self.images[1:-1]
        with self.assertRaisesRegex(ValueError,"missing"):
            worker.prepare(*self.release())
        self.assertEqual(list(self.cache.iterdir()),[])

    def test_pinned_input_includes_excluded_bytes(self):
        args = self.release()
        with (self.source / "workloads.tar").open("ab") as f:
            f.write(b"changed")
        with self.assertRaisesRegex(ValueError,"archive changed"):
            worker.prepare(*args)
        self.assertEqual(list(self.cache.iterdir()),[])
