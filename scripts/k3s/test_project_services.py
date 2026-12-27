import copy
import json
import unittest
from unittest.mock import Mock, patch

import project_services as release
import standard_images
import worker_bundle


def deployment(key, version=0):
    name = release.role(key)
    image = release.PAIRS[name][version]
    app = dict(name=name,image=image,imagePullPolicy="Never")
    pod = dict(containers=[app])
    if key == "realtime":
        app.update(command=["sh","-ec",release.BOOT[version]],env=[dict(name="DB_SSL",value="true")])
    if name == "postgres" and key != "postgres":
        pod.update(initContainers=[dict(name="prepare",image=image,imagePullPolicy="Never")])
    return dict(metadata=dict(name=key,uid=key,namespace="shop",annotations={},generation=1,resourceVersion="1"),
                spec=dict(strategy=dict(type="Recreate"),replicas=1,template=dict(metadata={},spec=pod)))


class ServiceRelease(unittest.TestCase):
    def test_fixed_builds_only(self):
        for key,pair in release.PAIRS.items():
            with self.assertRaises(ValueError):
                release.edits(deployment(key),key,pair[1]+"-custom")
            obj = deployment(key)
            release.pod(obj)["containers"][0]["imagePullPolicy"] = "Always"
            with self.assertRaises(ValueError):
                release.edits(obj,key,pair[1])

    def test_standby_bootstrap_and_tls(self):
        target = release.PAIRS["postgres"][1]
        self.assertEqual([op["value"] for op in release.edits(deployment("standby"),"standby",target)],
                         [target,target])
        obj = deployment("realtime")
        target = release.PAIRS["realtime"][1]
        self.assertIn("ssl_enforced",release.edits(obj,"realtime",target)[1]["value"])
        release.pod(obj)["containers"][0]["env"][0]["value"] = "false"
        with self.assertRaises(ValueError):
            release.edits(obj,"realtime",target)

    def test_require_local_rollback_image(self):
        source,target = release.PAIRS["auth"]
        catalog = release.runtime_catalog
        images = catalog.catalog()[0]["platforms"]["linux/arm64"]
        def row(tag):
            name = catalog.canonical(tag)
            return dict(names=[name,name.split(":")[0]+"@"+images[tag]["index"]])
        node = dict(metadata=dict(name="node",uid="u"),
                    status=dict(nodeInfo=dict(operatingSystem="linux",architecture="arm64"),
                                conditions=[dict(type="Ready",status="True")],images=[row(target)]))
        def call(*args):
            return json.dumps(dict(items=[node]))
        def check():
            return release.available(call,{"auth":deployment("auth")},{"auth":target})
        with self.assertRaises(ValueError):
            check()
        node["status"]["images"].append(row(source))
        check()
        node["status"]["images"][0]["names"][1] += "0"
        with self.assertRaises(ValueError):
            check()

    def test_release_excludes_placement_and_backup(self):
        import checkpoint
        import tempfile
        with tempfile.TemporaryDirectory() as path:
            with checkpoint.locked(path) as journal:
                state = dict(evolution=dict(ha=dict(identity=dict(starterRole="mixed"))))
                journal.write(state)
                with self.assertRaises(ValueError), checkpoint.runtime_reader(path):
                    self.fail()
            with checkpoint.runtime_reader(path):
                with self.assertRaises(ValueError), checkpoint.locked(path):
                    self.fail()
            with checkpoint.locked(path) as journal:
                journal.write(dict(state,runtimeRelease=dict(phase="applying")))
            with self.assertRaises(ValueError), checkpoint.runtime_reader(path):
                self.fail()

    def test_standard_mixed_bundle_includes_only_available_upgrade_images(self):
        tags = standard_images.required_images({}) | standard_images.SERVICE_BUILDS
        self.assertTrue(standard_images.SERVICE_BUILDS <= worker_bundle.select("mixed",tags))
        self.assertFalse(standard_images.SERVICE_BUILDS & worker_bundle.select("witness",tags))
        old = standard_images.required_images({})
        self.assertEqual(old,worker_bundle.select("mixed",old))

    def test_no_writes_on_preview_drift_or_incomplete_journal(self):
        objects = {k:deployment(k) for k in ("standby",*release.PAIRS)}
        journal,call = Mock(),Mock()
        journal.read.return_value = {}
        with patch.object(release,"inspect",return_value=({},objects)), \
             patch.object(release,"fingerprint",return_value="before"), \
             patch.object(release.v3_backup,"backup") as backup:
            for state in (None,"blocked","applying","complete"):
                if state:
                    journal.read.return_value = dict(runtimeRelease=dict(phase=state,after="changed"))
                for op in ("services","rollback"):
                    with self.assertRaises(ValueError):
                        release.guard(None,call,(),dict(action="lifecycleDeploy",operation=op,proof="stale"),journal)
            backup.assert_not_called()
            journal.write.assert_not_called()
            call.assert_not_called()

    def test_compensation_refuses_replaced_or_edited_workloads(self):
        before = {"auth":deployment("auth")}
        after = deployment("auth",1)
        with patch.object(release,"verify_db"), patch.object(release,"voters"), \
             patch.object(release.v3_evolve,"source_binding",return_value={}), \
             patch.object(release.v3_evolve,"_get") as get, patch.object(release.life,"_patch") as write:
            for field,value in (("generation",3),("uid","other"),("annotations",{"changed":"yes"})):
                live = copy.deepcopy(after)
                live["metadata"][field] = value
                get.return_value = live
                with self.assertRaises(ValueError):
                    release.undo(None,dict(identity={},operation="x"),before,
                                 [("auth",before["auth"],after)],dict(singleBinding={}))
            write.assert_not_called()

    def test_wrong_identity_never_proceeds_to_backup(self):
        r = dict(database=dict(failover=dict(primary="shop-pg"),replication=dict(identity=dict(system="1"))))
        with patch.object(release.v3_recovery,"check",side_effect=ValueError), patch.object(release.core_pg,"sql") as sql:
            with self.assertRaises(ValueError):
                release.verify_db(None,r)
            sql.assert_not_called()

    def test_writer_only_and_reverse_hold_realtime_until_both_acks(self):
        for change_realtime in (True,False):
            start={k:deployment(k) for k in ("postgres","realtime")}
            next_version={"postgres":deployment("postgres",1)}
            if change_realtime:
                next_version["realtime"]=deployment("realtime",1)
            live=copy.deepcopy(start)
            acknowledgements=[]

            def patch_spec(call,obj,ops):
                key=obj["metadata"]["name"]
                self.assertEqual(obj,live[key])
                if key=="postgres":
                    self.assertEqual(live["realtime"]["spec"]["replicas"],0)
                result=copy.deepcopy(obj)
                for op in ops:
                    part=result
                    *keys,last=op["path"].strip("/").split("/")
                    for k in keys:
                        part=part[int(k) if isinstance(part,list) else k]
                    part[int(last) if isinstance(part,list) else last]=op["value"]
                result["metadata"]["generation"]+=1
                result["metadata"]["resourceVersion"]=str(result["metadata"]["generation"])
                live[key]=result
                return result
            for key,wanted in release.sequence(start,next_version):
                before=live[key]
                after=patch_spec(None,before,release.workload_edits(before,key,wanted))
                self.assertEqual(release.signature(after),release.signature(wanted))
                acknowledgements.append((key,before,after))
            self.assertEqual([k for k,_,_ in acknowledgements],["realtime","postgres","realtime"])
            with patch.object(release,"verify_db"), patch.object(release,"voters"), \
                 patch.object(release.v3_evolve,"source_binding",return_value={}), \
                 patch.object(release.v3_evolve,"_get",side_effect=lambda c,r,n:live[n.split("/")[1]]), \
                 patch.object(release.life,"_patch",side_effect=patch_spec), \
                 patch("realtime_pair.before_writer_restart") as drain, patch("realtime_pair.empty") as empty:
                release.undo(Mock(),{},start,acknowledgements,dict(singleBinding={}))
                drain.assert_called_once()
                self.assertEqual(empty.call_count,3)
            self.assertEqual(live["realtime"]["metadata"]["generation"],5)
            self.assertEqual({k:o["spec"] for k,o in start.items()},{k:o["spec"] for k,o in live.items()})

    def test_realtime_restart_invalidates_health_window(self):
        app = deployment("realtime")
        app["spec"]["selector"] = dict(matchLabels={"app":"realtime"})
        app["status"] = dict(observedGeneration=1,replicas=1,updatedReplicas=1,availableReplicas=1,readyReplicas=1)
        def sample(n):
            return [dict(metadata=dict(uid="pod"),status=dict(conditions=[dict(type="Ready",status="True")],
                         containerStatuses=[dict(containerID=str(n),restartCount=n)]))]
        with patch.object(release.time,"sleep"), patch.object(release.v3_apps,"wait_tenant"), \
             patch.object(release.v3_evolve,"_get",return_value=app), \
             patch.object(release.topology,"_items",side_effect=[sample(0),sample(0),sample(1)]):
            with self.assertRaisesRegex(ValueError,"restarted"):
                release.stable_tenant(None,dict(name="shop"))


