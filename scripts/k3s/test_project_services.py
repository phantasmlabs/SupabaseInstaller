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
    if key == "standby":
        pod.update(initContainers=[dict(name="prepare",image=image,imagePullPolicy="Never")])
    return dict(metadata=dict(name=key,uid=key,namespace="shop",annotations={},generation=1),
                spec=dict(strategy=dict(type="Recreate"),replicas=1,template=dict(spec=pod)))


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
        def call(*args):
            return json.dumps(dict(items=[dict(metadata=dict(name="node"),status=dict(images=[dict(names=tags)]))]))
        tags = [target]
        with self.assertRaises(ValueError):
            release.available(call,{"auth":deployment("auth")},{"auth":target})
        tags.append(source)
        release.available(call,{"auth":deployment("auth")},{"auth":target})

    def test_standard_mixed_bundle_includes_only_available_upgrade_images(self):
        tags = standard_images.required_images({}) | standard_images.SERVICE_TARGETS
        self.assertTrue(standard_images.SERVICE_TARGETS <= worker_bundle.select("mixed",tags))
        self.assertFalse(standard_images.SERVICE_TARGETS & worker_bundle.select("witness",tags))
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
        with patch.object(release,"verify_db"), patch.object(release.starter_evolve,"guard"), \
             patch.object(release.v3_evolve,"source_binding",return_value={}), \
             patch.object(release.v3_evolve,"_get") as get, patch.object(release.life,"_patch") as write:
            for field,value in (("generation",3),("uid","other"),("annotations",{"changed":"yes"})):
                live = copy.deepcopy(after)
                live["metadata"][field] = value
                get.return_value = live
                with self.assertRaises(ValueError):
                    release.undo(None,dict(identity={},operation="x"),before,[("auth",after)],dict(singleBinding={}))
            write.assert_not_called()

    def test_wrong_identity_never_proceeds_to_backup(self):
        r = dict(database=dict(failover=dict(primary="shop-pg"),replication=dict(identity=dict(system="1"))))
        with patch.object(release.v3_recovery,"check",side_effect=ValueError), patch.object(release.core_pg,"sql") as sql:
            with self.assertRaises(ValueError):
                release.verify_db(None,r)
            sql.assert_not_called()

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
