import json
import unittest
from unittest.mock import patch

import v3_resize as resize


class Resize(unittest.TestCase):
    def setUp(self):
        self.node = dict(name="b", uid="node-b", ip="10.0.0.2")
        self.state = dict(anchor=dict(name="a"), phase="watch", primary="shop-pg",
                          followers=[self.node, dict(name="c")], receiverNames=["b-pg", "c-pg"])
        self.record = dict(operation="id", namespace="lab", database=dict(failover=self.state),
                           identity=dict(app=dict(name="app"), db=self.state["anchor"],
                                         replicas=self.state["followers"]))
        self.pg = dict(name="postgres", resources=dict(requests=dict(cpu="500m",memory="512Mi")))
        self.dep = dict(metadata=dict(uid="dep", resourceVersion="12",
                        annotations={resize.elastic_host.OWNER:"id"}), spec=dict(replicas=1,
                        strategy=dict(type="Recreate"), template=dict(spec=dict(nodeName="b",
                        containers=[self.pg], volumes=[dict(hostPath=dict(
                            path=str(resize.elastic_pg.ROOT/"id"/"b-pg")))]))))
        self.pods = [dict(metadata=dict(namespace="lab", labels={"sbi-standby":"b-pg"}),
                          status=dict(phase="Running"), spec=dict(containers=[self.pg]))]
        self.patches = 0
        for obj,key,value in [(resize.compute.nodes, "_pin", (dict(schedulable=True),
                                dict(status=dict(allocatable=dict(cpu="2", memory="2097152Ki"))))),
                              (resize.pg, "sql", "t"), (resize.pg, "verify_receivers", True)]:
            mock = patch.object(obj,key,return_value=value)
            mock.start()
            self.addCleanup(mock.stop)

    def call(self,*args):
        if args[0] == "get":
            return json.dumps(self.dep if args[1]=="deployment/b-pg" else dict(items=self.pods))
        if args[0] == "patch":
            test,replace = json.loads(args[-1])
            self.assertEqual(test["value"], "12")
            self.assertEqual(replace["path"], "/spec/template/spec/containers/0/resources")
            self.pg["resources"] = replace["value"]
            self.patches += 1
        else:
            self.assertEqual(args[0], "rollout")

    def plan(self, target="b", cpu=1000, memory=1024):
        return resize.plan(self.call, self.record, target, cpu, memory)

    def test_apply_retry_restore(self):
        change = self.plan()
        for _ in range(2):
            resize.apply(self.call, self.record, change)
            self.assertEqual(self.pg["resources"]["requests"], dict(cpu="1", memory="1Gi"))
        for _ in range(2):
            resize.restore(self.call, self.record, change)
            self.assertEqual(self.pg["resources"], change["before"])
        self.assertEqual(self.patches, 2)

    def test_unsafe_targets(self):
        for args in [("a",),("app",),("other",),("b",100,1024),("b",2100,1024),("b",500,4096)]:
            with self.subTest(args=args), self.assertRaises(ValueError):
                self.plan(*args)
        self.pods.append(dict(metadata=dict(namespace="other"),status=dict(phase="Running")))
        with self.assertRaises(ValueError):
            self.plan()

    def test_replaced_or_promoted(self):
        change = self.plan()
        self.dep["metadata"]["uid"] = "new"
        with self.assertRaises(ValueError):
            resize.apply(self.call, self.record, change)
        self.dep["metadata"]["uid"] = change["uid"]
        with patch.object(resize.pg,"sql",return_value="f"), self.assertRaises(ValueError):
            resize.apply(self.call, self.record, change)
        self.assertEqual(self.patches, 0)

    def test_retired(self):
        change = self.plan()
        self.dep["spec"]["replicas"] = 0
        resize.restore(self.call, self.record, change)
        self.assertEqual(self.patches, 0)
