import copy
import json
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import patch

import manager_watch
import project_starter
import public_entry as public
import standard_entry as entry
import standard_gateway as gateway
import test_standard_entry as fixtures


class PublicEntry(unittest.TestCase):
    def setUp(self):
        self.r=fixtures.project()
        self.r.update(keysUID="keys",installed=True,identity=dict(single=True,cluster="cluster",
                      namespaceUID="ns",db=dict(ip="10.0.0.1")))
        self.args=SimpleNamespace(starter_state=Path("/var/lib/sbi-shop-starter"),cluster="cluster",
            project="shop",namespace="sbi-shop",namespace_uid="ns",operation=self.r["operation"],server="10.0.0.1")
        self.zones=[dict(ZoneId="cn-test-"+i,VSwitchId="vsw-"+i) for i in "ab"]

    def test_only_data_nodes_and_private_ports(self):
        objects=entry.render(self.r,"haproxy:3.0","api.test",gateway.PORT,nlb=True)
        pods=[o["spec"]["template"]["spec"] for o in objects if o["kind"]=="Deployment"]
        self.assertEqual([p["nodeName"] for p in pods],["node1","node2"])
        group=public.template(self.r,"vpc-test",self.zones)["Resources"]
        targets=group["Targets"]["Properties"]
        self.assertEqual(group["HTTPS"]["Properties"]["ListenerProtocol"],"TCP")
        self.assertEqual(targets["HealthCheckConfig"]["HealthCheckUrl"],"/ready")
        for pod,server in zip(pods,targets["Servers"]):
            self.assertEqual([(p["hostIP"],p["hostPort"]) for p in pod["containers"][0]["ports"]],
                [(server["ServerId"],server["Port"]),(server["ServerId"],targets["HealthCheckConfig"]["HealthCheckConnectPort"])])
        with self.assertRaises(ValueError):
            public.template(self.r,"vpc-test",self.zones[:1]*2)
        changed=copy.deepcopy(objects[-2])
        changed["spec"]["template"]["spec"]["containers"][0]["ports"][0]["hostIP"]="0.0.0.0"
        with self.assertRaises(ValueError):
            entry.verify_object(changed,objects[-2])

    def test_no_global_fallback(self):
        with patch.object(public,"load",side_effect=FileNotFoundError),patch.object(public.standard_binding,"path") as shared:
            with self.assertRaises(FileNotFoundError):
                project_starter.entry_binding(self.args,self.r)
            shared.assert_not_called()
        args=copy.copy(self.args)
        del args.starter_state
        with patch.dict(public.os.environ,SBI_STARTER_TRUST="/run/sbi-starter-trust.json"):
            self.assertEqual(public.directory(args).name,public.directory(self.args).name)

    def test_bound_receiver_and_replay(self):
        config=dict(host="api.test",identity=public.v3_recovery.bind(self.r),probeKey="p"*32)
        with tempfile.TemporaryDirectory() as temp:
            self.args.starter_state=Path(temp)
            with patch.object(public,"scope",return_value=(self.args,self.r,{})), \
                 patch.object(public,"load",return_value=("https://api.test",None)):
                dest=public.receiver(config)
                self.assertEqual(dest,Path(temp))
                with self.assertRaises(ValueError):
                    public.receiver(dict(config,host="other.test"))
            receipt=dict(identity=config["identity"],host=config["host"],ok=True,at=100,certificateExpires=200)
            msg=manager_watch.envelope(config,receipt)
            manager_watch.accept(config,msg,dest,101)
            for other in (msg,msg.replace(b"true",b"false"),manager_watch.envelope(config,dict(receipt,at=103,host="other.test"))):
                with self.assertRaises(ValueError):
                    manager_watch.accept(config,other,dest,104)

    def test_private_inputs_and_voter_pins(self):
        with tempfile.TemporaryDirectory() as tmp:
            self.args.starter_state=Path(tmp).resolve()
            dest=public.directory(self.args)
            files={"fullchain.pem":b"cert","privkey.pem":b"key","opaque.conf":b"rules"}
            data=public.manifest(self.r,"https://api.test",files,dict.fromkeys(("controller","applications","routes"),"f"*64))
            public.standard_binding.publish(dest/"binding.json",json.dumps(data).encode())
            public.standard_binding.publish(dest/"opaque.conf",files["opaque.conf"])
            with patch.object(public,"directory",return_value=dest),patch.object(public.cluster_join,"_root_json",return_value=data), \
                 patch.object(gateway,"read_certificate",return_value=(b"cert",b"key")),patch.object(gateway.auth,"check"), \
                 patch.object(Path,"stat",autospec=True,side_effect=self._stat):
                self.assertEqual(public.load(self.args,self.r)[1],(b"cert",b"key",b"rules"))
                self.r["evolution"]["ha"]["identity"]["witness"]["uid"]="replacement"
                with self.assertRaises(ValueError):
                    public.load(self.args,self.r)

    @staticmethod
    def _stat(path,*args,**kw):
        import os
        value=os.stat(path,*args,**kw)
        return SimpleNamespace(st_uid=0,st_mode=value.st_mode)

    def test_real_tls_to_signed_receipt(self):
        import http.server
        import ssl
        import subprocess
        import threading
        import time
        cfg=dict(host="api.test",identity=public.v3_recovery.bind(self.r),probeKey="p"*32,
                 publicKey="sb_publishable_"+"a"*24)
        class Health(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                ok=self.path=="/auth/v1/health" and self.headers.get("apikey")==cfg["publicKey"]
                self.send_response(200 if ok else 401)
                self.end_headers()
                self.wfile.write(b'{"version":"test"}')
            def log_message(self,*args):
                pass
        with tempfile.TemporaryDirectory() as temp:
            crt,key=Path(temp)/"cert",Path(temp)/"key"
            subprocess.run(["openssl","req","-x509","-newkey","rsa:2048","-nodes","-days","1",
                            "-subj","/CN=api.test","-addext","subjectAltName=DNS:api.test",
                            "-keyout",str(key),"-out",str(crt)],stderr=subprocess.PIPE,check=True)
            context=ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            context.load_cert_chain(crt,key)
            with http.server.HTTPServer(("127.0.0.1",0),Health) as server:
                server.socket=context.wrap_socket(server.socket,server_side=True)
                server.timeout=8
                thread=threading.Thread(target=server.handle_request,daemon=True)
                thread.start()
                import socket
                connect=socket.create_connection
                def local(address,*args,**kw):
                    self.assertEqual(address,("api.test",443))
                    return connect(server.server_address,*args,**kw)
                now=int(time.time())
                client=ssl.create_default_context(cafile=str(crt))
                with patch.object(ssl,"create_default_context",return_value=client),patch.object(socket,"create_connection",local):
                    receipt=manager_watch.probe(cfg,now)
                thread.join(9)
                self.assertTrue(receipt["ok"])
                manager_watch.accept(cfg,manager_watch.envelope(cfg,receipt),Path(temp),now)
                self.assertEqual(manager_watch.private(Path(temp)/("probe-"+self.args.operation+".json")),receipt)

    def test_single_seat_blocks_before_ingress_write(self):
        with patch.object(gateway,"owned",return_value={"spec":{"replicas":1}}), \
             patch.object(entry,"deploy") as front,patch.object(gateway,"deploy") as tls:
            with self.assertRaisesRegex(ValueError,"both application seats required: auth"):
                public.applications(None,self.r)
            front.assert_not_called()
            tls.assert_not_called()

    def test_new_backends_must_both_be_paired(self):
        fixture=fixtures.TestEntry()
        fixture.setUp()
        entry.deploy(fixture.call,self.r,**fixture.config,port=gateway.PORT,nlb=True)
        self.assertEqual(entry.status(fixture.call,self.r)["phase"],"starting")
        for slot in "ab":
            obj=fixture.items["deployment/shop-entry-"+slot]
            obj["metadata"]["generation"]=1
            obj["status"]=dict(observedGeneration=1,readyReplicas=1)
        self.assertEqual(entry.status(fixture.call,self.r)["phase"],"ready")
        obj["status"]["observedGeneration"]=0
        self.assertEqual(entry.status(fixture.call,self.r)["phase"],"degraded")

    def test_rest_requires_owned_targets_even_on_approved_nodes(self):
        name="shop-rest"
        seats=public.pins(self.r)[:2]
        revision={"deployment.kubernetes.io/revision":"7"}
        ns=self.r["namespace"]
        def child(kind,parent,uid):
            return [dict(kind=kind,name=parent,uid=uid,controller=True)]
        dep=dict(metadata=dict(name=name,uid="deployment",annotations=revision),spec=dict(replicas=2))
        svc=dict(metadata=dict(uid="service"),spec=dict(type="ClusterIP",selector=dict(app=name)))
        rs=dict(metadata=dict(name="rs",uid="set",namespace=ns,annotations=revision,
                              ownerReferences=child("Deployment",name,"deployment")))
        pods=[]
        endpoints=[]
        for i,seat in enumerate(seats):
            addr="10.42.0."+str(i+1)
            uid="id"+str(i)
            pod="pod"+str(i)
            pods.append(dict(metadata=dict(name=pod,uid=uid,namespace=ns,ownerReferences=child("ReplicaSet","rs","set")),
                             spec=dict(nodeName=seat["name"]),status=dict(hostIP=seat["ip"],podIP=addr,
                             conditions=[dict(type="Ready",status="True")])))
            endpoints.append(dict(conditions=dict(ready=True),nodeName=seat["name"],addresses=[addr],
                                  targetRef=dict(kind="Pod",namespace=ns,name=pod,uid=uid)))
        group=dict(metadata=dict(namespace=ns,ownerReferences=child("Service",name,"service")),endpoints=endpoints)
        resources={"pods":pods,"replicasets":[rs],"endpointslices.discovery.k8s.io":[group]}
        def call(_,kind,*args):
            return json.dumps(dict(items=resources[kind])).encode()
        self.assertTrue(public.rest_route(call,self.r,dep,svc,seats))
        endpoints[0]["targetRef"]["uid"]="replacement"
        with self.assertRaisesRegex(ValueError,"unexpected REST endpoint"):
            public.rest_route(call,self.r,dep,svc,seats)

    def test_worker_term_and_grant_are_bound(self):
        import worker_guard
        from unittest.mock import Mock
        config=dict(identity=public.v3_recovery.bind(self.r),control="/run/shop.sock",api="https://api.test",system="42")
        active=dict(target=config,control=config["control"],journal="term",protocol=2,head="head")
        files=Mock()
        files.access.return_value=dict(action="grant")
        with patch.object(worker_guard,"Files",return_value=files),patch("installer_host.trusted"), \
             patch("installer_host.file_sha",return_value="pin"),patch("worker_ledger.active",return_value=active), \
             patch.object(worker_guard,"observe") as observe,patch("os.close"):
            self.assertTrue(public.worker_proof(config,"term"))
            with self.assertRaisesRegex(ValueError,"unverified Worker"):
                public.worker_proof(config,"stale")
            files.access.return_value=dict(action="revoke")
            with self.assertRaisesRegex(ValueError,"unverified Worker"):
                public.worker_proof(config,"term")
            observe.assert_called_once_with(active,True)

    def test_guard_rechecks_before_publishing_haproxy(self):
        from installer_host import digest
        import starter_evolve
        layout=self.r["evolution"]["ha"]["identity"]
        nodes=[dict(layout["replicas"][0],role="mixed",ready=True),
               dict(layout["witness"],role="witness",ready=True)]
        request=dict(action="entryDeploy",uid=nodes[-1]["uid"])
        approval=dict(controller="proof",applications="apps",routes=digest({"rest":"address"}))
        binding=("https://api.test",(b"cert",b"private",b"rules"),approval)
        healthy=dict(phase="protected",automatic=True,synchronous=True,entry=dict(phase="available"))
        with patch.object(project_starter,"status",return_value=healthy), \
             patch.object(public.checkpoint,"snapshot",return_value=self.r), \
             patch.object(public.checkpoint,"runtime_preview") as preview, \
             patch.object(public,"load",return_value=binding), \
             patch.object(public,"verify",return_value="proof"), \
             patch.object(starter_evolve,"guard"),patch.object(starter_evolve,"live_witness"), \
             patch.object(entry,"managed",return_value=True), \
             patch.object(public,"applications",side_effect=["apps","changed","apps","apps"]), \
             patch.object(gateway,"upstreams",return_value={"rest":"address"}), \
             patch.object(gateway,"deploy") as tls,patch.object(entry,"deploy") as front:
            preview.return_value.__enter__.return_value.read.return_value=self.r
            with self.assertRaisesRegex(ValueError,"application binding changed"):
                project_starter.entry_deploy(self.args,None,nodes,request)
            self.assertEqual(front.call_count,1)
            self.assertTrue(front.call_args.kwargs["preview"])
            tls.assert_called_once_with(None,self.r,api_host="api.test",inputs=binding[1])
            self.assertTrue(project_starter.entry_deploy(self.args,None,nodes,request))
            front.assert_called_with(None,self.r,image="haproxy:3.0",port=18443,nlb=True,api_host="api.test")
