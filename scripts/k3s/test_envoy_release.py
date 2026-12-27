import copy
import json
import os
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock,patch

import envoy_release as release
import runtime_catalog
import standard_envoy as envoy
import standard_gateway as gateway


def fixture():
    values={k:release.data({"tls.crt":b"fixture-cert","tls.key":b"fixture-key"}) for k in ("a","b")}
    return dict(sources=values,host="shop.test",addresses={
        k:"10.0.0.21:"+str(port) for k,port in gateway.ROUTES.items()},
        keys=["test.sig."+k*43 for k in "ab"],mapped=None,cache=None)


class EnvoyTests(unittest.TestCase):
    def test_offline_config_and_validation_pod_have_no_host_listener(self):
        first,record,configs=release.candidate(fixture(),envoy.budget())
        custom,_,candidate=release.candidate(fixture(),envoy.budget(520,210))
        self.assertNotEqual(custom,first)
        self.assertNotIn("fixture-key",json.dumps(record))
        config=json.loads(release.base64.b64decode(candidate["a"]["envoy.json"]))
        self.assertNotIn("admin",config)
        listener,=config["static_resources"]["listeners"]
        chain,=listener["filter_chains"]
        manager=chain["filters"][0]["typed_config"]
        routes=manager["route_config"]["virtual_hosts"][0]["routes"]
        route,=[r["route"] for r in routes if r["match"].get("prefix")=="/functions/v1/"]
        self.assertEqual((route["timeout"],route["idle_timeout"]),("520s","210s"))
        self.assertFalse(any("retry_policy" in r.get("route",{}) for r in routes))
        for pair in ((409,160),(410,159),(411,412),(3601,160),(410,True)):
            with self.subTest(pair=pair),self.assertRaises(ValueError):
                envoy.budget(*pair)
        obj=release.validator(dict(operation="a"*32,namespace="ns"),dict(name="a",ip="10.0.0.2"),"a",first)
        c,=obj["spec"]["containers"]
        self.assertFalse(obj["spec"]["automountServiceAccountToken"])
        self.assertNotIn("ports",c)
        self.assertEqual(c["command"][-2:],["--mode","validate"])
        self.assertEqual(c["imagePullPolicy"],"Never")
        self.assertNotIn(configs["a"]["tls.key"],json.dumps(obj))

    def test_rollback_requires_original_image_and_envoy_manifest(self):
        ref="docker.io/library/nginx@sha256:"+"1"*64
        names=["docker.io/library/nginx:alpine",ref]
        node=dict(status=dict(images=[dict(names=names)]))
        self.assertEqual(release.image_set(node),ref)
        names.append(ref[:-1]+"2")
        with self.assertRaises(ValueError):
            release.image_set(node)
        pin=runtime_catalog.pin(runtime_catalog.catalog()[0],"linux/arm64",envoy.IMAGE)
        with self.assertRaises(ValueError):
            release.check_image(dict(imageID=pin["config"]),"new",pin,ref)
        with self.assertRaises(ValueError):
            release.check_image(dict(imageID=ref+"x"),"nginx",pin,ref)
        release.check_image(dict(imageID="docker.io/"+envoy.IMAGE.split(":")[0]+"@"+pin["manifest"]),
                            "new",pin,ref)

    @unittest.skipUnless(os.environ.get("SBI_ENVOY_VALIDATE")=="1","local cached Envoy only")
    def test_real_image_parses_custom_gateway(self):
        with TemporaryDirectory() as tmp:
            folder=Path(tmp).resolve()/"cfg"
            folder.mkdir(mode=0o755)
            subprocess.run(["openssl","req","-x509","-newkey","rsa:2048","-nodes","-days","1",
                            "-subj","/CN=shop.test","-keyout","tls.key","-out","tls.crt"],
                           cwd=folder,stderr=subprocess.DEVNULL,check=True)
            _,_,files=release.candidate(fixture(),envoy.budget(520,210))
            (folder/"envoy.json").write_bytes(release.base64.b64decode(files["a"]["envoy.json"]))
            folder.chmod(0o755)
            for f in folder.iterdir():
                f.chmod(0o444)
            pod=release.validator(dict(operation="a"*32,namespace="ns"),dict(name="a",ip="10.0.0.2"),"a","f"*64)
            c,=pod["spec"]["containers"]
            inspected=json.loads(subprocess.check_output(["docker","image","inspect",c["image"]]))[0]
            pin=runtime_catalog.pin(runtime_catalog.catalog()[0],"linux/"+inspected["Architecture"],c["image"])
            self.assertIn(inspected["Id"],pin.values())
            subprocess.run(["docker","run","--rm","--pull=never","--network=none","--read-only",
                            "--cap-drop=ALL","--security-opt=no-new-privileges","--user=101:101",
                            "--mount","type=bind,src="+str(folder)+",dst=/cfg,readonly",
                            "--entrypoint",c["command"][0],inspected["Id"],*c["command"][1:]],
                           check=True,timeout=30)


