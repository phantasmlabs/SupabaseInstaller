import unittest
from unittest.mock import Mock

import mixed_capacity as mc


class Placement(unittest.TestCase):
    def test_fixed_and_auto(self):
        policy=mc.configured('{"operation":"one","replicas":{"storage":2}}',"one")
        ample=(2,.4,900)
        self.assertEqual(policy.plan(set(),[ample,(2,.5,600)],0),{"storage"})
        self.assertEqual(policy.plan({"storage"},[ample,ample],1),{"storage","auth"})
        self.assertEqual(policy.plan({"storage","auth"},[ample,(2,.4,150)],2),{"storage"})
        self.assertIn("pressure",policy.reason)
        self.assertEqual(policy.plan({"storage"},[ample,ample],3),{"storage"})
        self.assertEqual(mc.Policy({"auth":1}).plan(set(),[ample,ample],0),{"storage"})

    def test_conflicts(self):
        for raw in ('{"operation":"two","replicas":{}}','{"operation":"one","replicas":{"auth":true}}',
                    '{"operation":"one","replicas":{"auth":2,"auth":1}}',
                    '{"operation":"one","replicas":{"realtime":2}}'):
            with self.assertRaises(ValueError):
                mc.configured(raw,"one")
        with self.assertRaises(ValueError):
            mc.Policy({"auth":2,"storage":2}).plan(set(),[(2,.5,700)]*2,0)
        with self.assertRaises(ValueError):
            mc.Policy({"auth":1}).plan({"auth"},[(2,.5,500)]*2,0)
        call=Mock(return_value='{"items":[{"spec":{"scaleTargetRef":{"name":"shop-storage","kind":"Deployment"}}}]}')
        with self.assertRaisesRegex(ValueError,"conflicting"):
            mc.exclusive(call,dict(name="shop"))

    def test_controller_transition(self):
        from copy import deepcopy
        keys=("phase","generation","uid","serviceUID","selector","anchor","followers","receiverNames","primary")
        record=dict(identity={},operation="one",keysUID="k",name="shop",namespace="lab",
                    database=dict(failover=dict.fromkeys(keys,"value")))
        mc.unchanged(record,(None,record))
        with self.assertRaises(ValueError):
            mc.unchanged(record,None)
        new=deepcopy(record)
        new["database"]["failover"]["generation"]=2
        with self.assertRaises(ValueError):
            mc.unchanged(record,(None,new))

    def test_custom_resources_preserved(self):
        from v3_dual import stable
        c=dict(resources=dict(requests=dict(cpu="150m",memory="256Mi")),
               env=[dict(name="GOTRUE_DB_MAX_POOL_SIZE",value="8")])
        obj=dict(spec=dict(replicas=1,template=dict(spec=dict(containers=[c])),strategy=dict(type="Recreate")),
                 metadata=dict(resourceVersion="7",generation=2,annotations={}),
                 status=dict(observedGeneration=2,replicas=1,updatedReplicas=1,readyReplicas=1,availableReplicas=1))
        stable(obj,"auth")
        c["resources"]["requests"]["memory"]="512Mi"
        with self.assertRaisesRegex(ValueError,"custom resource"):
            stable(obj,"auth")
