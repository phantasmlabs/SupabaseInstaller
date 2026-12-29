import base64
import json
import unittest
from unittest.mock import Mock, patch

import standard_redis as redis
from test_standard_entry import project


class RedisHA(unittest.TestCase):
    def setUp(self):
        self.r=project()
        self.resources={}
        self.writes=0

    def call(self,action,ref,*args,body=None):
        if action=='get':
            return json.dumps(self.resources[ref]).encode() if ref in self.resources else b''
        self.assertEqual(action,'create')
        obj=json.loads(body)
        key=obj['kind'].lower()+'/'+obj['metadata']['name']
        self.assertNotIn(key,self.resources)
        if obj['kind']=='Service':
            obj['spec']['clusterIP']='10.43.0.'+str(len(self.resources))
        self.resources[key]=obj
        self.writes+=1
        return body if obj['kind']!='Service' else json.dumps(obj).encode()

    def test_idempotent_topology_and_secret(self):
        self.assertTrue(redis.deploy(self.call,self.r,True)['changed'])
        self.assertFalse(self.resources)
        result=redis.deploy(self.call,self.r)
        self.assertTrue(result['changed'])
        self.assertFalse(redis.deploy(self.call,self.r)['changed'])
        self.assertEqual(self.writes,11)
        self.assertEqual(len(result['sentinels']),3)
        self.assertEqual(len(result['servers']),2)
        secret=self.resources['secret/shop-redis']
        self.assertTrue(secret['immutable'])
        pw=base64.b64decode(secret['data']['password']).decode()
        self.assertNotIn(pw,json.dumps(self.resources))
        self.assertNotIn(pw,json.dumps(result))
        for slot in ('a','b','sa','sb','sc'):
            spec=self.resources['deployment/shop-redis-'+slot]['spec']['template']['spec']
            self.assertEqual(spec['nodeName'],'node'+str('abc'.index(slot[-1])+1))
            self.assertFalse(spec['automountServiceAccountToken'])
            limits=spec['containers'][0]['resources']['limits']
            self.assertEqual(limits.get('cpu'),'100m' if slot.startswith('s') else None)
            self.assertEqual(redis.WATCH in spec['containers'][0]['command'][2],slot=='sc')
            self.assertEqual(slot=='sc','tolerations' in spec)
            self.assertEqual(self.resources['service/shop-redis-'+slot]['spec']['type'],'ClusterIP')

    def test_upgrade_voters_serially_checks_quorum_and_resumes(self):
        redis.deploy(self.call,self.r)
        refs=['deployment/shop-redis-s'+i for i in 'abc']
        def limits(ref):
            return self.resources[ref]['spec']['template']['spec']['containers'][0]['resources']['limits']
        for i,ref in enumerate(refs):
            del limits(ref)['cpu']
            self.resources[ref]['metadata']['resourceVersion']=str(i)
        ops=[]
        def run(action,ref,*args,**kw):
            if action=='get':
                return self.call(action,ref,*args)
            ops.append((action,ref))
            if action=='patch':
                test,add=json.loads(args[-1])
                self.assertEqual(test,dict(op='test',path='/metadata/resourceVersion',value=self.resources[ref]['metadata']['resourceVersion']))
                self.assertEqual(add['path'],'/spec/template/spec/containers/0/resources/limits/cpu')
                limits(ref)['cpu']=add['value']
            if action=='exec':
                return b'ready'
        self.assertTrue(redis.deploy(run,self.r,preview=True)['changed'])
        self.assertFalse(ops)
        with patch.object(redis,'_wait_voters',side_effect=[None,ValueError()]):
            with self.assertRaises(ValueError):
                redis.deploy(run,self.r)
        self.assertEqual(ops,[('patch',refs[0]),('rollout','status')])
        ops.clear()
        self.assertTrue(redis.deploy(run,self.r)['changed'])
        self.assertEqual([op for op,_ in ops],['exec','patch','rollout','exec','patch','rollout','exec'])
        self.assertFalse(redis.deploy(run,self.r)['changed'])
        self.assertTrue(all(limits(ref)['cpu']=='100m' for ref in refs))

    def test_witness_watch_upgrade_accepts_only_known_commands(self):
        redis.deploy(self.call,self.r)
        ref='deployment/shop-redis-sc'
        old=self.resources[ref]
        old['metadata']['resourceVersion']='17'
        c=old['spec']['template']['spec']['containers'][0]
        c['command'][2]='other'
        with self.assertRaises(ValueError):
            redis.deploy(self.call,self.r,preview=True)
        c['command'][2]=redis.START
        for no_cpu in (False,True):
            if no_cpu:
                del c['resources']['limits']['cpu']
            changes=[]
            def run(action,target,*args,**kw):
                if action=='get':
                    return self.call(action,target,*args)
                if action=='exec':
                    return b'ready'
                if action=='patch':
                    self.assertEqual(target,ref)
                    changes.extend(json.loads(args[-1]))
            self.assertTrue(redis.deploy(run,self.r,preview=True)['changed'])
            self.assertFalse(changes)
            self.assertTrue(redis.deploy(run,self.r)['changed'])
            self.assertEqual(len(changes),3 if no_cpu else 2)
            self.assertEqual(changes[-1],dict(op='replace',path='/spec/template/spec/containers/0/command/2',
                                              value=redis.WATCH_START))

    def test_sync_not_derived_from_cache(self):
        redis.deploy(self.call,self.r)
        self.assertIn('until choose',redis.START)
        self.assertIn('replica-read-only yes',redis.START)
        self.assertIn('replica-serve-stale-data no',redis.START)
        self.assertIn('appendonly no',redis.START)
        self.assertIn('sentinel monitor sbi $master 6379 2',redis.START)

    def test_voters_wait_for_peer_discovery(self):
        call=Mock(side_effect=[ValueError('kubectl exec failed'),b'not ready',b'ready\n'])
        with patch.object(redis.time,'sleep'):
            redis._wait_voters(call,'shop-redis')
        self.assertEqual(call.call_count,3)
        with patch.object(redis.time,'monotonic',side_effect=[0,61]),self.assertRaises(ValueError):
            redis._wait_voters(Mock(return_value=b''),'shop-redis')

    def test_refuse_drift_and_reassignment(self):
        redis.deploy(self.call,self.r)
        for key,prop in [('service/shop-redis-a','externalIPs'),('deployment/shop-redis-b','hostNetwork')]:
            spec=self.resources[key]['spec']
            if key.startswith('deployment'):
                spec=spec['template']['spec']
            spec[prop]=True
            with self.assertRaises(ValueError):
                redis.deploy(self.call,self.r)
            del spec[prop]
        self.resources.pop('service/shop-redis-sa')
        with self.assertRaises(ValueError):
            redis.deploy(self.call,self.r)
        self.assertEqual(self.writes,11)

    def test_reject_foreign_secret_and_single(self):
        redis.deploy(self.call,self.r)
        self.r['operation']='b'*32
        with self.assertRaises(ValueError):
            redis.deploy(self.call,self.r)
        self.r['evolution']['ha']['identity']['witness']=None
        with self.assertRaises(ValueError):
            redis.deploy(self.call,self.r)
