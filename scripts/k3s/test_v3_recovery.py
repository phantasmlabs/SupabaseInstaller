from pathlib import Path
import tempfile
from unittest import TestCase
from unittest.mock import patch,Mock

import v3_recovery as recovery


class Recovery(TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root=Path(self.tmp.name)
        self.record=dict(identity=dict(cluster="kc",namespaceUID="ns"),operation="one",
                         keysUID="keys",name="shop",namespace="lab")
        self.ref="set-"+16*"a"
        self.path=self.root/self.ref
        self.path.mkdir(mode=0o700)
        self.item=dict(ref=self.ref,identity=recovery.bind(self.record),writer="shop-pg",
                       start="2026-12-18T01:00:00Z",end="2026-12-18T01:01:00.120000Z",
                       meta=dict(generation=0),archive=dict(segments=2,baseSHA256="hash"))
        recovery.save(self.path,self.item)

    def test_private_independent_lock(self):
        with recovery.lock(self.root),self.assertRaises(BlockingIOError):
            with recovery.lock(self.root):
                self.fail()
        self.root.chmod(0o755)
        with self.assertRaises(ValueError),recovery.lock(self.root):
            self.fail()

    def test_wrong_inputs_before_any_cluster_access(self):
        call=Mock()
        for target in ("2026-12-18T01:00:01","2026-12-18T01:01:00.120001Z","2026-12-18T00:59:59Z"):
            with self.assertRaises(ValueError):
                recovery.restore(call,self.record,self.root,self.ref,target,"new")
        for opt in (dict(operation="two"),dict(namespace="prod"),dict(keysUID="other")):
            with self.assertRaises(ValueError):
                recovery.catalog(self.root,dict(self.record,**opt),self.ref)
        call.assert_not_called()

    def test_old_term_never_extended(self):
        record=dict(self.record,database=dict(failover=dict(generation=1,primary="shop-pg-b")))
        with patch.object(recovery,"source",return_value=record),self.assertRaises(ValueError):
            recovery.seal(None,record,self.root,self.ref)

    def test_truncated_manifest(self):
        with patch.object(recovery,"check"),patch("v3_archive.verify",return_value=dict(segments=1,baseSHA256="hash")),\
                patch("v3_restore.restore") as pod,self.assertRaises(ValueError):
            recovery.restore(None,self.record,self.root,self.ref,self.item["end"],"new")
        pod.assert_not_called()

    def test_path_escape(self):
        for name in ("..","set-xyz","set-"+"a"*16+"/.."):
            with self.assertRaises(ValueError):
                recovery.directory(self.root,name)
        other="set-"+"b"*16
        (self.root/other).symlink_to(self.path)
        with self.assertRaises(ValueError):
            recovery.directory(self.root,other)
