from copy import deepcopy
from contextlib import ExitStack
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import capacity
import checkpoint
import demand_upgrade as upgrade


class MeteringRelease(unittest.TestCase):
    def setUp(self):
        self.stack=ExitStack()
        self.addCleanup(self.stack.close)
        self.args=SimpleNamespace(project="shop",operation="d"*32)
        self.hosts={"m1":"uid-1","m2":"uid-2"}
        self.old="registry.example/adapter@sha256:"+"5"*64
        self.new="registry.example/adapter@sha256:"+"6"*64
        self.path=Path(self.stack.enter_context(tempfile.TemporaryDirectory()))/"journal"
        self.journal=self.stack.enter_context(checkpoint.locked(self.path))

        def meta(name):
            return dict(uid="uid-"+name,name=name,annotations={"owner":self.args.operation},resourceVersion="7",generation=1)
        self.dep=dict(metadata=meta("shop-demand"),spec=dict(template=dict(spec=dict(containers=[
            dict(name="meter",image="unchanged"),dict(name="adapter",image=self.old)]))))
        self.role=dict(metadata=meta("shop-demand"),rules=upgrade.adapter.rules("shop",legacy=True))
        self.autos={}
        for role in ("rest","functions"):
            metrics=[dict(type="Resource",resource=dict(name="cpu",target=dict(type="Utilization",averageUtilization=62)))]
            if role=="rest":
                metrics.append(capacity.business_metric(role,57))
            self.autos[role]=dict(metadata=meta("shop-"+role),spec=dict(metrics=metrics,
                behavior={k:dict(selectPolicy="Max",stabilizationWindowSeconds=30) for k in ("scaleUp","scaleDown")}))
        self.before=deepcopy(self.autos)
        self.rows=0
        self.stack.enter_context(patch.object(upgrade,"offline"))
        self.stack.enter_context(patch.object(upgrade,"config",side_effect=lambda *a,**kw:deepcopy((
            dict(binding={"operation":self.args.operation}),self.dep,self.role,{},self.autos))))
        self.samples=self.stack.enter_context(patch.object(upgrade,"require_samples"))
        self.stack.enter_context(patch.object(upgrade.scaling,"_refresh",side_effect=lambda _,h:deepcopy(h)))

    def call(self,verb,ref,*args,body=None):
        if verb=="rollout":
            return b""
        self.assertEqual(verb,"patch")
        kind,name=ref.split("/")
        item=({"deployment":self.dep,"role":self.role}.get(kind) or self.autos[name.removeprefix("shop-")])
        obj=deepcopy(item)
        for op in json.loads(body):
            path=op["path"].split("/")[1:]
            parent=obj
            for part in path[:-1]:
                parent=parent[part]
            if op["op"]=="test":
                self.assertEqual(parent[path[-1]],op["value"])
            else:
                self.assertEqual(op["op"],"replace")
                parent[path[-1]]=op["value"]
        if kind!="role":
            obj["metadata"]["generation"]+=1
        if "--dry-run=server" not in args:
            if kind in ("role","deployment"):
                self.assertTrue(all(h["spec"]["behavior"]["scaleUp"]["selectPolicy"]=="Disabled" for h in self.autos.values()))
            self.rows+=1
            obj["metadata"]["resourceVersion"]=str(self.rows+7)
            item.update(obj)
        return json.dumps(obj)

    def execute(self,action,approved=None):
        return upgrade.execute(self.call,self.args,{},self.hosts,self.journal,action,
                               self.new if action=="upgrade" else None,approved)

    def test_rollout_and_reverse_preserve_limits_and_cpu_only_role(self):
        preview=self.execute("upgrade")
        self.assertEqual(self.rows,0)
        self.assertEqual(self.execute("upgrade",preview["sha256"])["phase"],"complete")
        self.assertEqual(upgrade.current_image(self.dep),self.new)
        self.assertEqual(self.role["rules"],upgrade.adapter.rules("shop"))
        self.assertEqual(self.autos["functions"]["spec"],self.before["functions"]["spec"])
        self.assertEqual(self.autos["rest"]["spec"]["metrics"],[capacity.pressure_metric("rest",62,57)])
        self.assertEqual(self.autos["rest"]["spec"]["behavior"],self.before["rest"]["spec"]["behavior"])
        plan=self.execute("rollback")
        self.assertEqual(self.execute("rollback",plan["sha256"])["phase"],"reverted")
        self.assertEqual(upgrade.current_image(self.dep),self.old)
        self.assertEqual(self.role["rules"],upgrade.adapter.rules("shop",legacy=True))
        for k,h in self.autos.items():
            self.assertEqual(h["spec"],self.before[k]["spec"])

    def test_no_automatic_resume_on_missing_metrics_or_conflicting_identity(self):
        preview=self.execute("upgrade")
        self.samples.side_effect=ValueError("missing sample")
        with self.assertRaisesRegex(ValueError,"missing sample"):
            self.execute("upgrade",preview["sha256"])
        self.assertEqual(self.journal.read()["phase"],"updating")
        self.assertTrue(all(h["spec"]["behavior"]["scaleDown"]["selectPolicy"]=="Disabled" for h in self.autos.values()))
        count=self.rows
        self.samples.side_effect=None
        plan=self.execute("finish")
        self.autos["rest"]["metadata"]["uid"]="replacement"
        with self.assertRaises(ValueError):
            self.execute("finish",plan["sha256"])
        self.assertEqual(self.rows,count)
        self.autos["rest"]["metadata"]["uid"]=self.before["rest"]["metadata"]["uid"]
        self.assertEqual(self.execute("finish",plan["sha256"])["phase"],"complete")
