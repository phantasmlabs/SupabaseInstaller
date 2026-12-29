"""The offline proof must bind actual content to the same live Realtime process."""
import hashlib
import json
import subprocess
import sys
import time
import unittest
from unittest.mock import patch

import realtime_pair as pair
import runtime_catalog
import runtime_image as image


def digest(data):
    return "sha256:"+hashlib.sha256(data).hexdigest()


class RealtimeImage(unittest.TestCase):
    def setUp(self):
        self.tag = "supabase/realtime:v2.102.3"
        def descriptor(media,raw):
            return dict(mediaType="application/vnd.oci.image."+media,digest=digest(raw),size=len(raw))
        doc = dict(schemaVersion=2,mediaType="application/vnd.oci.image.manifest.v1+json",
                   config=descriptor("config.v1+json",b"config"),
                   layers=[descriptor("layer.v1.tar+gzip",k) for k in (b"a",b"bc")])
        self.lock = dict(index=digest(b"index"),manifest=digest(json.dumps(doc,indent=2).encode()),
                         config=doc["config"]["digest"])
        doc["mediaType"] = "application/vnd.docker.distribution.manifest.v2+json"
        doc["config"]["mediaType"] = "application/vnd.docker.container.image.v1+json"
        for layer in doc["layers"]:
            layer["mediaType"] = "application/vnd.docker.image.rootfs.diff.tar.gzip"
        self.doc = doc
        self.raw = json.dumps(doc,separators=(",",":")).encode()
        self.repo = "docker.io/supabase/realtime@"
        ref = self.repo+digest(self.raw)
        cid = "d"*64
        self.status = dict(name="realtime",containerID="containerd://"+cid,imageID=ref,ready=True)
        self.state = dict(id=cid,state="CONTAINER_RUNNING",metadata=dict(name="realtime"),startedAt=4,
                          imageRef=ref,image=dict(image="docker.io/"+self.tag),labels={"io.kubernetes.pod.uid":"pod"})
        self.info = dict(id=self.lock["config"],repoDigests=[ref])
        self.node = dict(metadata=dict(name="node",uid="uid"),status=dict(conditions=[dict(type="Ready",status="True")]))
        self.r = dict(identity=dict(db=dict(name="node",uid="uid")))
        self.pod = dict(metadata=dict(uid="pod"),spec=dict(nodeName="node"))
        self.dep = dict(spec=dict(replicas=1))

    def check(self):
        pair.verify_image(self.r,self.dep,self.node,self.pod,self.tag,self.lock,self.status)

    def responses(self):
        def response(value):
            return json.dumps(dict(status=value)).encode()
        return [response(self.state),response(self.info),self.raw,response(self.state)]

    def test_only_bound_singleton_may_prove_full_docker_conversion(self):
        with self.assertRaises(ValueError):
            runtime_catalog.verify_image(self.lock,self.tag,self.status)
        with patch.object(image,"local_cri",side_effect=self.responses()) as cri,patch.object(image,"verify_blob") as read:
            self.check()
            self.assertEqual(cri.call_args_list[0],cri.call_args_list[-1])
            self.assertEqual([(c.args[0]["digest"],c.args[0]["size"]) for c in read.call_args_list],
                             [(digest(b),len(b)) for b in (b"config",b"a",b"bc")])
        with patch.object(image,"local_cri") as cri:
            for key in ("manifest","index"):
                self.status["imageID"] = self.repo+self.lock[key]
                self.check()
            for ref in (self.lock["config"],"foreign@"+digest(self.raw),"sha256:"+"1"*64):
                self.status["imageID"] = ref
                with self.assertRaises(ValueError):
                    self.check()
            self.status["imageID"] = self.state["imageRef"]
            self.dep["spec"]["replicas"] = 2
            with self.assertRaises(ValueError):
                self.check()
            self.dep["spec"]["replicas"] = 1
            self.node["metadata"]["uid"] = "replacement"
            with self.assertRaises(ValueError):
                self.check()
            cri.assert_not_called()

    def test_storage_and_functions_share_only_the_bound_offline_proof(self):
        import worker_services
        import worker_change
        self.node["status"]["nodeInfo"] = dict(operatingSystem="linux",architecture="amd64")
        for role,tag in (("storage","supabase/storage-api:v1.60.4"),("functions","supabase/edge-runtime:v1.74.0")):
            ref = runtime_catalog.canonical(tag).split(":")[0]+"@"+digest(self.raw)
            status = dict(self.status,name=role,imageID=ref)
            state = dict(self.state,metadata=dict(name=role),image=dict(image=tag),imageRef=ref)
            def response(value):
                return json.dumps(dict(status=value)).encode()
            replies = [response(state),response(dict(self.info,repoDigests=[ref])),self.raw,response(state)]
            with patch.object(runtime_catalog,"pin",return_value=self.lock),patch.object(image,"local_cri",side_effect=replies), \
                 patch.object(pair.topology,"_items",return_value=[self.node]),patch.object(image,"verify_blob") as read:
                if role=="storage":
                    worker_services.image_check(tag,self.node,status,self.r,self.dep,self.pod)
                else:
                    worker_change.functions_image(None,self.r,self.dep,self.pod,tag,status)
                self.assertEqual(read.call_count,3)

    def test_conflicts_stop_before_acceptance(self):
        for index,old,new in [(0,b'"pod"',b'"other"'),(0,b"v2.102.3",b"v2.120.3"),
                              (0,b"realtime",b"other"),(1,self.lock["config"].encode(),b"bad"),
                              (1,self.repo.encode(),b"foreign@"),(2,b"gzip",b"tar"),(3,b'"startedAt": 4',b'"startedAt": 5')]:
            replies = self.responses()
            self.assertIn(old,replies[index])
            replies[index] = replies[index].replace(old,new)
            with patch.object(image,"local_cri",side_effect=replies),patch.object(image,"verify_blob"),self.assertRaises(ValueError):
                self.check()
        with patch.object(image,"local_cri",side_effect=self.responses()), \
             patch.object(image,"verify_blob",side_effect=[None,None,ValueError("last layer")]), \
             self.assertRaisesRegex(ValueError,"last layer"):
            self.check()
        layers = self.doc["layers"]
        for bad in (layers[:-1],layers[::-1],layers+layers,[layers[0],dict(layers[1],size=3)]):
            raw = json.dumps(dict(self.doc,layers=bad),separators=(",",":"))
            with self.assertRaises(ValueError):
                image.verify_conversion(self.lock,digest(raw.encode()),raw)

    def test_blob_stream_checks_exact_length_hash_exit_and_deadline(self):
        entry = dict(size=3,digest=digest(b"abc"))
        spawn = subprocess.Popen
        for data,code in (("abc",0),("xyz",0),("ab",0),("abcd",0),("abc",1)):
            def process(args,**opts):
                self.assertEqual(args,["k3s","ctr","content","get",entry["digest"]])
                return spawn([sys.executable,"-IB","-c",f"print('{data}',end='');raise SystemExit({code})"],**opts)
            with patch.object(image.subprocess,"Popen",side_effect=process):
                if data=="abc" and code==0:
                    image.verify_blob(entry,time.monotonic()+5)
                    with self.assertRaises(ValueError):
                        image.verify_blob(entry,time.monotonic()-1)
                else:
                    with self.assertRaises(ValueError):
                        image.verify_blob(entry,time.monotonic()+5)