class ReleaseFailureBoundaries(unittest.TestCase):
    def test_receipt_on_disk_failure_or_lost_patch_reply(self):
        from types import SimpleNamespace
        from contextlib import ExitStack
        objects = {k:deployment(k) for k in ("standby",*release.PAIRS)}
        record = dict(name="shop",identity={},operation="shop",database=dict(failover=dict(primary="shop-pg")))
        journal = Mock()
        state = {}
        journal.read.return_value = state
        call = Mock()
        def patch_image(call,obj,ops,dry=False):
            if dry and ops==[dict(op="replace",path="/spec/replicas",value=0)]:
                return dict(obj,spec=dict(obj["spec"],replicas=0))
            result = deployment(obj["metadata"]["name"],1)
            result["metadata"]["generation"] = 2
            if not dry:
                objects[obj["metadata"]["name"]] = result
                raise TimeoutError("PATCH acknowledgement lost")
            return result
        with ExitStack() as stack:
            def stub(module,name,**kw):
                return stack.enter_context(patch.object(module,name,**kw))
            stub(release,"inspect",return_value=(record,dict(objects)))
            stub(release,"fingerprint",return_value="before")
            stub(release,"available",return_value=dict(catalog="reviewed"))
            stub(release,"running",return_value={})
            stack.enter_context(patch("realtime_pair.before_writer_restart"))
            stub(release.life,"_patch",side_effect=patch_image)
            stub(release.life,"_current",side_effect=lambda c,o:o)
            stub(release.topology,"_items",return_value=[])
            stub(release,"verify_db")
            stub(release,"voters")
            stub(release.v3_evolve,"source_binding",return_value="binding")
            stub(release.v3_evolve,"_get",side_effect=lambda c,r,n:objects[n.split("/")[1]])
            backup = stub(release.v3_backup,"backup",return_value=dict(sha256="verified"))
            state["singleBinding"]="binding"
            req = dict(action="lifecycleCheck",operation="services")
            args = SimpleNamespace()
            plan = release.guard(args,call,(),req,journal)
            req.update(action="lifecycleDeploy",proof=plan["proof"])
            call.side_effect = OSError("disk full")
            with self.assertRaises(OSError):
                release.guard(args,call,(),req,journal)
            backup.assert_not_called()
            journal.write.assert_not_called()
            call.side_effect = None
            with self.assertRaises(release.ReleaseFailure) as failure:
                release.guard(args,call,(),req,journal)
            self.assertEqual(failure.exception.compensation,"blocked")
            self.assertEqual(state["runtimeRelease"]["phase"],"blocked")
            self.assertEqual(state["runtimeRelease"]["steps"],[])
            self.assertEqual(state["runtimeRelease"]["sending"]["uid"],"standby")
            self.assertEqual(state["runtimeRelease"]["sending"]["resourceVersion"],"1")
            self.assertEqual(release.image(objects["standby"]),release.PAIRS["postgres"][1])
            backup.assert_called_once()

    def test_init_identity_and_restart_are_bound(self):
        import runtime_catalog as catalog
        tag = release.PAIRS["postgres"][0]
        pin = catalog.pin(catalog.catalog()[0],"linux/arm64",tag)
        evidence = dict(nodes={"seat":dict(images={tag:pin})})
        obj = deployment("standby")
        obj["spec"]["selector"] = dict(matchLabels={"role":"standby"})
        spec = dict(release.pod(obj),nodeName="seat")
        def status(name):
            return dict(name=name,imageID=pin["config"],containerID=name,restartCount=0)
        init = status("prepare")
        pod = dict(metadata=dict(uid="id",labels={"role":"standby"}),spec=spec,
                   status=dict(conditions=[dict(type="Ready",status="True")],
                               containerStatuses=[status("postgres")],initContainerStatuses=[init]))
        first = catalog.running(evidence,obj,[pod])
        init["restartCount"] += 1
        self.assertNotEqual(first,catalog.running(evidence,obj,[pod]))
        init["imageID"] = "sha256:"+"0"*64
        with self.assertRaises(ValueError):
            catalog.running(evidence,obj,[pod])


