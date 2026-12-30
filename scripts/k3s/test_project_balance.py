import json
import unittest
from types import SimpleNamespace
from unittest.mock import patch

import project_balance as b
import workloads
from test_cluster_join import node


class BalanceTest(unittest.TestCase):
    def setUp(self):
        self.args = SimpleNamespace(project='shop',namespace='sbi-shop',operation='a'*32,cluster='cluster',
                                    namespace_uid='ns',server='10.0.0.1', kubeconfig='/private/kube')
        self.nodes = [node('anchor','10.0.0.1',True),node('worker','10.0.0.2'),node('more','10.0.0.3')]
        for n in self.nodes[1:]:
            n['metadata']['labels'][b.join.PROJECT] = self.args.operation
        self.worker=dict(name='worker',ip='10.0.0.2',uid='worker-uid')
        self.other=dict(name='more',ip='10.0.0.3',uid='more-uid')
        self.objects = {}
        self.hpas = []
        self.patches = []
        for obj in workloads.render('sbi-shop','shop','shop-api')['items']:
            meta = obj['metadata']
            key = obj['kind'].lower()+'/'+meta['name']
            meta.update(annotations={b.join.OWNER:self.args.operation}, generation=1, resourceVersion='1', uid=key)
            if obj['kind']=='Deployment':
                obj['spec']['template']['spec']['nodeName']='anchor'
                self.observe(obj)
            self.objects[key]=obj
        self.objects['deployment/shop-pg'] = dict(metadata=dict(name='shop-pg',namespace='sbi-shop',
            uid='pg-uid',annotations={b.join.OWNER:self.args.operation}))
        self.objects['namespace/kube-system']=dict(metadata=dict(uid='cluster'))
        self.objects['namespace/sbi-shop']=dict(metadata=dict(uid='ns'))
        self.objects['nodes']=dict(items=self.nodes)
        self.objects['horizontalpodautoscalers']=dict(items=self.hpas)
        stub = patch.object(b.join.release,'kubectl',return_value=self.kube)
        stub.start()
        self.addCleanup(stub.stop)

    def test_signed_functions_block_unrecorded_placement_before_rest_changes(self):
        self.objects["deployment/shop-functions"]["metadata"]["annotations"][b.topology.WORKER_RELEASE]="signed"
        with self.assertRaisesRegex(ValueError,"signed change"):
            b.preflight(self.args)
        with self.assertRaisesRegex(ValueError,"signed change"):
            b.apply(self.args,self.worker)
        self.assertFalse(self.patches)

    def test_signed_functions_during_rest_rollout_stops_and_reverts_rest(self):
        wait = b._wait
        def concurrent_release(*args):
            wait(*args)
            self.objects["deployment/shop-functions"]["metadata"]["annotations"][b.topology.WORKER_RELEASE]="signed"
        with patch.object(b,"_wait",side_effect=concurrent_release), self.assertRaisesRegex(ValueError,"changed"):
            b.apply(self.args,self.worker)
        self.assertEqual(self.patches,["deployment/shop-rest"]*2)
        self.assertNotIn(b.MARK,self.objects["deployment/shop-rest"]["metadata"]["annotations"])

    def test_mixed_requires_both_live_services_on_the_bound_nodes(self):
        with self.assertRaisesRegex(ValueError,"Mixed"):
            b.verify_mixed(self.args,self.anchor,self.worker)
        b.apply(self.args,self.worker)
        b.verify_mixed(self.args,self.anchor,self.worker)
        for a,peer in [(self.anchor,self.other),(dict(self.anchor,uid="other"),self.worker),
                       (self.anchor,dict(self.worker,uid="other"))]:
            with self.assertRaisesRegex(ValueError,"Mixed"):
                b.verify_mixed(self.args,a,peer)
        for endpoints in ([False,True],[True,False]):
            with patch.object(b,"_endpoints",side_effect=endpoints), self.assertRaisesRegex(ValueError,"endpoints"):
                b.verify_mixed(self.args,self.anchor,self.worker)
        self.assertEqual(len(self.patches),2)

    def observe(self,obj):
        obj['status']=dict(observedGeneration=obj['metadata']['generation'], **{
            key:obj['spec']['replicas'] for key in ('replicas','readyReplicas','updatedReplicas','availableReplicas')})

    def kube(self,verb,ref,*args):
        if ref=='endpointslices.discovery.k8s.io':
            obj=self.objects['deployment/'+args[1].split('=')[1]]
            names=[r['name'] for r in json.loads(obj['metadata']['annotations'][b.MARK])] if b.MARK in obj['metadata']['annotations'] else ['anchor']
            return json.dumps(dict(items=[dict(endpoints=[dict(conditions=dict(ready=True),nodeName=n) for n in names])]))
        obj=self.objects[ref]
        if verb=='patch':
            self.patches.append(ref)
            for op in json.loads(args[2]):
                target=obj
                *keys,last=op['path'].lstrip('/').split('/')
                last=last.replace('~1','/')
                for key in keys:
                    target=target[key]
                if op['op']=='remove':
                    del target[last]
                elif op['op']=='test':
                    self.assertEqual(op['value'],target[last])
                else:
                    target[last]=op['value']
            obj['metadata']['generation']+=1
            obj['metadata']['resourceVersion']=str(obj['metadata']['generation'])
            if verb=='patch' and ref.startswith('deployment/'):
                self.observe(obj)
        else:
            self.assertEqual(verb,'get')
        return json.dumps(obj)

    def test_balanced_multiple_workers_no_double_rollout_and_rollback(self):
        self.assertTrue(b.preflight(self.args))
        self.assertFalse(self.patches)
        for worker, count in [(self.worker,2),(self.other,3)]:
            self.assertEqual(b.apply(self.args,worker),worker)
            b.apply(self.args,worker)
            self.assertEqual(len(self.patches),2*(count-1))
            for role in b.ROLES:
                dep=self.objects['deployment/shop-'+role]
                self.assertEqual(dep['spec']['replicas'],count)
                pod=dep['spec']['template']['spec']
                self.assertNotIn('nodeName',pod)
                self.assertEqual(pod['topologySpreadConstraints'][0]['minDomains'],count)
        for worker in (self.other,self.worker):
            b.rollback(self.args,worker)
        for role in b.ROLES:
            dep=self.objects['deployment/shop-'+role]
            self.assertEqual(dep['spec']['replicas'],1)
            self.assertEqual(dep['spec']['template']['spec']['nodeName'],'anchor')
            self.assertNotIn(b.MARK,dep['metadata']['annotations'])

    def test_add_after_disabling_hpa_preserves_capacity(self):
        for role in b.ROLES:
            obj = self.objects["deployment/shop-"+role]
            obj["spec"]["replicas"] = 3
            self.observe(obj)
        self.assertTrue(b.preflight(self.args))
        b.apply(self.args,self.worker)
        for role in b.ROLES:
            self.assertEqual(self.objects["deployment/shop-"+role]["spec"]["replicas"],3)

    def test_rollout_failure_reverts_pair(self):
        with patch.object(b,'_wait',side_effect=[None,ValueError('not ready'),None,None]), self.assertRaisesRegex(ValueError,'not ready'):
            b.apply(self.args,self.worker)
        self.assertEqual(self.patches,['deployment/shop-'+r for r in ('rest','functions','functions','rest')])
        self.assertTrue(b.preflight(self.args))

    def test_stale_or_unapproved_node(self):
        with self.assertRaises(ValueError):
            b.apply(self.args,dict(self.worker,uid='replaced'))
        del self.nodes[1]['metadata']['labels'][b.join.PROJECT]
        with self.assertRaises(ValueError):
            b.apply(self.args,self.worker)
        self.assertFalse(self.patches)

    def enable_hpa(self, minimum=2,replicas=3,maximum=5):
        for role in b.ROLES:
            name='shop-'+role
            dep=self.objects['deployment/'+name]
            dep['spec']['replicas']=replicas
            self.observe(dep)
            self.hpas.append(dict(metadata=dict(name=name,uid='hpa-'+name,namespace='sbi-shop',
                generation=1,resourceVersion='1',annotations={b.join.OWNER:self.args.operation,
                'supabase-manager.io/scaling-target':dep['metadata']['uid']}),
                spec=dict(scaleTargetRef=dict(name=name,kind='Deployment'),minReplicas=minimum,maxReplicas=maximum)))
            self.objects['horizontalpodautoscaler/'+name]=self.hpas[-1]

    def test_hpa_preserved_and_foreign_controller_blocked(self):
        self.enable_hpa()
        b.apply(self.args,self.worker)
        self.assertEqual(self.objects['deployment/shop-rest']['spec']['replicas'],3)
        self.assertTrue(b.preflight(self.args))
        self.assertEqual(b.minimum(self.args),2)
        self.hpas[0]['metadata']['annotations'][b.join.OWNER]='foreign'
        with self.assertRaisesRegex(ValueError,'Foreign'):
            b.apply(self.args,self.other)

    def test_read_minimum_during_scale_out(self):
        self.assertEqual(b.minimum(self.args),0)
        self.enable_hpa()
        self.objects['deployment/shop-rest']['status']={}
        self.assertEqual(b.minimum(self.args),2)
        self.hpas.pop()
        with self.assertRaisesRegex(ValueError,'Incomplete'):
            b.minimum(self.args)

    def test_hpa_raise_until_maximum(self):
        self.enable_hpa(1,1,3)
        for worker, count in [(self.worker,2),(self.other,3)]:
            self.assertTrue(b.preflight(self.args))
            self.assertEqual(b.minimum(self.args),count-1)
            b.apply(self.args,worker)
            self.assertEqual(b.minimum(self.args),count)
            for hpa in self.hpas:
                self.assertEqual(hpa['spec']['maxReplicas'],3)
        with self.assertRaisesRegex(ValueError,'maximum'):
            b.preflight(self.args)

    def test_hpa_both_floors_rolled_back(self):
        self.enable_hpa(1,1)
        with patch.object(b,'_wait',side_effect=[None,ValueError('not ready'),None,None]), self.assertRaisesRegex(ValueError,'not ready'):
            b.apply(self.args,self.worker)
        self.assertEqual(b.minimum(self.args),1)
        self.assertTrue(b.preflight(self.args))

    def test_hpa_concurrent_change_does_not_get_overwritten(self):
        self.enable_hpa(1,1)
        def conflict(*args):
            self.hpas[0]['spec']['maxReplicas']=4
            raise ValueError('concurrent change')
        with patch.object(b,'_wait',side_effect=conflict):
            with self.assertRaisesRegex(ValueError,'Reconcile'):
                b.apply(self.args,self.worker)
        self.assertEqual(self.hpas[0]['spec']['maxReplicas'],4)
        self.assertEqual(self.hpas[1]['spec']['minReplicas'],1)

    def test_refuse_wrong_service_or_budget(self):
        self.objects['service/shop-rest']['spec']['internalTrafficPolicy']='Local'
        with self.assertRaises(ValueError):
            b.preflight(self.args)
        with patch.object(b.v3_pool,'MAX_CLIENTS',20):
            self.objects['service/shop-rest']['spec']['internalTrafficPolicy']='Cluster'
            with self.assertRaisesRegex(ValueError,'budget'):
                b.preflight(self.args)

    def ess(self,worker,remove=False):
        return b.ess_change(self.kube,'sbi-shop','shop',dict(worker,id='i-1',operation='b'*32),
                            self.anchor,remove,operation=self.args.operation)

    @property
    def anchor(self):
        return dict(name='anchor',ip='10.0.0.1',uid='anchor-uid')

    def test_ess_enroll_unlabelled_withdraw_in_any_order_and_restore_floor(self):
        self.enable_hpa(1,1,4)
        for idx,worker in enumerate((self.worker,self.other),1):
            obj=self.nodes[idx]; obj['metadata']['generation']=1
            del obj['metadata']['labels'][b.join.PROJECT]
            self.objects['node/'+worker['name']]=obj
            self.ess(worker)
            self.assertEqual(b.minimum(self.args),idx+1)
            self.assertEqual(obj['metadata']['labels'][b.join.PROJECT], self.args.operation)
            patches=len(self.patches)
            self.ess(worker)
            self.assertEqual(len(self.patches),patches)
        for idx,worker in enumerate((self.worker,self.other),1):
            self.ess(worker,True)
            self.assertEqual(b.minimum(self.args),3-idx)
            self.ess(worker,True)
            _,seats=b.ess_inspect(self.kube,'sbi-shop','shop',self.anchor,operation=self.args.operation)
            self.assertEqual(len(seats),3-idx)
            self.assertNotIn(worker,seats)
        self.assertTrue(all(b.FLOOR not in h['metadata']['annotations'] for h in self.hpas))

    def test_ess_refuses_wrong_owner_anchor_and_unscaled_project(self):
        with self.assertRaises(ValueError):
            self.ess(self.worker)
        self.enable_hpa()
        for anchor,owner in [(self.worker,self.args.operation),(self.anchor,'0'*32)]:
            with self.assertRaises(ValueError):
                b.ess_inspect(self.kube,'sbi-shop','shop',anchor,operation=owner)
        self.nodes[1]['metadata']['labels'][b.join.PROJECT]='foreign'
        with self.assertRaises(ValueError):
            self.ess(self.worker)
        self.assertFalse(self.patches)
