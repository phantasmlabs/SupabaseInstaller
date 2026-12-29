import json
from unittest import TestCase
import system_readiness as r


class Readiness(TestCase):
    def setUp(self):
        self.op='a'*32
        annotation={r.OWNER:self.op,r.REV:'b'*24}
        labels={'sbi-release':'b'*24,'sbi-system':'shop-sys-bgsgs'}
        status=dict(conditions=[dict(type='Ready',status='True')])
        self.svc=dict(metadata=dict(namespace='lab',annotations=annotation),spec=dict(type='ClusterIP',selector=labels,trafficDistribution='PreferSameNode'))
        self.nodes=[dict(metadata=dict(name=n),status=status) for n in 'ab']
        self.pods=[dict(metadata=dict(name='shop-'+kind+'-'+n,namespace='lab',labels=tags,annotations=annotation),
                        spec=dict(nodeName=n),status=status)
                   for kind,tags in [('edge',labels),('clock',{'sbi-clock':'shop-sys-bgsgs'}),('gateway',{})] for n in 'ab']

        for p in self.pods:
            p['spec']['containers']=[dict(args=['--max-parallelism','2'],
                resources=dict(limits=dict(memory='512Mi')),readinessProbe=dict(httpGet=dict(path='/ready')),
                livenessProbe=dict(httpGet=dict(path='/health')),env=[dict(name=x,valueFrom=dict(secretKeyRef=dict(
                name='shop-sys-bgsgs-key-a',key='BGSGS_CLOCK_TOKEN' if x=='CLOCK' else x)))
                for x in (*r.REQUIRED,'CLOCK')])]

    def test_missing_alert(self):
        self.pods[0]['spec']['containers'][0]['env'].pop(-3)
        self.assertRaises(ValueError,self.check)

    def test_wrong_clock(self):
        self.pods[3]['spec']['containers'][0]['env'][-1]['valueFrom']['secretKeyRef']['name']='shop-sys-bgsgs-key-b'
        self.assertRaises(ValueError,self.check)

    def check(self):
        def k(_,kind,*args):
            return json.dumps({'nodes':dict(items=self.nodes),'pods':dict(items=self.pods),
                               'service/shop-sys-bgsgs':self.svc}[kind])
        return r.check(k,'shop','lab',self.op)

    def test_spread(self):
        self.assertEqual(self.check()['readyNodes'],dict(clock=2,gateway=2,edge=2))
        self.pods[1]['spec']['nodeName']='a'
        self.assertRaises(ValueError,self.check)

    def test_deleting_gateway(self):
        self.pods[-1]['metadata']['deletionTimestamp']='now'
        self.assertRaises(ValueError,self.check)

    def test_unready(self):
        self.nodes[1]['status']={}
        self.assertRaises(ValueError,self.check)

    def test_stale_revision(self):
        self.svc['metadata']['annotations'][r.REV]='c'*24
        self.assertRaises(ValueError,self.check)

    def test_peak_budget(self):
        self.assertEqual(self.check()['budget'],dict(pods=2,memoryMiB=1024,peakConnections=16))
        self.pods.extend([self.pods[0]]*3)
        self.assertRaises(ValueError,self.check)

    def test_probe_and_limit(self):
        c=self.pods[0]['spec']['containers'][0]
        for field in ('args','resources','livenessProbe','readinessProbe'):
            saved=c.pop(field)
            self.assertRaises(ValueError,self.check)
            c[field]=saved

    def test_remote_only_gateway(self):
        self.nodes.append(dict(metadata=dict(name='c'),status=self.nodes[0]['status']))
        self.pods[-1]['spec']['nodeName']='c'
        self.assertRaises(ValueError,self.check)
