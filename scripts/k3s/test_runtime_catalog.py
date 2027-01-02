import hashlib
import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest

import metrics
import runtime_catalog as catalog
import workloads
import worker_bundle


class OfflineRelease(unittest.TestCase):
    def test_standalone_control_uses_only_its_own_manifest(self):
        from unittest.mock import patch
        rel = "apps/provisioner/internal/officialtemplate/releases.json"
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            standard = catalog.manifest_path(root / "scripts/k3s/runtime_catalog.py")
            self.assertEqual(standard, root / rel)
            standard.parent.mkdir(parents=True)
            standard.write_bytes(catalog.PATH.read_bytes())
            private = catalog.manifest_path(root / "opt/control/runtime_catalog.py")
            self.assertEqual(private, root / "opt/control" / rel)
            expected = catalog.catalog()
            with patch.object(catalog, "PATH", private):
                with self.assertRaises(FileNotFoundError):
                    catalog.catalog()
                private.parent.mkdir(parents=True)
                private.write_bytes(standard.read_bytes())
                self.assertEqual(catalog.catalog(), expected)

    def test_build_lock_includes_both_sides_and_respects_node_role(self):
        lock=Path(__file__).with_name("standard_airgap")/"sources.lock"
        refs=dict(line.split("@") for line in lock.read_text().splitlines())
        doc=catalog.catalog()[0]
        roles={**catalog.SERVICE_PAIRS,**workloads.APP_PAIRS}
        tags={tag for pair in roles.values() for tag in pair}|{metrics.ENVOY}
        for tag in tags:
            self.assertEqual(refs[catalog.canonical(tag)],catalog.pin(doc,"linux/amd64",tag)["index"])
        self.assertTrue(tags<=worker_bundle.select("mixed",tags|{"haproxy:3.0"}))
        self.assertFalse(tags & worker_bundle.select("witness",tags|{"haproxy:3.0"}))
        self.assertTrue({v[1] for v in workloads.APP_PAIRS.values()}<=worker_bundle.select("worker",tags))

    def test_original_gateway_digest_and_every_byte_bound_before_registration(self):
        files={"oci-layout":b'{"imageLayoutVersion":"1.0.0"}'}
        def entry(data):
            sha=hashlib.sha256(data).hexdigest()
            files["blobs/sha256/"+sha]=data
            return dict(digest="sha256:"+sha,size=len(data))
        name="docker.io/library/nginx:alpine"
        cfg=entry(b'{"architecture":"amd64","os":"linux"}')
        layer=entry(b"immutable")
        row=entry(json.dumps(dict(config=cfg,layers=[layer])).encode())
        row["annotations"]={"io.containerd.image.name":name}
        files["index.json"]=json.dumps(dict(manifests=[row])).encode()
        layers=["blobs/sha256/"+layer["digest"][7:]]
        files["manifest.json"]=json.dumps([dict(RepoTags=["nginx:alpine"],Config="blobs/sha256/"+cfg["digest"][7:],
                                                  Layers=layers)]).encode()
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/"workloads.tar"
            def write():
                with tarfile.open(path,"w:") as out:
                    for key,value in files.items():
                        info=tarfile.TarInfo(key)
                        info.size=len(value)
                        out.addfile(info,io.BytesIO(value))
                return hashlib.sha256(path.read_bytes()).hexdigest()
            digest=write()
            pin=catalog.rollback_image(path,digest)
            self.assertEqual(pin,dict(manifest=row["digest"],config=cfg["digest"]))
            files[layers[0]]=b"corrupted"
            new=write()
            for sha in (digest,new):
                with self.assertRaises(ValueError):
                    catalog.rollback_image(path,sha)

        writes=[]
        def run(*args):
            if args==("ctr","images","ls"):
                return name+" oci "+row["digest"]
            if args==("crictl","inspecti",name):
                return json.dumps(dict(status=dict(id=cfg["digest"])))
            writes.append(args)
        catalog.register(run,"linux/amd64")
        self.assertFalse(writes)
        with self.assertRaises(ValueError):
            catalog.register(run,"linux/amd64",nginx=dict(pin,config=layer["digest"]))
        self.assertFalse(writes)
        catalog.register(run,"linux/amd64",nginx=pin)
        self.assertEqual(writes,[("ctr","images","tag",name,"docker.io/library/nginx@"+row["digest"])])
