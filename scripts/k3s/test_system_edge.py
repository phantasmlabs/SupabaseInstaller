import json
from pathlib import Path
import subprocess
import tempfile
import unittest

import system_edge as edge
import standard_gateway as gateway
import workloads


class SystemEdge(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.bundle = self.root/'package'
        self.bundle.mkdir()
        self.src = b'x'*(edge.CHUNK+2)
        self.operation = 'a'*32
        self.manifest = dict(name='bgsgs', format=1, runtime=workloads.FUNCTIONS_IMAGE,
                             operation=self.operation, version='r1', bytes=len(self.src),
                             sha256=edge.digest(self.src))
        self.pub = self.root/'public.pem'
        self.secret = 'shop-sys-bgsgs-key-r1'

    def sign(self):
        def run(*args):
            subprocess.run(['openssl',*args],check=True,cwd=self.root,
                           stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        (self.bundle/'bgsgs.eszip').write_bytes(self.src)
        (self.bundle/'manifest.json').write_text(json.dumps(self.manifest))
        run('genrsa','-out','sign.pem','2048')
        run('rsa','-in','sign.pem','-pubout','-out','public.pem')
        run('dgst','-sha256','-sign','sign.pem','-out','package/manifest.sig','package/manifest.json')

    def test_signed_binding_and_tamper(self):
        self.sign()
        self.assertEqual(edge.verify(self.bundle,self.pub,self.operation),(self.manifest,self.src))
        with self.assertRaises(ValueError):
            edge.verify(self.bundle,self.pub,'b'*32)
        for name in ('manifest.json','bgsgs.eszip','manifest.sig'):
            file = self.bundle/name
            original = file.read_bytes()
            file.write_bytes(bytes([original[0]^1])+original[1:])
            with self.assertRaises(ValueError):
                edge.verify(self.bundle,self.pub,self.operation)
            file.write_bytes(original)

    def test_budget(self):
        def dep(name,count):
            return dict(metadata=dict(name=name,annotations={edge.OWNER:self.operation}),spec=dict(replicas=count))
        current = [dep('a',2),dep('b',2),dep('c',0)]
        self.assertEqual(edge.budget(current,'b',2,self.operation),
                         dict(pods=4,memoryMiB=2048,peakConnections=32))
        self.assertRaises(ValueError,edge.budget,current,'c',2,self.operation)
        self.assertRaises(ValueError,edge.budget,current,'b',2,'b'*32)

    def test_limit(self):
        self.sign()
        with (self.bundle/'bgsgs.eszip').open('ab') as f:
            f.truncate(edge.MAX+1)
        with self.assertRaises(ValueError):
            edge.verify(self.bundle,self.pub,self.operation)

    def test_isolated_plan(self):
        def plan(keys=edge.REQUIRED,secret=self.secret):
            return edge.plan('demo','shop',self.manifest,self.src,secret,keys)
        maps, dep, svc = plan()
        self.assertEqual(len(maps),3)
        self.assertTrue(all(m['immutable'] for m in maps))
        pod = dep['spec']['template']['spec']
        self.assertFalse(pod['automountServiceAccountToken'])
        env = pod['containers'][0]['env']
        self.assertEqual({x['valueFrom']['secretKeyRef']['name'] for x in env if 'valueFrom' in x},{self.secret})
        self.assertNotIn('HA_EDGE_JWT_SECRET',maps[-1]['data']['main.index.ts'].split('envVars:')[1])
        self.assertEqual(svc['spec']['selector'],dep['spec']['selector']['matchLabels'])
        self.assertNotEqual(plan(secret='shop-sys-bgsgs-key-r2')[2]['spec']['selector'],svc['spec']['selector'])
        for keys in (edge.REQUIRED-{'BGSGS_DATABASE_URL'},edge.REQUIRED|{'PATH'}):
            with self.assertRaises(ValueError):
                plan(keys)
        with self.assertRaises(ValueError):
            plan(secret='shop-functions')

    def test_ordinary_boundary(self):
        fn = self.root/'ordinary'/'bgsgs'
        fn.mkdir(parents=True)
        file = fn/'index.ts'
        file.write_bytes(b'x'*16384)
        self.assertNotIn('sys-bgsgs',json.dumps(workloads.render('demo','shop','ordinary',fn.parent)))
        file.write_bytes(b'x'*16385)
        with self.assertRaises(ValueError):
            workloads.render('demo','shop','ordinary',fn.parent)

    def test_gateway_opt_in(self):
        addresses = {key:'10.0.0.1:'+str(port) for key,port in gateway.ROUTES.items()}
        def render():
            return gateway.configuration('example.test','a',[],addresses).decode()
        self.assertNotIn('bgsgs',render())
        addresses['system-bgsgs']='10.0.0.2:9000'
        route = render().split('location ^~ /functions/v1/bgsgs/')[1]
        self.assertIn('proxy_pass http://10.0.0.2:9000/bgsgs/',route)
        self.assertIn('if ($sbi_valid = 0) { return 401; }',route)
        self.assertIn('proxy_next_upstream off;',route)