class ScalingRelease(unittest.TestCase):
    def setUp(self):
        from types import SimpleNamespace
        sc = release.scaling
        args = SimpleNamespace(namespace="lab",operation="a"*32)
        self.apps,self.pair = {},[]
        for k in sc.ROLES:
            name = "shop-"+k
            uid = name+"-uid"
            self.apps[k] = dict(metadata=dict(name=name,namespace="lab",uid=uid,
                annotations={sc.cluster_join.OWNER:args.operation}),spec=dict(replicas=1))
            obj = sc._manifest(args,name,uid,sc.DEFAULT)
            obj["metadata"].update(uid=name,resourceVersion="10")
            for rule in obj["spec"]["behavior"].values():
                rule["selectPolicy"]="Max"
            self.pair.append(obj)

    def test_reject_incomplete_replaced_and_competing_controllers(self):
        for bad in (self.pair[:1],self.pair+self.pair,copy.deepcopy(self.pair)):
            if len(bad)==2:
                bad[0]["metadata"]["annotations"][release.scaling.TARGET]="replacement"
            with self.assertRaises(ValueError):
                release.controllers(Mock(return_value=json.dumps(dict(items=bad))),self.apps)

    def test_status_cycle_and_resume_cas(self):
        state = copy.deepcopy(self.pair[0])
        original = copy.deepcopy(state)
        def call(verb,ref,*args,body):
            self.assertEqual((verb,ref),("patch","horizontalpodautoscaler/shop-rest"))
            uid,rv,spec,edit = json.loads(body)
            self.assertEqual([p["op"] for p in (uid,rv,spec)],["test"]*3)
            self.assertEqual([p["value"] for p in (uid,rv,spec)],
                             ["shop-rest",state["metadata"]["resourceVersion"],state["spec"]])
            state["spec"]["behavior"]=edit["value"]
            state["metadata"]["resourceVersion"]=str(int(rv["value"])+1)
            return json.dumps(state)
        frozen=release.set_behavior(call,original,release.paused(original))
        self.assertTrue(all(rule["selectPolicy"]=="Disabled" for rule in frozen["spec"]["behavior"].values()))
        state["metadata"]["resourceVersion"]="22"
        self.assertEqual(release.hpa_proof({"rest":state}),release.hpa_proof({"rest":frozen}))
        resumed=release.set_behavior(call,copy.deepcopy(state),original["spec"]["behavior"])
        self.assertEqual(resumed["spec"],original["spec"])
        for k,v in (("uid","changed"),("labels",dict(other="project"))):
            changed=copy.deepcopy(resumed)
            changed["metadata"][k]=v
            self.assertNotEqual(release.hpa_proof({"rest":resumed}),release.hpa_proof({"rest":changed}))

    def test_witness_must_be_live_and_no_controller_bypass(self):
        with patch.object(release.starter_evolve,"guard") as membership, \
             patch.object(release.starter_evolve,"live_witness",side_effect=ValueError("stale")):
            with self.assertRaisesRegex(ValueError,"stale"):
                release.voters(None,dict(identity=dict(starterRole="mixed",witness={"uid":"w"}),operation="op"))
            self.assertFalse(membership.call_args.kwargs["allow_pair"])

    def test_stateless_update_preserves_pair_and_user_environment(self):
        from types import SimpleNamespace
        from test_project_lifecycle import Lifecycle
        fixture=Lifecycle()
        fixture.setUp()
        pair={}
        for role in release.scaling.ROLES:
            name="shop-"+role
            dep=fixture.apps["deployment/"+name]
            ref=release.scaling._manifest(fixture.args,name,dep["metadata"]["uid"],release.scaling.DEFAULT)
            ref["metadata"].update(uid="hpa-"+role,resourceVersion="1")
            for rule in ref["spec"]["behavior"].values():
                rule["selectPolicy"]="Max"
            pair[name]=ref
        original=copy.deepcopy(pair)
        images=release.runtime_catalog.catalog()[0]["platforms"]["linux/arm64"]
        builds=release.life.workloads.APP_PAIRS
        tags=[tag for versions in builds.values() for tag in versions]
        def row(tag):
            name=release.runtime_catalog.canonical(tag)
            return dict(names=[name,name.rsplit(":",1)[0]+"@"+images[tag]["manifest"]])
        for role,versions in builds.items():
            dep=fixture.apps["deployment/shop-"+role]
            dep["spec"]["selector"]=dict(matchLabels={"app":role})
            release.pod(dep)["nodeName"]="node"
            release.pod(dep)["containers"][0].update(image=versions[0],imagePullPolicy="Never")
        rest=copy.deepcopy(release.pod(fixture.apps["deployment/shop-rest"])["containers"][0])
        fixture.items["nodes"]=[dict(metadata=dict(name="node",uid="host"),spec={},status=dict(
            nodeInfo=dict(operatingSystem="linux",architecture="arm64"),
            conditions=[dict(type="Ready",status="True")],images=[row(t) for t in tags]))]
        def pods():
            for role in builds:
                dep=fixture.apps["deployment/shop-"+role]
                tag=release.image(dep)
                for i in range(2):
                    yield dict(metadata=dict(labels={"app":role},uid=role+str(i)),
                        spec=release.pod(dep),status=dict(conditions=[dict(type="Ready",status="True")],
                        containerStatuses=[dict(name=role,containerID=role+str(i),restartCount=0,
                            imageID=row(tag)["names"][1])]))
        def call(verb,ref,*args,body=None):
            if verb=="get":
                if ref=="pods":
                    return json.dumps(dict(items=list(pods())))
                if ref=="horizontalpodautoscalers.autoscaling":
                    return json.dumps(dict(items=list(pair.values())))
                return fixture.call(verb,ref,*args)
            if verb=="rollout":
                return
            self.assertEqual(verb,"patch")
            ops=json.loads(body)
            if ref.startswith("horizontalpodautoscaler/"):
                live=pair[ref.split("/")[1]]
                self.assertEqual(ops[2]["value"],live["spec"])
                self.assertEqual(ops[1]["value"],live["metadata"]["resourceVersion"])
                after=copy.deepcopy(live)
                after["spec"]["behavior"]=ops[-1]["value"]
                if "--dry-run=server" not in args:
                    after["metadata"]["resourceVersion"]=str(int(live["metadata"]["resourceVersion"])+1)
                    live.update(after)
                return json.dumps(after)
            after=copy.deepcopy(fixture.apps[ref])
            release.pod(after)["containers"][0]["image"]=ops[-1]["value"]
            if "--dry-run=server" not in args:
                self.assertTrue(all(rule["selectPolicy"]=="Disabled" for h in pair.values()
                                    for rule in h["spec"]["behavior"].values()))
                after["metadata"]["generation"]+=1
                after["metadata"]["resourceVersion"]=str(after["metadata"]["generation"])
                after["status"]["observedGeneration"]=after["metadata"]["generation"]
                fixture.apps[ref]=after
            return json.dumps(after)
        state={"installed":True,"identity":{"single":True}}
        def save(record):
            state.clear()
            state.update(copy.deepcopy(record))
        journal=SimpleNamespace(read=lambda:copy.deepcopy(state),write=Mock(side_effect=save))
        lease=Mock(pin={"epoch":"epoch"})
        def invoke(action,operation="update",**kw):
            return release.update_apps(fixture.args,call,fixture.identity,
                                       dict(action=action,operation=operation,**kw),journal,lease=lease)
        with patch.object(release,"app_binding",return_value="binding"):
            plan=invoke("lifecycleCheck")
            journal.write.assert_not_called()
            missing=fixture.items["nodes"][0]["status"]["images"].pop()
            with self.assertRaises(ValueError):
                invoke("lifecycleDeploy",proof=plan["proof"])
            journal.write.assert_not_called()
            fixture.items["nodes"][0]["status"]["images"].append(missing)
            invoke("lifecycleDeploy",proof=plan["proof"])
            self.assertEqual(state["runtimeApps"]["phase"],"complete")
            rollback=invoke("lifecycleCheck","appsRollback")
            self.assertEqual(list(rollback["updates"]),["functions","rest"])
            env=release.pod(fixture.apps["deployment/shop-rest"])["containers"][0]["env"]
            env.append(dict(name="FOREIGN",value="edit"))
            with self.assertRaises(ValueError):
                invoke("lifecycleDeploy","appsRollback",proof=rollback["proof"])
            env.pop()
            invoke("lifecycleDeploy","appsRollback",proof=rollback["proof"])
            self.assertEqual(state["runtimeApps"]["phase"],"reverted")
            for role,versions in builds.items():
                self.assertEqual(release.image(fixture.apps["deployment/shop-"+role]),versions[0])
        for name,h in pair.items():
            self.assertEqual(h["metadata"]["uid"],original[name]["metadata"]["uid"])
            self.assertEqual(h["spec"],original[name]["spec"])
        self.assertEqual(release.pod(fixture.apps["deployment/shop-rest"])["containers"][0]["env"],rest["env"])
        journal.write.assert_called_with(state)

    def test_mid_pause_conflict_stops_before_second_write(self):
        original=release.controllers(Mock(return_value=json.dumps(dict(items=self.pair))),self.apps)
        active=dict(original)
        record=dict(phase="applying",autoscalers=release.scaling_receipt(original))
        changed=copy.deepcopy(self.pair[0])
        changed["spec"]["behavior"]=release.paused(changed)
        review=Mock(side_effect=[original,ValueError("replacement")])
        save=Mock()
        with patch.object(release.life,"_current"), patch.object(release,"set_behavior",return_value=changed) as write:
            with self.assertRaises(release.ReleaseFailure):
                release.change_scaling(None,self.apps,original,active,record,True,review,save)
            write.assert_called_once()
        self.assertEqual(record["phase"],"blocked")
        self.assertEqual(record["blockedAt"],"pause")
        self.assertTrue(record["autoscalers"]["rest"]["paused"])
        self.assertNotIn("paused",record["autoscalers"]["functions"])
        self.assertEqual(save.call_count,2)

    def test_runtime_lock_and_interrupted_hpa_transition(self):
        import checkpoint
        import tempfile
        for ha in ({},{"identity":{"starterRole":"mixed","witness":{"uid":"w"}}},
                   {"identity":{"replicas":[{"uid":"b"},{"uid":"c"}]}}):
            with tempfile.TemporaryDirectory() as path:
                root=dict(identity=dict(single=True),evolution=dict(ha=ha))
                with checkpoint.locked(path) as journal:
                    journal.write(root)
                    with self.assertRaisesRegex(ValueError,"operation in progress"), checkpoint.runtime_reader(path):
                        self.fail()
                    journal.write(dict(root,runtimeScaling=dict(phase="applying")))
                with self.assertRaisesRegex(ValueError,"reconciliation"), checkpoint.runtime_reader(path):
                    self.fail()

