"""Dedicated pair migration: real approvals and receipts, isolated host probes."""
from contextlib import ExitStack, nullcontext
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import cluster_join as join
import installer_trust as trust
from installer_host import Stop, decode, digest, encode, file_sha


class Registration(unittest.TestCase):
    def setUp(self):
        self.args = SimpleNamespace(cluster="a"*36,operation="b"*32,namespace="sbi-shop",
                                    namespace_uid="ns",project="shop",server="10.0.0.1")
        self.peer = dict(name="node-b",ip="10.0.0.2",uid="c"*36)
        self.hosts = [dict(host="10.0.0."+str(index),user="root",port=22,role=role,
                           fingerprint="SHA256:"+role[0]*43) for index,role in ((2,"mixed"),(3,"witness"))]
        self.config = dict(cluster=self.args.cluster,operation=self.args.operation,
                           bundle="/opt/offline",digest="d"*64,hosts=[])
        self.uid = "12345678-aaaa-bbbb-cccc-123456789abc"
        self.meta = dict(namespace=self.args.namespace,name="shop-controller",uid=self.uid,
                         annotations={trust.pair.KEY:self.args.operation},resourceVersion="14")
        self.secret = dict(metadata=self.meta,type="Opaque",data=trust.pair._payload(dict(pending="node-b")))
        self.root = dict(evolution=dict(ha=dict(identity=dict(starterRole="mixed",witness=None,replicas=[self.peer]))))

    def test_no_adoption_by_name_or_changed_pending(self):
        call = Mock(return_value=encode(self.secret))
        self.assertEqual(trust.pending(call,self.args,"node-b",self.uid),"14")
        for uid in (None,"other"):
            with self.assertRaises(Stop):
                trust.pending(call,self.args,"node-b",uid)
        for delta in (dict(uid="other"),dict(namespace="other"),dict(deletionTimestamp="now"),dict(annotations={})):
            with patch.dict(self.meta,delta),self.assertRaises(Stop):
                trust.pending(Mock(return_value=encode(self.secret)),self.args,"node-b",self.uid)
        for value in (dict(pending="other"),dict(term=1),dict(pending="node-b",term=0)):
            with self.assertRaises(Stop):
                trust.pending(Mock(return_value=encode(dict(self.secret,data=trust.pair._payload(value)))),
                              self.args,"node-b",self.uid)

    def test_ssh_binding_and_witness_are_distinct(self):
        for field,value in (("host",self.peer["ip"]),("fingerprint",self.hosts[0]["fingerprint"]),
                            ("role","mixed"),("host",self.args.server)):
            with patch.dict(self.hosts[1],{field:value}),self.assertRaises(ValueError):
                trust.hosts(self.args,self.hosts,self.peer)
        run = Mock(return_value="a"*64+"\n"+"b"*32+"\n"+encode(trust.binding(self.args,"foreign")).decode())
        with self.assertRaises(Stop):
            trust.peer_probe(run,self.args,self.peer,self.uid)

    def test_probe_checks_long_mixed_hostname_and_shared_unit(self):
        peer = dict(self.peer,name="i"+"z"*28)
        code = "f"*64
        for state in ("shared","new"):
            run=Mock(return_value=code+"\n"+state)
            self.assertEqual(trust.peer_probe(run,self.args,peer,None),dict(code=code,reuse=state=="shared"))
            self.assertIn("cmp -s",run.call_args.args[0])
        uid = self.uid
        instance = "a"*32
        probe=Mock(return_value=code+"\n"+instance+"\n"+encode(trust.binding(self.args,uid)).decode())
        self.assertEqual(trust.peer_probe(probe,self.args,peer,uid),dict(code=code,instance=instance))
        stage=Mock()
        trust.pair.stage_peer(Mock(return_value=uid.encode()),stage,self.args,peer["name"],reuse_template=True)
        script=stage.call_args.args[0]
        self.assertIn('cmp -s sbi-starter-peer@.service "$unit"',script)
        self.assertNotIn("daemon-reload",script)
        self.assertNotIn('ln -T',script)

    def test_register_fresh(self):
        self.exercise(None)

    def test_register_verified_pending(self):
        self.exercise(self.uid)

    def test_register_fleet(self):
        self.exercise(None,fleet=True)

    def exercise(self,uid,fleet=False):
        with ExitStack() as stack:
            folder = Path(stack.enter_context(tempfile.TemporaryDirectory()))
            starter = folder/"starter"
            starter.mkdir(mode=0o700)
            original = folder/"binding.json"
            original.write_bytes(encode(self.config))
            host,files,service = Mock(),Mock(),Mock()
            files.lock.side_effect=lambda _:os.open(folder,os.O_RDONLY)
            files.home=folder
            (folder/"issuer").write_bytes(b"a"*32)
            service.layout = SimpleNamespace(root=folder,starter=starter)
            service.describe.return_value = dict(records={})
            active = dict(active=service.describe())
            event = dict(revision=22,action="grant")
            scope = dict(kit="/opt/kit",projectControl={},journal=digest(self.root),target=dict(identity={},system="1"),
                         inputs={str(original):file_sha(original)},baseRuntime=dict(automatic=False,journal=digest(self.root)))
            cfg = dict(hosts=self.hosts,pendingUID=uid,scope=digest(scope),primarySHA256="2"*64,peerSHA256="3"*64)
            if fleet:
                cfg.update(fleetSHA256="8"*64,peerSHA256=digest({"test":True}))
            profile = folder/"profile"
            profile.write_bytes(encode(cfg))
            cli = SimpleNamespace(pair_profile=profile,pair_sha256=file_sha(profile),manifest="4"*64,approve=None)
            current = dict(head="baseline")
            files.read_scope.return_value=scope
            files.access.return_value=event
            files.confirmed.return_value=active
            host.read.return_value=host.journal
            live = [uid]
            def stage(*args,**kwargs):
                live[0]=self.uid
                return trust.binding(self.args,self.uid)
            def mock(name,**kwargs):
                return stack.enter_context(patch(name,**kwargs))
            for name in ("installer_trust.trusted","worker_ledger.trusted"):
                mock(name,side_effect=lambda path,**kw:path)
            mock("installer_worker.release_lease",side_effect=lambda h:nullcontext())
            mock("installer_worker.verify")
            mock("worker_release.registered",return_value=(scope,event,active,service,None,current))
            mock("worker_guard.check_inputs")
            mock("installer_units.idle_guard")
            mock("worker_guard.validate",return_value=(None,self.root,None))
            mock("worker_ledger.active",return_value=current)
            mock("installer_trust.primary",return_value=cfg["primarySHA256"])
            mock("cluster_join.ssh.scan",return_value=(self.hosts[1]["fingerprint"],None))
            mock("cluster_join.ssh.connect",side_effect=lambda *a:nullcontext(Mock()))
            mock("installer_trust.peer_probe",return_value=dict(code=cfg["peerSHA256"],reuse=False))
            if fleet:
                local=mock("installer_fleet.primary",return_value=cfg["primarySHA256"])
                mock("installer_fleet.payload",return_value={"test":True})
                def remote(run,args,node,package,uid,**kw):
                    if kw:
                        return dict(code=cfg["peerSHA256"],staged=True)
                    return dict(code=cfg["peerSHA256"],shared=None)
                probe=mock("installer_fleet.peer",side_effect=remote)
            staged=mock("starter_controller.stage_peer",side_effect=stage)
            call=lambda *a:encode(self.secret) if live[0] else b""
            mock("worker_guard.project",side_effect=lambda *a,**k:nullcontext((self.args,call,self.root,self.root["evolution"]["ha"])))
            def run():
                return trust.register(host,files,cli,"unused-key")
            plan=run()
            self.assertFalse(plan["registered"])
            self.assertEqual(list(starter.iterdir()),[])
            cli.approve=plan["approval"]
            with patch.dict(event,revision=23),self.assertRaises(Stop):
                run()
            staged.assert_not_called()
            if fleet:
                self.assertFalse(any(c.kwargs.get("install_pin") or c.kwargs.get("install") for c in local.call_args_list+probe.call_args_list))
                with patch("installer_fleet.primary",return_value="0"*64),self.assertRaises(Stop):
                    run()
                staged.assert_not_called()
            self.assertTrue(run()["registered"])
            if fleet:
                self.assertTrue(staged.call_args.kwargs["dedicated"])
                self.assertEqual(sum(bool(c.kwargs.get("install_pin")) for c in local.call_args_list),1)
            self.assertEqual(staged.call_count,int(uid is None))
            self.assertEqual(original.read_bytes(),encode(self.config))
            self.assertEqual(event,dict(revision=22,action="grant"))
            path=starter/trust.NAME
            receipt=path.read_bytes()
            self.assertNotIn(b"unused-key",receipt)
            with self.assertRaises(Stop):
                run()
            self.assertEqual(path.read_bytes(),receipt)
            mock("cluster_join.STARTER_STATE",new=starter)
            mock("cluster_join.TRUST",new=Path("/run/sbi-starter-trust.json"))
            mock("worker_guard.Files",return_value=files)
            config=trust.load(self.args,self.config)
            rec=config["registration"]
            trust.admission(self.args,rec)
            service.args=self.args
            joined=dict(self.root,pairedController=rec["controller"])
            def transition():
                trust.verify_transition(service,scope,active,joined,dict(ip="10.0.0.3"),required=True)
            transition()
            for name in ("hosts.json","controller-"+self.args.operation+".json"):
                (starter/name).touch()
                with self.assertRaises(Stop):
                    transition()
                (starter/name).unlink()
            with self.assertRaises(Stop):
                trust.verify_transition(service,scope,active,joined,dict(ip="10.0.0.8"))
            join._authorized(self.args,config,self.hosts[1],config["digest"])
            with self.assertRaises(ValueError):
                join._authorized(self.args,config,self.hosts[0],config["digest"])
            with patch.dict(current,head="changed"),self.assertRaises(Stop):
                trust.admission(self.args,rec)
            row=decode(receipt)
            row["record"]["hosts"][1]["host"]="10.0.0.9"
            path.write_bytes(encode(row))
            with self.assertRaises(Stop):
                trust.load(self.args,self.config)
