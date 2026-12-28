from copy import deepcopy
import json
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import installer_host
import installer_recovery
import v3_docker_channel as wire
import v3_docker_drill as drill
import v3_docker_runtime as runtime
import v3_joint
import v3_joint_drill
import v3_recovery


class DockerDrill(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()

    def test_converted_image_requires_exact_oci_config_layers_and_running_pod(self):
        def descriptor(media,letter):
            return dict(mediaType="application/vnd.oci.image."+media,digest="sha256:"+letter*64,size=100)
        doc = dict(schemaVersion=2,mediaType="application/vnd.oci.image.manifest.v1+json",
                   config=descriptor("config.v1+json","c"),
                   layers=[descriptor("layer.v1.tar+gzip",k) for k in ("a","b")])
        digest = lambda s:"sha256:"+wire.sha(s.encode())
        pin = dict(index=runtime.IMAGES["postgres"].split("@")[1],
                   manifest=digest(json.dumps(doc,indent=2)),config=doc["config"]["digest"])
        doc["mediaType"] = "application/vnd.docker.distribution.manifest.v2+json"
        doc["config"]["mediaType"] = "application/vnd.docker.container.image.v1+json"
        for layer in doc["layers"]:
            layer["mediaType"] = "application/vnd.docker.image.rootfs.diff.tar.gzip"
        encode = lambda obj:json.dumps(obj,separators=(",",":"))
        raw = encode(doc)
        image = digest(raw)
        with patch.object(runtime,"postgres_pin",return_value=pin):
            runtime.verify_postgres("linux/amd64",image,raw)
            for bad in [None,raw+" ",encode(dict(doc,extra=True)),encode(dict(doc,layers=doc["layers"][::-1])),
                        raw.replace("a"*64,"d"*64),raw.replace("c"*64,"d"*64),raw.replace("100","200"),
                        raw.replace("tar.gzip","tar"),raw.replace('"size":100','"size":100,"size":100')]:
                with self.assertRaises(ValueError):
                    runtime.verify_postgres("linux/amd64",digest(bad) if bad else image,bad)
            with self.assertRaises(ValueError):
                runtime.verify_postgres("linux/amd64","sha256:"+"0"*64,raw)
        cid = "1"*64
        ref = runtime.IMAGES["postgres"].split("@")[0]+"@"+image
        pod = dict(metadata=dict(uid="original"))
        status = dict(containerID="containerd://"+cid,imageID=ref)
        state = dict(id=cid,state="CONTAINER_RUNNING",imageRef=ref,startedAt=123,
                     labels={"io.kubernetes.pod.uid":"original"},metadata=dict(name="postgres"),
                     image=dict(image=runtime.elastic_pg.IMAGE))
        info = dict(id=pin["config"],repoDigests=[ref])
        response = lambda o:encode(dict(status=o)).encode()
        def inspect(first,metadata,last):
            with patch.object(drill,"_local_cri",side_effect=[response(first),response(metadata),raw.encode(),response(last)]):
                return drill.converted_manifest(pod,status,image,pin)
        with patch.object(drill.runtime_image,"verify_blob") as verify:
            self.assertEqual(inspect(state,info,state),raw)
            self.assertEqual([c.args[0]["digest"] for c in verify.call_args_list],
                             [pin["config"],"sha256:"+"a"*64,"sha256:"+"b"*64])
            with patch.object(drill.runtime_image,"verify_blob",side_effect=ValueError("changed blob")),self.assertRaisesRegex(ValueError,"changed blob"):
                inspect(state,info,state)
            with self.assertRaises(ValueError):
                drill.converted_manifest(pod,dict(status,imageID=pin["config"]),pin["config"],pin)
            with self.assertRaises(ValueError):
                inspect(dict(state,image=dict(image="foreign")),info,state)
        for first,metadata,last in [(dict(state,labels={"io.kubernetes.pod.uid":"foreign"}),info,state),
                                    (state,dict(info,id="other"),state),(state,info,dict(state,startedAt=124))]:
            with self.assertRaises(ValueError):
                with patch.object(drill.runtime_image,"verify_blob"):
                    inspect(first,metadata,last)

    def test_target_platform_manifest_is_required_even_for_source_index(self):
        tag = runtime.elastic_pg.IMAGE
        pin = runtime.postgres_pin("linux/arm64",tag)
        desc = dict(platform=dict(os="linux",architecture="arm64"),mediaType="application/vnd.oci.image.manifest.v1+json",
                    size=123,digest=pin["manifest"])
        for key in ("manifest","config","index"):
            item = dict(Id=pin[key],Descriptor=desc)
            self.assertEqual(runtime.postgres_descriptor(item,"linux/arm64",tag),pin["manifest"])
            for bad in (dict(desc,digest=pin["config"]),dict(desc,platform=dict(os="linux",architecture="amd64"))):
                with self.assertRaises(ValueError):
                    runtime.postgres_descriptor(dict(item,Descriptor=bad),"linux/arm64",tag)
        with self.assertRaises(ValueError):
            runtime.postgres_descriptor(dict(Id=pin["config"]),"linux/arm64",tag)

    def test_docker_image_conflict_precedes_first_registration(self):
        a = SimpleNamespace(docker_platform="linux/amd64",binding=None,bucket="b",tenant="t",references=None,
                            references_sha256=None)
        with patch.object(v3_recovery,"source",return_value={}),patch("realtime_events.present",return_value=False), \
             patch.object(v3_joint.assets,"collect"),patch.object(drill,"version",return_value={"platform":"linux/arm64"}), \
             patch.object(v3_recovery,"create") as create,self.assertRaisesRegex(ValueError,"platform"):
            v3_joint.capture(None,a,{},self.root,[None]*3)
        create.assert_not_called()

    def test_signed_result_has_no_cross_point_or_challenge_fallback(self):
        key, crt = self.root/"key", self.root/"cert"
        subprocess.run(["openssl","req","-x509","-newkey","rsa:2048","-nodes","-days","1",
                        "-subj","/CN=test","-keyout",key,"-out",crt],stderr=subprocess.DEVNULL,check=True)
        key.chmod(0o600)
        peer = crt.read_text()
        pin = wire.sha(wire.der(peer))
        t = "2026-12-25T12:00:00Z"
        report = dict(operation="a"*32,point="b"*32,identity={"name":"shop"},sha256="c"*64,rows=1,
                      sessions=2,target=t,simulatedFailureAt=t,lastConfirmedAt=t,recoveredConfirmedAt=t,
                      limits=dict(rpoSeconds=10,rtoSeconds=60),functionsSHA256="d"*64)
        task = dict(report,challenge="e"*64,images=runtime.IMAGES,objects=[],meta=dict(system="123"),
                    platform="linux/arm64")
        evidence = dict(drill.binding(task),inventorySHA256=wire.digest({}),versionsSHA256=wire.digest([]))
        result = dict(evidence=evidence,signature=wire.sign(key,evidence))
        signed = drill.attest(result,task,{},peer,pin)
        report.update(backend="docker-v1",objects=0,docker=signed,verifiedAt=t,rpoSeconds=0,rtoSeconds=3)
        drill.verify_report(report,"123",pin)
        # A valid worker signature cannot authorize a different image or trial build.
        old=runtime.runtime_catalog.SERVICE_PAIRS["postgres"][0]
        previous=runtime.images_for(task["platform"],old)
        self.assertNotEqual(previous["postgres"],runtime.IMAGES["postgres"])
        for images,tag,allowed in [(previous,old,True),(runtime.IMAGES,old,False),
                                   (previous,runtime.elastic_pg.IMAGE,False),(previous,old+"-custom",False)]:
            archived=dict(evidence,images=images,runtimePostgres=tag)
            changed=dict(report,docker=dict(signed,evidence=archived,signature=wire.sign(key,archived)))
            if allowed:
                drill.verify_report(changed,"123",pin)
            else:
                with self.assertRaises(ValueError):
                    drill.verify_report(changed,"123",pin)
        # A new drill attests every input, even when the user sources are unchanged.
        current = dict(task,assetsSHA256=wire.digest({"revision":2}))
        with self.assertRaises(ValueError):
            drill.attest(result,current,{},peer,pin)
        full = dict(drill.binding(current),inventorySHA256=wire.digest({}),versionsSHA256=wire.digest([]))
        signed_full = drill.attest(dict(evidence=full,signature=wire.sign(key,full)),current,{},peer,pin)
        drill.verify_report(dict(report,docker=signed_full),"123",pin)
        with self.assertRaises(ValueError):
            drill.attest(dict(evidence=full,signature=wire.sign(key,full)),
                         dict(current,assetsSHA256="1"*64),{},peer,pin)
        for change in (dict(operation="1"*32),dict(point="2"*32),dict(sha256="3"*64),
                       dict(identity={}),dict(objects=1),dict(rtoSeconds=99),dict(sessions=3)):
            with self.assertRaises(ValueError):
                drill.verify_report(dict(report,**change),"123",pin)
        with self.assertRaises(ValueError):
            drill.attest(result,dict(task,challenge="4"*64),{},peer,pin)
        with self.assertRaises(ValueError):
            drill.attest(result,task,{"foreign":True},peer,pin)
        with self.assertRaises(ValueError):
            drill.verify_report(report,"456",pin)
        forged = deepcopy(report)
        forged["docker"]["evidence"]["cleanup"] = False
        with self.assertRaises(subprocess.CalledProcessError):
            drill.verify_report(forged,"123",pin)
        for policy in ({},{"dockerPeerSHA256":"0"*64}):
            host = SimpleNamespace(target=dict(system="123"),cfg={"recovery":policy})
            with self.assertRaises(installer_host.Stop):
                installer_recovery.joint(host,report,0,True)

    def test_missing_identity_no_local_enrollment_or_sql_injection(self):
        valid = dict(system="1",nonce="a"*32,digest="b"*64,expected="c"*64,sodiumSHA256="1"*64)
        sql = v3_recovery.restored_identity_sql(valid)
        self.assertIn("pg_is_wal_replay_paused()",sql)
        self.assertIn("marker IS NULL THEN false",sql)
        self.assertNotIn("ALTER DATABASE",sql)
        for change in [dict(enroll=True),dict(legacy=True),dict(nonce="'"),dict(system="1;select 1")]:
            with self.assertRaises(ValueError):
                v3_recovery.restored_identity_sql(dict(valid,**change))

    def test_no_kubernetes_or_worker_fallback(self):
        policy = SimpleNamespace(target=None,cfg=dict(references="sql"))
        with self.assertRaises(ValueError):
            v3_joint_drill.run(None,policy,{},[],{})
        policy.target = {"node":"existing"}
        with self.assertRaises(ValueError):
            v3_joint_drill.run(None,policy,{},None,{},docker=object())
        with patch.object(wire,"receive",return_value=dict(format=wire.FORMAT,identity={})), \
             patch.object(runtime,"Docker") as docker, self.assertRaises(ValueError):
            drill.work(None,dict(identity={"name":"original"}))
        docker.assert_not_called()
        with self.assertRaises(ValueError):
            runtime.platform("PostgreSQL 16.1 on x86_64-pc-linux-gnu")

    def test_unsupported_storage_halts_before_first_database_write(self):
        db = self.root/"manager.db"
        db.touch(mode=0o600)
        cfg = SimpleNamespace(database=db,repo=self.root,binding=None,tenant="t",bucket="b",references=None,
                              references_sha256=None)
        r = dict(database=dict(replication=dict(identity=dict(system="123"))))
        with patch.object(v3_recovery,"source",return_value=r),patch("realtime_events.present",return_value=False), \
             patch.object(v3_joint.assets,"collect",return_value={"storage":{}}), \
             patch.object(v3_joint.assets,"dbcheck"),patch.object(v3_joint.objects,"store") as store, \
             patch.object(v3_joint.objects,"inventory",return_value={"catalog":{"objects":[]}}), \
             patch.object(v3_recovery,"create") as create:
            store.return_value.side_effect = ValueError("versioning unavailable")
            with self.assertRaisesRegex(ValueError,"versioning"):
                v3_joint.capture(None,cfg,r,self.root,[None]*3)
            create.assert_not_called()
            store.return_value.assert_called_once_with("source")
