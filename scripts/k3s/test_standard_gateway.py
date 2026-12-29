import base64
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import standard_gateway as g
from test_standard_entry import project


class Gateway(unittest.TestCase):
    def setUp(self):
        self.r = project()
        self.items = {}
        self.events = []
        self.keys = ['abc.xyz.'+c*43 for c in 'ab']
        def obj(name, **values):
            return dict(metadata=dict(name=name,namespace=self.r['namespace'],
                                       annotations={g.OWNER:self.r['operation']}), **values)
        self.items['secret/shop-storage-keys']=obj('shop-storage-keys',immutable=True,
            data={name:base64.b64encode(key.encode()).decode() for name,key in zip(('anon','service'),self.keys)})
        for i,(role,port) in enumerate(g.ROUTES.items(),1):
            self.items['service/shop-'+role]=obj('shop-'+role,
                spec=dict(type='ClusterIP',clusterIP='10.43.0.'+str(i),ports=[dict(port=port)]))
        self.cert=patch.object(g,'certificate',return_value=(b'certificate',b'private')).start()
        patch.object(g,'verify_tls').start()
        patch.object(g.auth,'include_path',return_value=Path('/not-present-fixture')).start()
        self.addCleanup(patch.stopall)

    def call(self, action, ref, *args, body=None, **kwargs):
        if action=='get':
            return json.dumps(self.items[ref]).encode() if ref in self.items else b''
        if action=='rollout':
            self.events.append(args[0])
            return
        v=json.loads(body)
        name=v['kind'].lower()+'/'+v['metadata']['name']
        if action=='create':
            self.assertNotIn(name,self.items)
            v['metadata']['uid']='uid-'+name
        else:
            self.assertEqual(action,'replace')
            self.assertEqual(v['metadata']['uid'],self.items[name]['metadata']['uid'])
            self.assertEqual(v['metadata']['resourceVersion'],self.items[name]['metadata']['resourceVersion'])
        v['metadata']['resourceVersion']=str(len(self.events)+1)
        self.items[name]=v
        self.events.append(name)

    def deploy(self, preview=False):
        return g.deploy(self.call,self.r,api_host='shop.test',preview=preview)

    def test_project_only_secret_and_private_port(self):
        self.assertTrue(self.deploy(True)['changed'])
        self.assertFalse(self.events)
        self.assertEqual(self.deploy(),{'changed':True,'port':18443})
        self.assertFalse(self.deploy()['changed'])
        for slot,ip in [('a','10.0.0.1'),('b','10.0.0.2')]:
            ref='shop-gateway-'+slot
            deployment=self.items['deployment/'+ref]
            self.assertNotIn(self.keys[1],json.dumps(deployment))
            pod=deployment['spec']['template']['spec']
            self.assertFalse(pod['automountServiceAccountToken'])
            self.assertEqual(pod['containers'][0]['ports'],[dict(containerPort=8443,hostIP=ip,hostPort=18443)])
            cfg=base64.b64decode(self.items['secret/'+ref]['data']['nginx.conf']).decode()
            self.assertEqual(cfg.count('if ($sbi_valid = 0) { return 401; }'),5)
            self.assertEqual(cfg.count('proxy_next_upstream off;'),8)
            self.assertIn('location = /auth/v1/callback',cfg)
            self.assertIn('realtime-dev.supabase-realtime:4000',cfg)
            self.assertIn('/socket/$1 break;',cfg)
            self.assertIn('(openapi|tenants) { return 403; }',cfg)
            self.assertIn(g.auth.MARK,cfg)
            self.assertIn(self.keys[0],cfg)
            self.assertIn('include /cfg/opaque.conf;',cfg)
            rest = cfg.split('location /rest/v1/ {',1)[1].split('proxy_pass',1)
            self.assertIn('keepalive_requests 64;',cfg)
            self.assertIn('proxy_set_header Connection "";',rest[0])
            self.assertIn('proxy_set_header Authorization $sbi_auth;',rest[0])
            self.assertIn('proxy_next_upstream off;',rest[0])
            self.assertTrue(rest[1].startswith(' http://sbi_rest/;'))
            self.assertIn('proxy_set_header Upgrade $http_upgrade;',cfg.split('location /realtime/v1/ {')[1])
            self.assertNotIn('proxy_pass http://$',cfg)

    def test_known_legacy_upload_routes_remain_unchanged(self):
        render=g.configuration
        with patch.object(g,"configuration",side_effect=lambda *a,**kw:render(*a,tus=False)):
            self.deploy()
        self.events.clear()
        self.assertFalse(self.deploy()["changed"])
        self.assertEqual(self.events,[])
        addresses=g.upstreams(self.call,self.r)
        current=render("shop.test","a",self.keys,addresses)
        self.assertIn(b"X-Forwarded-Prefix /storage/v1",current)
        self.items["secret/shop-gateway-a"]["data"]["nginx.conf"]=base64.b64encode(current).decode()
        with self.assertRaises(ValueError):
            self.deploy()
        self.assertEqual(self.events,[])

    def test_cert_redeployment_one_at_a_time(self):
        self.deploy()
        self.events.clear()
        self.cert.return_value=(b'new certificate',b'private')
        self.deploy()
        self.assertEqual(self.events,[f'{kind}/shop-gateway-{slot}' for slot in 'ba'
                         for kind in ('secret','deployment','deployment')])
        self.assertFalse(self.deploy()['changed'])

    def test_unknown_routes_and_unacknowledged_secret_edits_stop(self):
        self.deploy()
        self.events.clear()
        data=self.items["secret/shop-gateway-a"]["data"]
        old=data["nginx.conf"]
        data["nginx.conf"]=base64.b64encode(base64.b64decode(old)+b"# local override\n").decode()
        with self.assertRaisesRegex(ValueError,"Unrecognized"):
            self.deploy()
        data["nginx.conf"]=old
        data["opaque.conf"]=base64.b64encode(b"# local override").decode()
        with self.assertRaises(ValueError):
            self.deploy()
        self.assertFalse(self.events)

    def test_reject_drift_before_writes(self):
        self.deploy()
        self.events.clear()
        self.cert.return_value=(b'new certificate',b'private')
        self.items['deployment/shop-gateway-a']['spec']['template']['spec']['hostNetwork']=True
        with self.assertRaises(ValueError):
            self.deploy()
        self.assertFalse(self.events)

    def test_reject_cross_project_services(self):
        self.items['service/shop-rest']['metadata']['annotations'][g.OWNER]='b'*32
        with self.assertRaises(ValueError):
            self.deploy()
        self.assertFalse(self.events)


class Certificate(unittest.TestCase):
    def test_key_and_hostname(self):
        with tempfile.TemporaryDirectory() as root:
            key,crt=Path(root)/'key',Path(root)/'crt'
            def issue():
                subprocess.run(['openssl','req','-x509','-newkey','rsa:2048','-nodes','-days','1',
                    '-subj','/CN=shop.test','-addext','subjectAltName=DNS:shop.test',
                    '-keyout',str(key),'-out',str(crt)],stderr=subprocess.DEVNULL,check=True)
                return crt.read_bytes(),key.read_bytes()
            chain,private=issue()
            g.verify_tls('shop.test',chain,private)
            with self.assertRaises(ValueError):
                g.verify_tls('another.test',chain,private)
            with self.assertRaises(ValueError):
                g.verify_tls('shop.test',chain,issue()[1])
