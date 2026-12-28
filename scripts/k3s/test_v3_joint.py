import base64
import hashlib
import os
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import Mock,patch
import uuid

import v3_joint as joint
import v3_joint_assets as assets
import v3_joint_objects as objects


class Joint(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.row = dict(bucket="orders",name="cat/hello world ☃",version=str(uuid.uuid4()),
                        bytes=4,etag='"'+"a"*32+'"')
        self.catalog = dict(system="123",buckets=[dict(id="orders")],objects=[self.row])

    def private(self,name,data):
        path = self.root/name
        path.write_bytes(data)
        path.chmod(0o600)
        return path

    def test_paths_and_versions(self):
        objects.validate(self.catalog,"123")
        for changes in [dict(name="../file"),dict(bucket="other"),dict(version="unknown"),dict(bytes=-1),
                        dict(bytes=True),dict(etag=""),dict(name="/escaped")]:
            with patch.dict(self.row,changes),self.assertRaises(ValueError):
                objects.validate(self.catalog,"123")
        with self.assertRaises(ValueError):
            objects.validate(self.catalog,"456")
        self.catalog["objects"].append(dict(self.row,version=str(uuid.uuid4())))
        with self.assertRaises(ValueError):
            objects.validate(self.catalog,"123")

    def test_changed_version_stops(self):
        request = Mock(side_effect=[dict(data=base64.b64encode(b"abcd")),dict(id="v2")])
        with self.assertRaisesRegex(ValueError,"version changed"):
            objects.download(request,[self.row],self.root,[dict(id="v1")])

    def test_version_proof_even_for_empty_bucket_and_exact_get_before_enrollment(self):
        for response,error in [({"issue":"versioning-denied"},objects.VersionAccessDenied),
                               ({"issue":"versioning-inactive"},objects.VersioningInactive),
                               ({"versioned":1},ValueError),({},ValueError)]:
            with self.assertRaises(error):
                objects.pin(Mock(return_value=response),[],probe=True)
        for version in ("null","",None):
            with self.assertRaises(ValueError):
                objects.pin(Mock(side_effect=[dict(versioned=True),dict(id=version)]),[self.row],probe=True)
        request = Mock(side_effect=[dict(versioned=True),dict(id="abc"),dict(id="other")])
        with self.assertRaisesRegex(ValueError,"unreadable"):
            objects.pin(request,[self.row],probe=True)
        request.assert_called_with("probeVersion",item=self.row,id="abc")

    def test_readback_and_empty_target_are_mandatory(self):
        request = Mock(return_value=dict(empty=False))
        with self.assertRaisesRegex(ValueError,"occupied"):
            objects.stage(request,[],self.root,"target")
        request.assert_called_once()
        data = b"ABCD"
        self.private("part",data)
        item = dict(self.row,parts=[dict(file="part",sha=hashlib.sha256(data).hexdigest())])
        request = Mock(side_effect=[dict(empty=True),dict(id="v1"),dict(sha="wrong")])
        with self.assertRaisesRegex(ValueError,"bytes differ"):
            objects.stage(request,[item],self.root,"target")

    def test_multipart_failure_aborts_only_own_upload(self):
        self.private("part",b"data")
        part = dict(file="part",sha=hashlib.sha256(b"data").hexdigest())
        request = Mock(side_effect=[dict(empty=True),dict(upload="own"),RuntimeError("interrupted"),{}])
        with self.assertRaisesRegex(RuntimeError,"interrupted"):
            objects.stage(request,[dict(self.row,parts=[part,part])],self.root,"target")
        self.assertEqual(request.call_args.args,("abort",))
        self.assertEqual(request.call_args.kwargs["upload"],"own")

    def test_independent_secrets_and_permissions(self):
        paths = [self.private(str(i),base64.b64encode(os.urandom(32))) for i in range(3)]
        self.assertEqual(len(assets.keys(paths)),3)
        with self.assertRaises(ValueError):
            assets.keys([paths[0],paths[1],paths[0]])
        paths[0].chmod(0o644)
        with self.assertRaises(ValueError):
            assets.keys(paths)

    def test_pinned_reference_query(self):
        query = self.private("refs",b"(SELECT count(*) FROM public.orders)")
        a = SimpleNamespace(references=query,references_sha256=hashlib.sha256(query.read_bytes()).hexdigest())
        self.assertIn("public.orders",joint.query(a))
        query.write_bytes(b"false")
        with self.assertRaises(ValueError):
            joint.query(a)

    def test_binding_tied_to_token_cluster_and_operation(self):
        token = self.private("t",b"service")
        cfg = dict(tokenFile=str(token),cluster="a",namespace="ns",name="shop",operation="op",api="api",site="site")
        record = dict(identity=dict(cluster="a"),namespace="ns",name="shop",operation="op")
        first = assets.binding(cfg,record,b"service")
        self.assertNotEqual(first,assets.binding(dict(cfg,site="other"),record,b"service"))
        for change in ("cluster","namespace","name","operation"):
            with patch.dict(cfg,{change:"unknown"}),self.assertRaises(ValueError):
                assets.binding(cfg,record,b"service")
        with self.assertRaises(ValueError):
            assets.binding(cfg,record,b"foreign")

    def test_restored_function_may_be_older_but_credentials_must_match(self):
        a = SimpleNamespace(binding="binding",tenant="shop",bucket="files")
        snapshot = dict(fingerprint="project",storage={"tenant":"shop"},
                        inputs={"secret/pg":dict(uid="original"),"configmap/fn-old":{}})
        live = dict(snapshot,inputs={"secret/pg":dict(uid="original"),"configmap/fn-new":{}})
        with patch.object(assets,"collect",return_value=live):
            joint.verify_inputs(None,a,None,snapshot)
            for change in (dict(fingerprint="other"),dict(storage={"tenant":"other"}),
                           dict(inputs={"secret/pg":dict(uid="new")}),dict(inputs={})):
                with patch.dict(live,change),self.assertRaises(ValueError):
                    joint.verify_inputs(None,a,None,snapshot)

    def test_conflict_after_pitr_does_not_stage_or_publish(self):
        a = SimpleNamespace(destination="sbi-restore-"+"a"*16,node="other")
        doc = dict(assets=dict(storage={}),item=dict(meta={},ref="set-123"),target="time",
                   querySHA256="trusted",inventory=dict(references=[1]))
        with patch.object(joint,"preflight",return_value=doc),patch.object(joint,"query"), \
                patch.object(objects,"store",return_value=Mock(return_value={"empty":True})), \
                patch.object(joint.recovery,"restore",return_value=("pod","unique")), \
                patch.object(objects,"inventory",return_value=dict(references=[2])), \
                patch.object(joint.v3_restore,"cleanup") as cleanup,patch.object(objects,"stage") as upload, \
                self.assertRaisesRegex(ValueError,"references differ"):
            joint.restore(None,a,None,self.root,None)
        cleanup.assert_called_once_with(None,None,"pod",expected_uid="unique")
        upload.assert_not_called()
        self.assertFalse((self.root/"COMPLETE").exists())

    def test_post_upload_version_set_must_match(self):
        request = Mock(side_effect=[dict(empty=True),dict(verified=1)])
        with self.assertRaisesRegex(ValueError,"destination changed"):
            objects.stage(request,[],self.root,"target")

    def test_envelope_is_never_published_on_pack_conflict(self):
        bundle = self.private("existing",b"previous")
        opts = SimpleNamespace(action="pack",manager=bundle,bundle=bundle,state=self.root,
                               writers_drained=True,authorize_cluster="a",key=None,control_key=None,master_key=None)
        opts.state = self.root/"state"
        with joint.checkpoint.locked(opts.state) as journal:
            journal.write(dict(installed=True,identity=dict(cluster="a")))
        with patch.object(assets,"keys"), \
                patch.object(joint,"capture") as pack,self.assertRaises(ValueError):
            joint.execute(None,opts)
        pack.assert_not_called()
        self.assertEqual(bundle.read_bytes(),b"previous")

    def test_function_mount_escape_or_replaced_dispatcher(self):
        for n,key in enumerate(("../escape.index.ts","hello.index.ts")):
            root = self.root/str(n)
            root.mkdir()
            snapshot = dict(binding=dict(namespace="ns",name="shop"),functions=dict(config="cfg"),
                            inputs={"configmap/cfg":dict(data={key:"code","main.index.ts":"foreign"})})
            with self.assertRaises(ValueError):
                assets.materialize(root,snapshot)
            self.assertFalse((root/"credentials.json").exists())
        self.assertFalse((self.root/"escape").exists())

    def test_restore_conflict_never_writes_or_launches(self):
        with patch.object(joint,"preflight",side_effect=ValueError("conflict")), \
                patch.object(joint.recovery,"restore") as pod,patch.object(objects,"stage") as upload, \
                self.assertRaisesRegex(ValueError,"conflict"):
            joint.restore(None,None,None,None,None)
        pod.assert_not_called()
        upload.assert_not_called()


@unittest.skipUnless(os.getenv("SBI_JOINT_MANAGER"),"requires trusted Manager binary")
class Archive(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.manager = Path(os.environ["SBI_JOINT_MANAGER"])
        self.control = os.urandom(32)
        self.key = os.urandom(32)
        self.item = dict(identity={"cluster":"k3s"},ref="set-"+"a"*16)
        self.secret = dict(token=base64.b64encode(os.urandom(32)).decode())
        self.a = SimpleNamespace(manager=self.manager,bundle=self.root/"bundle")
        mask = os.umask(0o077)
        self.addCleanup(os.umask,mask)

    def test_inner_key_and_generation_cannot_be_swapped(self):
        assets.seal_inputs(self.manager,self.root,self.control,self.item,self.secret)
        self.assertNotIn(self.secret["token"].encode(),(self.root/"credentials.enc").read_bytes())
        with self.assertRaises(ValueError):
            assets.open_inputs(self.manager,self.root,self.key,self.item)
        with self.assertRaises(ValueError):
            assets.open_inputs(self.manager,self.root,self.control,dict(self.item,ref="set-"+"b"*16))
        self.assertFalse((self.root/"credentials.json").exists())

    def test_transferred_bundle_and_tamper_with_recomputed_pin(self):
        staging = self.root/"tmp"
        staging.mkdir()
        assets.seal_inputs(self.manager,staging,self.control,self.item,self.secret)
        member = "credentials.enc"
        self.a.sha256 = joint.encode(self.a,staging,dict(format=joint.FORMAT),{member:staging/member},self.key)
        dest = self.root/"copied"
        dest.mkdir()
        joint.decode(self.a,dest,self.key)
        self.assertEqual(assets.open_inputs(self.manager,dest,self.control,self.item),self.secret)
        data = bytearray(self.a.bundle.read_bytes())
        data[-1] ^= 1
        self.a.bundle.write_bytes(data)
        self.a.sha256 = hashlib.sha256(data).hexdigest()
        trial = self.root/"failed"
        trial.mkdir()
        with self.assertRaises(ValueError):
            joint.decode(self.a,trial,self.key)
        self.assertFalse((trial/member).exists())


class ControllerProgress(unittest.TestCase):
    def setUp(self):
        import copy
        from contextlib import ExitStack
        import runtime_topology
        import project_health
        stack = ExitStack()
        self.addCleanup(stack.close)
        ha = dict(installed=True,identity=dict(cluster="cluster"),database=dict(failover=dict(
            phase="watch",primary="pg",generation=0,armed=dict(system="123",timeline=1,floor="0/10"))))
        self.root = dict(installed=True,pairedController=dict(uid="controller"),
                         evolution=dict(phase="complete",ha=ha))
        self.record = copy.deepcopy(ha)
        self.remote = copy.deepcopy(ha)
        self.epoch = "epoch"
        self.term = "holder-1"
        self.lease = Mock()
        self.lease.read.side_effect = lambda:copy.deepcopy(self.root)
        self.lease.controller_pin.side_effect = lambda:self.epoch
        stack.enter_context(patch.object(joint.checkpoint,"snapshot",side_effect=lambda path:self.lease.read()))
        stack.enter_context(patch.object(joint.checkpoint,"runtime_preview")).return_value.__enter__.return_value=self.lease
        stack.enter_context(patch.object(runtime_topology,"controller_source"))
        def controller(call,root,r,out):
            if not runtime_topology.same_observation(r,self.remote):
                raise ValueError("controller journal mismatch")
            return SimpleNamespace(state=dict(record=copy.deepcopy(self.remote)))
        stack.enter_context(patch.object(project_health,"controller",side_effect=controller))
        stack.enter_context(patch.object(runtime_topology,"controller_scope",side_effect=lambda m:(self.term,1)))
        self.observe = stack.enter_context(patch.object(runtime_topology,"observe",
            side_effect=lambda call,r:r["database"]["failover"]["armed"]))
        self.guard = joint.SourceGuard(None,"state",self.record)
        self.guard.check()

    def move(self,local,remote):
        self.root["evolution"]["ha"]["database"]["failover"]["armed"]["floor"]=local
        self.remote["database"]["failover"]["armed"]["floor"]=remote

    def test_monotonic_local_and_controller(self):
        self.move("0/20","0/30")
        self.guard.check()
        for values in [("0/1F","0/30"),("0/20","0/2F"),("0/40","0/30"),("0/20","invalid")]:
            self.move(*values)
            with self.assertRaises(ValueError):
                self.guard.check()
        self.assertEqual(self.record["database"]["failover"]["armed"]["floor"],"0/10")

    def test_epoch_holder_and_outer_identity(self):
        for key in ("epoch","term"):
            with patch.object(self,key,"changed"),self.assertRaises(ValueError):
                self.guard.check()
        with patch.dict(self.root["pairedController"],uid="other"),self.assertRaises(ValueError):
            self.guard.check()
        with patch.dict(self.remote["database"]["failover"],generation=1),self.assertRaises(ValueError):
            self.guard.check()

    def test_advancement_during_probe_requires_database_confirmation(self):
        def race(call,r):
            self.move("0/20","0/20")
            return r["database"]["failover"]["armed"]
        self.observe.side_effect=race
        for result in ("123|00000001|0/1F","123|00000002|0/20","456|00000001|0/20"):
            self.move("0/10","0/10")
            with patch.object(joint.core_pg,"sql",return_value=result),self.assertRaises(ValueError):
                self.guard.check()
        self.move("0/10","0/10")
        with patch.object(joint.core_pg,"sql",return_value="123|00000001|0/20"):
            self.guard.check()