class PromotedRuntime(unittest.TestCase):
    def test_release_and_backout_pin_promoted_writer_and_dormant_reader(self):
        import checkpoint
        from contextlib import ExitStack
        from pathlib import Path
        from tempfile import TemporaryDirectory
        from types import SimpleNamespace
        from test_runtime_topology import moved, target
        root=moved()
        root["identity"]["readers"]=[{"name":"d"},{"name":"e"}]
        root["singleBinding"]={"deployment/shop-pg":"origin"}
        s=root["database"]["failover"]
        order=["standby","standby2","reader1","reader2",*release.PAIRS]
        objects={k:deployment(k) for k in order}
        for key,name in zip(order,s["receiverNames"]):
            obj=objects[key]
            live=target(None,root,"deployment/"+name)
            obj["metadata"].update(name=name,uid=live["metadata"]["uid"])
            obj["spec"]["selector"]=live["spec"]["selector"]
            release.pod(obj).update(live["spec"]["template"]["spec"])
        writer=objects["postgres"]
        writer["metadata"].update(name=s["primary"],uid=s["uid"])
        writer["spec"]["selector"]=dict(matchLabels=s["selector"])
        release.pod(writer).update(initContainers=copy.deepcopy(release.pod(objects["standby"])["initContainers"]),
            nodeName=s["anchor"]["name"],volumes=[dict(hostPath=dict(path=s["path"]))])
        objects["reader2"]["spec"]["replicas"]=0
        release.pod(objects["auth"])["containers"][0]["env"]=[dict(name="CUSTOM",value="preserve")]
        original=copy.deepcopy(objects)
        names={o["metadata"]["name"]:k for k,o in objects.items()}
        def get(call,r,ref):
            if ref=="secret/shop-pg-stream":
                return target(call,r,ref)
            if ref=="service/shop-pg":
                return dict(metadata=dict(uid="svc"),spec=dict(selector=s["selector"]))
            return copy.deepcopy(objects[names[ref.split("/")[1]]])
        reader=Mock(pin={"slots":["reader1","reader2"]})
        reader.inventory.return_value=reader.pin
        reader.objects.side_effect=lambda:copy.deepcopy({k:v for k,v in objects.items() if release.reader(k)})
        writes=[]
        def change(call,obj,ops,dry=False):
            key=names[obj["metadata"]["name"]]
            self.assertEqual(obj,objects[key])
            if not dry and key=="postgres":
                self.assertEqual(objects["realtime"]["spec"]["replicas"],0)
            result=copy.deepcopy(obj)
            for op in ops:
                part=result
                *keys,last=op["path"].strip("/").split("/")
                for k in keys:
                    part=part[int(k) if isinstance(part,list) else k]
                part[int(last) if isinstance(part,list) else last]=op["value"]
            if not dry:
                intent=checkpoint.snapshot(path)["runtimeRelease"]["sending"]
                self.assertEqual(intent["key"],key)
                self.assertEqual(intent["uid"],obj["metadata"]["uid"])
                meta=result["metadata"]
                meta["generation"]+=1
                meta["resourceVersion"]=str(meta["generation"])
                objects[key]=result
                writes.append(key)
            return result
        args=SimpleNamespace(namespace_uid="ns",operation="o",project="shop",namespace="demo",cluster="k")
        def run(op,proof=None):
            context=checkpoint.runtime_transaction if proof else checkpoint.runtime_preview
            req=dict(action="lifecycleCheck",operation=op)
            if proof:
                req.update(action="lifecycleDeploy",proof=proof)
            with context(path) as journal:
                lease=release.runtime.Lease(call,journal,journal.read())
                result=release.guard(args,call,("ns","origin","o"),req,journal,lease=lease)
                if proof:
                    self.assertEqual(lease.restarted,{s["primary"],*s["receiverNames"]})
                lease.finish()
                return result
        call=Mock(return_value=b"ok")
        with ExitStack() as stack:
            path=Path(stack.enter_context(TemporaryDirectory()))/"project"
            with checkpoint.locked(path) as j:
                j.write(root)
            stack.enter_context(checkpoint.controller(path))
            def stub(module,name,**kwargs):
                return stack.enter_context(patch.object(module,name,**kwargs))
            stub(release.v3_evolve,"_get",side_effect=get)
            stub(release.v3_evolve,"source_binding",return_value=root["singleBinding"])
            stub(release.runtime,"Readers",return_value=reader)
            stub(release.runtime,"observe",return_value=s["armed"])
            stub(release.v3_recovery,"source")
            stub(release.v3_recovery,"verify_bound_writer")
            stub(release.life,"inventory",side_effect=lambda *_:(copy.deepcopy({k:objects[k] for k in
                ("auth","storage","realtime")}),"running"))
            stub(release.life,"_patch",side_effect=change)
            stub(release.life,"_current",side_effect=lambda c,obj:get(c,None,"deployment/"+obj["metadata"]["name"]))
            stub(release.life,"_healthy",return_value=True)
            stub(release,"available",return_value=dict(catalog="reviewed"))
            stub(release,"running",side_effect=lambda c,items,p:{k:revision["metadata"]["generation"]
                                                                for k,revision in items.items()})
            stub(release,"verify_db")
            stub(release,"stable_tenant")
            stack.enter_context(patch("realtime_pair.before_writer_restart"))
            stack.enter_context(patch("realtime_pair.empty"))
            stub(release,"controllers",return_value={})
            backup=stub(release.v3_backup,"backup",return_value={"sha256":"backup"})
            for op,sequence in (("services",order),("rollback",order[::-1])):
                sequence=sequence.copy()
                sequence.remove("realtime")
                index=sequence.index("postgres")
                sequence[index:index+1]=["realtime","postgres","realtime"]
                writes.clear()
                plan=run(op)
                self.assertEqual(writes,[])
                run(op,plan["proof"])
                self.assertEqual(writes,sequence)
                record=checkpoint.snapshot(path)
                self.assertNotIn("runtimeMaintenance",record)
                self.assertNotIn("sending",record["runtimeRelease"])
                self.assertEqual([x["key"] for x in record["runtimeRelease"]["steps"]],sequence)
                self.assertEqual(record["database"]["failover"],s)
            self.assertEqual(reader.drain.call_count,2)
            self.assertEqual(reader.resume.call_count,2)
            self.assertEqual(backup.call_count,2)
        for key,obj in objects.items():
            self.assertEqual(obj["spec"],original[key]["spec"])
