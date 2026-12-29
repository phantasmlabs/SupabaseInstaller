import json
import unittest
from unittest.mock import patch

import starter_controller as pair


class PairTest(unittest.TestCase):
    def test_watch_skips_idle_delays_only_on_progress(self):
        from unittest.mock import Mock
        steps=['following','watch','fence','elect','promote','returning','returning',
               'finish','watch','watch',RuntimeError('conflict')]
        member=Mock()
        member.step.side_effect=steps
        pauses=[]
        with patch.object(pair.time,'sleep',side_effect=lambda _:pauses.append(member.step.call_count)), \
             patch('builtins.print'), self.assertRaises(StopIteration):
            pair.watch(member)
        self.assertEqual(pauses,[1,2,7,10,11])

    def setUp(self):
        db,standby,witness=[dict(name=n,uid=n) for n in 'abc']
        layout=dict(db=db,replicas=[standby],witness=witness,starterRole='mixed',namespaceUID='ns')
        self.record=dict(operation='a'*32,name='demo',namespace='lab',cluster='k3s',
                         identity=layout,installed=True,database=dict(failover=dict(
                         phase='watch',generation=1,armed={'sample':1})))
        self.now=0
        self.obj=None
        for name in ('guard','live_witness'):
            patcher=patch.object(pair.starter_evolve,name)
            setattr(self,name,patcher.start())
            self.addCleanup(patcher.stop)
        clock=patch.object(pair.time,'monotonic',side_effect=lambda:self.now)
        clock.start()
        self.addCleanup(clock.stop)
        self.binding=pair.bootstrap(self.call,self.record)
        self.a,self.b=[pair.Member(self.call,self.binding,n) for n in 'ab']

    def call(self,op,ref,*args,body=None):
        if op=='get':
            if ref.startswith('namespace/'):
                return json.dumps(dict(metadata=dict(uid='ns' if ref.endswith('/lab') else 'k3s')))
            return json.dumps(self.obj)
        obj=json.loads(body)
        if op=='create':
            self.assertIsNone(self.obj)
            obj['metadata'].update(uid='secret',resourceVersion='1')
            self.obj=obj
            return b'secret'
        self.assertEqual(op,'replace')
        rv=self.obj['metadata']['resourceVersion']
        if obj['metadata']['resourceVersion']!=rv:
            raise RuntimeError('conflict')
        rv=str(int(rv)+1)
        obj['metadata']['resourceVersion']=rv
        self.obj=obj
        return rv.encode()

    def test_legacy_tick_cannot_drive_shared_controller(self):
        import v3,v3_evolve
        from unittest.mock import Mock
        root=Mock()
        root.read.return_value=dict(pairedController=self.binding,
                                    evolution=dict(phase="complete",ha=self.record))
        with self.assertRaisesRegex(ValueError,"use paired controller"):
            v3.reconcile(self.call,v3_evolve.active(root))

    def test_runtime_interlock_survives_election_timeout_and_requires_same_cas(self):
        self.assertTrue(self.a.elect())
        manager=pair.Member(self.call,self.binding,"a")
        manager._load()
        nonce="f"*32
        manager.reserve_runtime(nonce)
        self.now+=pair.TIMEOUT*3
        self.assertFalse(self.a.elect())
        self.assertFalse(self.b.elect())
        with self.assertRaises(ValueError):
            manager.resume_runtime("e"*32,self.record)
        stale=pair.Member(self.call,self.binding,"a")
        stale._load()
        manager.resume_runtime(nonce,self.record)
        with self.assertRaisesRegex(RuntimeError,"conflict"):
            stale.resume_runtime(nonce,self.record)
        self.assertTrue(self.a.elect())
        self.assertEqual(self.a.state["term"],1)

    def test_live_preflight_renews_before_cas_then_pins_every_write(self):
        from pathlib import Path
        import tempfile
        import checkpoint
        import runtime_topology as runtime
        from test_runtime_topology import moved
        r=self.record
        r["database"]=moved()["database"]
        self.obj=None
        binding=pair.bootstrap(self.call,r)
        leader=pair.Member(self.call,binding,"b")
        self.assertTrue(leader.elect())
        root=dict(operation=r["operation"],pairedController=binding,evolution=dict(phase="complete",ha=r))
        with tempfile.TemporaryDirectory() as tmp,patch.object(runtime,"observe"), \
             patch.object(runtime.v3_recovery,"source"),patch.object(runtime.v3_recovery,"verify_bound_writer"):
            path=Path(tmp)/"state"
            with checkpoint.locked(path) as journal:
                journal.write(root)
            with checkpoint.controller(path) as watch,checkpoint.runtime_transaction(path) as j:
                scope=j.read()
                lease=runtime.Lease(self.call,j,scope)
                with self.assertRaises(ValueError):
                    j.write(scope)
                with checkpoint.controller_tick(watch):
                    self.assertTrue(leader.elect())
                    newer=leader.read()
                    newer["database"]["failover"]["armed"]["floor"]="0/B"
                    leader.write(newer)
                    root["evolution"]["ha"]=newer
                    watch.write(root)
                stamp=self.obj["metadata"]["annotations"][pair.KEY+"-beat"]
                lease.begin(scope)
                self.assertEqual(runtime.active(scope)["database"]["failover"]["armed"]["floor"],"0/B")
                self.assertFalse(leader.elect())
                with self.assertRaises(checkpoint.RuntimeBusy),checkpoint.controller_tick(watch):
                    self.fail()
                self.assertEqual(stamp,self.obj["metadata"]["annotations"][pair.KEY+"-beat"])
                self.obj["metadata"]["resourceVersion"]="555"
                with self.assertRaisesRegex(ValueError,"CAS conflict"):
                    lease.finish()
                self.assertIn("runtimeMaintenance",j.read())

    def test_observation_ignores_only_leader_heartbeats(self):
        import runtime_topology as runtime
        self.assertTrue(self.a.elect())
        self.a._load()
        scope,_=runtime.controller_scope(self.a)
        self.assertTrue(self.a.elect())
        self.a._load()
        self.assertEqual(runtime.controller_scope(self.a)[0],scope)
        self.a.obj["metadata"]["labels"]={"foreign":"value"}
        self.assertNotEqual(runtime.controller_scope(self.a)[0],scope)

    def test_direct_api_pins_ownership_across_controller_updates(self):
        import datetime
        import runtime_topology as runtime
        self.assertTrue(self.a.elect())
        self.a._load()
        meta = self.a.obj["metadata"]
        def stamp(delta):
            at = int(meta["annotations"][pair.KEY+"-observed"]) + delta
            return datetime.datetime.fromtimestamp(at, datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        writer = dict(manager="kubectl-replace", operation="Update", apiVersion="v1",
                      fieldsType="FieldsV1", time=stamp(0), fieldsV1={
                          "f:data": {"f:journal": {}}, "f:metadata": {"f:annotations": {
                              "f:"+pair.KEY+"-beat": {}, "f:"+pair.KEY+"-observed": {}}}})
        creator = dict(manager="kubectl-create", time=stamp(-20))
        meta["managedFields"] = [creator, writer]
        pin = runtime.controller_scope(self.a)[0]
        self.assertEqual(writer["time"], stamp(0))
        writer["time"] = stamp(1)
        self.assertEqual(runtime.controller_scope(self.a)[0], pin)
        creator["time"] = stamp(-10)
        self.assertNotEqual(runtime.controller_scope(self.a)[0], pin)
        creator["time"] = stamp(-20)
        for change in (dict(time=stamp(-30)), dict(fieldsV1={}), dict(operation="Apply")):
            meta["managedFields"] = [creator, dict(writer, **change)]
            with self.assertRaises(ValueError):
                runtime.controller_scope(self.a)
        meta["managedFields"] = [creator, writer, writer]
        with self.assertRaises(ValueError):
            runtime.controller_scope(self.a)
        meta["managedFields"] = [creator, writer]
        self.a.state["term"] += 1
        self.assertNotEqual(runtime.controller_scope(self.a)[0], pin)

    def test_peer_pending_until_pair_activation_and_idempotent_restart(self):
        from types import SimpleNamespace
        from unittest.mock import Mock
        self.obj=None
        run=Mock()
        cfg=SimpleNamespace(project='demo',namespace='lab',cluster='k3s',operation='a'*32)
        binding=pair.stage_peer(self.call,run,cfg,'b')
        self.assertEqual(json.loads(run.call_args.kwargs['data']),binding)
        self.assertIn('sbi-starter-peer@demo.service',run.call_args.args[0])
        with self.assertRaises(KeyError):
            self.a.elect()
        self.live_witness.side_effect=ValueError('expired')
        with self.assertRaisesRegex(ValueError,'expired'):
            pair.activate(self.call,binding,self.record)
        self.live_witness.side_effect=None
        pair.activate(self.call,binding,self.record)
        self.assertTrue(self.a.elect())
        before=self.obj
        pair.activate(self.call,binding,self.record)
        self.assertIs(before,self.obj)
        with self.assertRaises(ValueError):
            pair.activate(self.call,dict(binding,uid='foreign'),self.record)

    def test_only_unchanged_version_can_transfer_and_stale_write_denied(self):
        self.assertTrue(self.a.elect())
        self.assertFalse(self.b.elect())
        self.now+=10
        current=self.a.read()
        current['database']['failover']['generation']=2
        self.a.write(current)
        self.now+=10
        self.assertFalse(self.b.elect())
        self.now+=16
        self.assertTrue(self.b.elect())
        self.assertEqual(self.b.state['term'],2)
        self.assertEqual(self.b.read(),current)
        with self.assertRaisesRegex(RuntimeError,'conflict'):
            self.a.write(self.record)
        self.assertFalse(self.a.elect())
        self.assertEqual(self.a.read(),current)

    def test_stale_witness_rejects_election(self):
        self.assertTrue(self.a.elect())
        self.assertFalse(self.b.elect())
        self.now+=30
        self.live_witness.side_effect=ValueError('expired')
        with self.assertRaisesRegex(ValueError,'expired'):
            self.b.elect()
        self.assertTrue(self.a.elect())

    def test_outstanding_mutation_must_not_be_stolen(self):
        self.a.elect()
        self.record['database']['failover']['phase']='promote'
        self.a.write(self.record)
        self.assertTrue(self.a.elect())
        self.assertFalse(self.b.elect())
        self.now+=86400
        self.assertFalse(self.b.elect())
        self.assertTrue(self.a.elect())

    def test_uid_operation_and_membership_pinned(self):
        with self.assertRaises(ValueError):
            pair.Member(self.call,self.binding,'c').elect()
        with self.assertRaises(ValueError):
            pair.Member(self.call,dict(self.binding,operation='b'*32),'b').elect()
        self.obj['metadata']['uid']='replacement'
        with self.assertRaises(ValueError):
            self.a.elect()
