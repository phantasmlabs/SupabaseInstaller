import unittest
from unittest.mock import patch
from types import SimpleNamespace

import cluster_join
import demand_adapter as adapter


class MeteringHosts(unittest.TestCase):
    def setUp(self):
        self.args=SimpleNamespace(operation="op")
        self.root=dict(identity=dict(app=dict(name="app",uid="a"),db=dict(name="pg"),
                                     replicas=[dict(name="sync")],witness=dict(name="witness")))
        self.inventory=[]
        for name in ("app","worker","pg","sync","witness"):
            node=dict(name=name,uid=name[0],control=name=="app",schedulable=True)
            labels={"kubernetes.io/hostname":name}
            if name!="app":
                labels[cluster_join.PROJECT]="op"
            self.inventory.append((node,dict(metadata=dict(labels=labels))))

    def verify(self,hosts):
        with patch.object(adapter.compute_nodes,"_inventory",return_value=self.inventory):
            adapter.seats(None,self.args,self.root,hosts)

    def test_pinned_application_and_worker(self):
        hosts={"app":"a","worker":"w"}
        self.verify(hosts)
        for bad in ({"app":"a"},{"app":"a","worker":"replaced"},
                    *({"app":"a",name:name[0]} for name in ("pg","sync","witness"))):
            with self.assertRaises(ValueError):
                self.verify(bad)
        labels=self.inventory[1][1]["metadata"]["labels"]
        labels["kubernetes.io/hostname"]="app"
        with self.assertRaises(ValueError):
            self.verify(hosts)
        labels["kubernetes.io/hostname"]="worker"
        labels[cluster_join.PROJECT]="different"
        with self.assertRaises(ValueError):
            self.verify(hosts)

    def test_foreign_ready_endpoint_is_not_accepted(self):
        import json
        labels={"component":"demand"}
        service=dict(metadata=dict(uid="service"),spec=dict(selector=labels))
        page=dict(metadata=dict(ownerReferences=[dict(kind="Service",controller=True,uid="foreign")]))
        def call(verb,kind,*args):
            if kind=="service/shop-demand":
                return json.dumps(service)
            return json.dumps(dict(items=[page] if kind=="endpointslices" else []))
        with self.assertRaisesRegex(ValueError,"service replaced"):
            adapter.verify_routes(call,"shop-demand",labels,{"app":"a","worker":"w"},"deployment","service")
