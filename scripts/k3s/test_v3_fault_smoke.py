import json
import unittest
from unittest.mock import Mock, patch

import elastic_pg
import v3_fault_smoke as drill


class FaultSafety(unittest.TestCase):
    def test_replaced_deployment_never_scaled(self):
        record = dict(namespace="lab",operation="a"*32)
        metadata = dict(annotations={elastic_pg.OWNER:record["operation"]},namespace="lab",
                        uid="replacement",resourceVersion="23")
        call = Mock(return_value=json.dumps(dict(metadata=metadata,spec=dict(replicas=1))))
        with self.assertRaises(ValueError):
            drill.scale(call,record,"shop-pg","original",1,0)
        call.assert_called_once_with("get","deployment/shop-pg","-o","json")

    def test_wait_only_for_original_voters(self):
        nodes = [dict(name=n,ip="10.0.0."+str(i),uid=n) for i,n in enumerate("abw",1)]
        record = dict(operation="a"*32,identity=dict(db=nodes[0],replicas=nodes[1:2],witness=nodes[2]))
        rows = [(dict(node,ready=role!="witness",cordoned=False),dict(metadata=dict(labels={
                drill.starter_evolve.ETCD:"true",drill.starter_evolve.ROLE:role,
                "supabase-manager.io/project":record["operation"]})))
                for node,role in zip(nodes,[None,"mixed","witness"])]
        faults = drill.Faults()
        with patch.object(drill.compute_nodes,"_inventory",return_value=rows):
            self.assertFalse(faults.voters_ready(None,record))
            rows[-1][0]["ready"] = True
            self.assertTrue(faults.voters_ready(None,record))
            rows[-1][0].update(uid="foreign",ready=False)
            with self.assertRaises(ValueError):
                faults.voters_ready(None,record)
