from copy import deepcopy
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