class GatewaySwitch(unittest.TestCase):
    def setUp(self):
        g=self.manager=release.Gateways.__new__(release.Gateways)
        self.root=g.root=dict(namespace="demo",operation="o")
        self.saved=[]
        self.order=[]
        self.live={}
        g.check=Mock()
        g.fronts=Mock()
        g.verify_secret=Mock()
        g.call=Mock()
        g.desired=lambda slot,rev:dict(slot=slot,version=rev)
        for slot in release.SLOTS:
            self.live[slot]=dict(metadata=dict(name=slot,namespace="demo",uid=slot,resourceVersion="1",
                labels={},annotations={release.entry.OWNER:"o"},generation=1),
                spec=dict(template=g.desired(slot,"nginx")))
        g.dep=lambda slot:copy.deepcopy(self.live[slot])
        g.verify_spec=lambda slot,dep:self.assertEqual(release.snapshot_dep(dep),g.state["slots"][slot])
        g.healthy=lambda slot:self.live[slot]["spec"]["template"]["version"]
        g.state=dict(active="nginx",phase="staged",staged="new",
                     slots={k:release.snapshot_dep(v) for k,v in self.live.items()})
        g.approved={k:"nginx" for k in self.live}
        g.wanted={k:dict(template=g.desired(k,"new")) for k in self.live}
        self.save=lambda:self.saved.append(copy.deepcopy(g.state))
        def apply(call,deploy,template,dry=False):
            slot=deploy["metadata"]["name"]
            result=copy.deepcopy(deploy)
            result["metadata"]["generation"]+=1
            result["spec"]["template"]=template
            if not dry:
                result["metadata"]["resourceVersion"]=str(int(deploy["metadata"]["resourceVersion"])+1)
                self.order.append((slot,template["version"]))
                self.live[slot]=result
            return result
        p=patch.object(release,"patch",side_effect=apply)
        p.start()
        self.addCleanup(p.stop)
        p=patch.object(release,"healthy_entry")
        p.start()
        self.addCleanup(p.stop)

    def test_switch_confirm_then_rollback_in_reverse(self):
        g=self.manager
        g.switch("switch","new",self.save)
        self.assertEqual(g.state["active"],"new")
        self.assertEqual(g.state["previous"],"nginx")
        self.assertNotIn("pending",g.state)
        g.wanted={k:dict(template=g.desired(k,"nginx")) for k in self.live}
        g.switch("rollback","nginx",self.save)
        self.assertEqual(self.order,[("b","new"),("a","new"),("a","nginx"),("b","nginx")])
        self.assertEqual(g.state["active"],"nginx")

    def test_failed_second_slot_only_reverts_confirmed_steps(self):
        g=self.manager
        g.call.side_effect=[None,TimeoutError(),None,None]
        self.assertEqual(g.switch("switch","new",self.save),"verified")
        self.assertEqual(self.order,[("b","new"),("a","new"),("a","nginx"),("b","nginx")])
        self.assertEqual(g.state["phase"],"reverted")
        self.assertEqual(g.state["active"],"nginx")

    def test_unchanged_version_is_not_an_acknowledgement(self):
        original=release.patch.side_effect
        def unchanged(call,dep,template,dry=False):
            reply=original(call,dep,template,dry)
            reply["metadata"]["resourceVersion"]=dep["metadata"]["resourceVersion"]
            return reply
        release.patch.side_effect=unchanged
        with self.assertRaisesRegex(ValueError,"patch response"):
            self.manager.switch("switch","new",self.save)
        self.assertEqual(self.order,[("b","new")])
        self.assertEqual(self.saved[-1]["pending"]["sending"]["slot"],"b")

    def test_lost_ack_never_replays_patch(self):
        g=self.manager
        original=release.patch.side_effect
        def unknown(call,dep,template,dry=False):
            result=original(call,dep,template,dry)
            if not dry:
                raise TimeoutError("unacknowledged")
            return result
        release.patch.side_effect=unknown
        with self.assertRaises(TimeoutError):
            g.switch("switch","new",self.save)
        with self.assertRaisesRegex(ValueError,"unacknowledged"):
            g.undo(self.save)
        self.assertEqual(self.order,[("b","new")])
        self.assertEqual(self.saved[-1]["pending"]["sending"]["slot"],"b")

    def test_interrupted_rollout_can_undo_acknowledged_version(self):
        g=self.manager
        g.call.side_effect=[OSError("interrupted"),None]
        with self.assertRaises(OSError):
            g.switch("switch","new",self.save)
        g.switch("rollback","nginx",self.save)
        self.assertEqual(self.order,[("b","new"),("b","nginx")])
        self.assertEqual(g.state["phase"],"reverted")

    def test_foreign_edit_blocks_all_further_writes(self):
        g=self.manager
        def intruder(*a,**kw):
            self.live["b"]["metadata"]["uid"]="other"
            raise TimeoutError()
        g.call.side_effect=intruder
        g.verify_spec=lambda slot,dep:release.require(release.snapshot_dep(dep)==g.state["slots"][slot],"changed")
        with self.assertRaisesRegex(ValueError,"changed"):
            g.switch("switch","new",self.save)
        self.assertEqual(self.order,[("b","new")])

    def test_real_kubectl_error_needs_same_unhealthy_revision(self):
        g=self.manager
        self.live["b"]["spec"]["replicas"]=1
        g.state["slots"]["b"]=release.snapshot_dep(self.live["b"])
        g.wanted["b"]["replicas"]=1
        g.call.side_effect=[ValueError("rollout timeout"),None]
        self.assertEqual(g.switch("switch","new",self.save),"verified")
        self.assertEqual(self.order,[("b","new"),("b","nginx")])

    def test_validator_recovery_requires_own_completed_receipt(self):
        g=self.manager
        g.nodes={"b":dict(name="b",ip="10.0.0.2")}
        rev="c"*64
        record=dict(validated={"b":"old"},validators={"b":"old"})
        g.state["revisions"]={rev:record}
        with patch.object(release.gateway,"owned",return_value={"metadata":{"uid":"replaced"}}) as read:
            with self.assertRaisesRegex(ValueError,"replaced"):
                g.validate("b",rev,self.save)
            read.return_value=None
            g.validate("b",rev,self.save)
        self.assertEqual(record,dict(validated={"b":"old"},validators={}))
        g.call.assert_not_called()
