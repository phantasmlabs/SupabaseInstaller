from types import SimpleNamespace
from unittest import TestCase
from unittest.mock import patch

import project_lifecycle
import project_control
import project_runtime as runtime


class ManagedApproval(TestCase):
    def test_budget_is_retained_only_on_the_host_and_consumed_once(self):
        console=SimpleNamespace(args=SimpleNamespace(project="shop"),control=project_control.local())
        op="envoyConfigure"
        params=dict(envoyTotal=540,envoyIdle=180)
        def guard(args,action,**fields):
            self.assertEqual(fields.pop("control"),console.control)
            request=dict(action=action,**fields)
            runtime.request(request)
            if action=="lifecycleCheck":
                return dict(operation=op,proof="c"*64,count=1)
            self.assertEqual(fields,dict(operation=op,proof="c"*64,**params))
            return dict(operation=op,count=1)
        with patch.object(project_lifecycle.cluster_join,"_guard",side_effect=guard) as server:
            plan=project_lifecycle.request(console,dict(action="lifecyclePlan",operation=op,**params))
            self.assertNotIn("proof",plan)
            approved=dict(action="lifecycleApply",operation=op,approval=plan["approval"])
            for extra in (dict(envoyTotal=541),dict(operation="envoySwitch"),dict(approval="0"*64)):
                with self.assertRaises(ValueError):
                    project_lifecycle.request(console,dict(approved,**extra))
            self.assertEqual(project_lifecycle.request(console,approved),dict(operation=op,count=1))
            with self.assertRaises(ValueError):
                project_lifecycle.request(console,approved)
            self.assertEqual(server.call_count,2)

    def test_direct_socket_rejects_foreign_fields_and_noop_writes(self):
        check=dict(action="lifecycleCheck",operation="envoyConfigure",envoyTotal=500,envoyIdle=175)
        for change in (dict(envoyTotal=0),dict(envoyIdle=-1),dict(envoyIdle=700),dict(envoyTotal=True),
                       dict(envoyTotal=3601),dict(operation="envoyStage"),dict(image="custom"),dict(path="/etc")):
            with self.assertRaises(ValueError):
                runtime.request(dict(check,**change))
        for op in ("realtimeInspect","envoyInspect"):
            with self.assertRaises(ValueError):
                runtime.request(dict(action="lifecycleDeploy",operation=op,proof="1"*64))

    def test_only_one_project_membership_can_use_an_approval(self):
        from pathlib import Path
        from tempfile import TemporaryDirectory
        from unittest.mock import Mock
        args=SimpleNamespace(namespace_uid="ns",operation="owner")
        apply=Mock(return_value="paired")
        check=dict(action="lifecycleCheck",operation="realtimePair")
        with TemporaryDirectory() as temp,patch.object(runtime.project_starter,"_state",return_value=Path(temp).resolve()), \
             patch.object(runtime,"realtime",return_value=({"phase":"single"},1,"pin",apply)):
            with runtime.checkpoint.locked(Path(temp).resolve()) as journal:
                journal.write({"installed":True,"operation":"owner"})
            identity=("ns","deployment","owner",[("b","uid",True)])
            result=runtime.handle(args,None,identity,check)
            req=dict(check,action="lifecycleDeploy",proof=result["proof"])
            with self.assertRaises(ValueError):
                runtime.handle(args,None,(*identity[:3],[("b","other",True)]),req)
            apply.assert_not_called()
            self.assertEqual(runtime.handle(args,None,identity,req)["review"]["phase"],"paired")
            apply.assert_called_once_with()

    def test_missing_checkpoint_does_not_start_realtime_review(self):
        from pathlib import Path
        from tempfile import TemporaryDirectory
        args=SimpleNamespace(namespace_uid="ns",operation="owner")
        with TemporaryDirectory() as temp, patch.object(runtime.project_starter,"_state",return_value=Path(temp).resolve()), \
             patch.object(runtime,"realtime") as review:
            with self.assertRaisesRegex(ValueError,"missing project checkpoint"):
                runtime.handle(args,None,("ns","deployment","owner",[]),
                               dict(action="lifecycleCheck",operation="realtimePair"))
            review.assert_not_called()
