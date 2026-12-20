import base64
import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import checkpoint
import v3_auth_keys as k


HS=b's'*48
B=dict(operation='1'*32,name='shop',namespace='ns',cluster='live')
ID=dict(project='ha.k3s-'+B['operation'],cluster='live',namespace='ns',application='shop')


def sample(seed):
    def value(n):
        return k.encode(seed.encode()*n)
    pub=dict(kty='EC',kid=value(16),use='sig',key_ops=['verify'],alg='ES256',ext=True,crv='P-256',x=value(32),y=value(32))
    priv=dict(pub,d=value(32),key_ops=['sign','verify'])
    hs=dict(kty='oct',k=k.encode(HS),alg='HS256')
    bundle=dict(jwtKeys=json.dumps([priv,hs]),jwtJwks=json.dumps(dict(keys=[pub,hs])))
    for key,prefix in [('supabasePublishableKey','sb_publishable_'),('supabaseSecretKey','sb_secret_')]:
        raw=prefix+seed*22
        bundle[key]=raw+'_'+k.encode(hashlib.sha256(('supabase-self-hosted|'+raw).encode()).digest())[:8]
    for key,role in k.TOKENS.items():
        header=dict(alg='ES256',typ='JWT',kid=pub['kid'])
        claims=dict(role=role,iss='supabase',iat=1,exp=1+5*365*86400)
        bundle[key]='.'.join([k.encode(json.dumps(v).encode()) for v in (header,claims)]+[value(64)])
    return bundle


class Fake:
    def __init__(self):
        self.items={'namespace/kube-system':dict(metadata=dict(uid='live'))}
        self.actions=[]
        self.failure=None
        def meta(name):
            return dict(namespace='ns',name=name,uid=name+'-uid',resourceVersion='1',annotations={k.OWNER:B['operation']})
        self.items['secret/shop-api']=dict(metadata=meta('shop-api'),immutable=True,
            data=dict(PGRST_JWT_SECRET=base64.b64encode(HS).decode()))
        for role in k.CONSUMERS:
            ref='shop-api' if role in ('rest','functions') else 'shop-'+role+'-keys'
            name=k.LEGACY.get(role,'PGRST_JWT_SECRET')
            env=[dict(name=name,valueFrom=dict(secretKeyRef=dict(name=ref,key='PGRST_JWT_SECRET'))),dict(name='OTHER',value='same')]
            self.items['deployment/shop-'+role]=dict(metadata=meta('shop-'+role),spec=dict(
                replicas=1,template=dict(spec=dict(containers=[dict(name=role,env=env)]))))

    def call(self,action,ref,*args,body=None,timeout=None):
        self.actions.append((action,ref))
        if action=='get':
            return json.dumps(self.items[ref]).encode()
        if action=='create':
            obj=json.loads(body)
            name=obj['metadata']['name']
            obj['metadata']['uid']=name+'-uid'
            obj['data']={key:base64.b64encode(v.encode()).decode() for key,v in obj.pop('stringData').items()}
            self.items['secret/'+name]=obj
            return json.dumps(obj).encode()
        if action=='rollout':
            return b''
        assert action=='patch' and '--patch-file=/dev/stdin' in args
        obj=self.items[ref]
        uid,rv,env=json.loads(body)
        assert uid['value']==obj['metadata']['uid'] and rv['value']==obj['metadata']['resourceVersion']
        assert env['path']=='/spec/template/spec/containers/0/env'
        obj['spec']['template']['spec']['containers'][0]['env']=env['value']
        obj['metadata']['resourceVersion']=str(int(rv['value'])+1)
        if ref==self.failure:
            self.failure=None
            raise TimeoutError()


class Keys(unittest.TestCase):
    def setUp(self):
        verifier=patch('v3_auth_keys.authenticate',side_effect=k.check)
        verifier.start()
        self.addCleanup(verifier.stop)
        tmp=tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root=Path(tmp.name)
        self.history=root/'history'
        self.state=root/'state'
        with checkpoint.locked(self.state) as j:
            j.write(dict(B,identity=dict(cluster='live')))
        self.fake=Fake()
        self.gateway=[]
        self.exe=k.Executor(B,self.state,self.history,'/cfg',lambda binding,bundle:self.gateway.append(bundle))
        self.exe.call=self.fake.call

    def change(self,kind,seed='a',interrupt=False):
        req=dict(ID,action='changeKeys',change=dict(revision=0,key=kind,value=json.dumps(sample(seed))))
        with patch('v3_auth_keys.threading.Thread'):
            token=self.exe.handle(req)
        job=checkpoint.snapshot(self.history)
        self.assertEqual(token['operationId'],job['operationId'])
        self.assertNotIn('sb_secret_',json.dumps(job))
        if interrupt:
            with checkpoint.locked(self.history) as j:
                j.write(dict(job,status='pending'))
        self.exe.execute()
        return checkpoint.snapshot(self.history)

    def test_roundtrip(self):
        job=self.change('migrate')
        self.assertEqual(job['status'],'applied')
        self.assertEqual(self.gateway[-1],sample('a'))
        self.fake.actions.clear()
        job=self.change('rotate-api','b')
        self.assertFalse(any(a=='patch' for a,_ in self.fake.actions))
        self.assertEqual(self.gateway[-1]['jwtKeys'],sample('a')['jwtKeys'])
        self.assertNotEqual(job['current'],job['active'])
        job=self.change('rotate-signing','c')
        self.assertEqual(job['status'],'applied')
        self.assertEqual(self.gateway[-1]['jwtKeys'],sample('c')['jwtKeys'])
        for name,field in k.OPAQUE.items():
            self.assertEqual(self.exe.handle(dict(ID,action='readKey',name=name))['secret'],sample('b')[field])
        for role in k.CONSUMERS:
            c=self.fake.items['deployment/shop-'+role]['spec']['template']['spec']['containers'][0]
            self.assertEqual(k.refs(c,role,'shop'),k.targets('shop',role,job['active']['name']))
            self.assertIn(dict(name='OTHER',value='same'),c['env'])
            self.assertNotIn('sb_secret_',json.dumps(c))

    def test_unknown_write_result(self):
        self.fake.failure='deployment/shop-auth'
        self.assertEqual(self.change('migrate')['status'],'rolled-back')
        self.assertIsNone(self.gateway[-1])
        self.change('migrate')
        self.change('rotate-api','b')
        prior=self.gateway[-1]
        self.fake.failure='deployment/shop-functions'
        self.assertEqual(self.change('rotate-signing','c')['status'],'rolled-back')
        self.assertEqual(prior,self.gateway[-1])
        self.assertEqual(self.change('rotate-signing','c',True)['status'],'rolled-back')
        self.assertEqual(prior,self.gateway[-1])

    def test_wrong_input(self):
        for bad in [dict(ID,action='readKey',name='jwtKeys'),dict(ID,action='readKey',name='secret-api-key',extra='x'),
                    dict(ID,action='readKey',name='secret-api-key',namespace='else')]:
            with self.assertRaises(ValueError):
                self.exe.handle(bad)
        b=sample('a')
        with self.assertRaises(ValueError):
            k.check(b,b'x'*48)
        for key in ('jwtJwks','supabaseSecretKey','anonKeyAsymmetric'):
            with self.assertRaises(ValueError):
                k.check(dict(b,**{key:b[key]+'x'}),HS)
        with self.assertRaises(ValueError):
            self.change('rotate-signing')
        self.assertFalse(any(a!='get' for a,_ in self.fake.actions))

    def test_preflight_read_only(self):
        with patch('release.kubectl',return_value=self.fake.call):
            self.assertTrue(k.preflight(B,self.state,'/cfg')['ready'])
            self.fake.items['deployment/shop-functions']['metadata']['annotations'][k.OWNER]='wrong'
            with self.assertRaises(ValueError):
                k.preflight(B,self.state,'/cfg')
        self.assertTrue(all(a=='get' for a,_ in self.fake.actions))


class Verification(unittest.TestCase):
    def test_verify_pair_and_tokens(self):
        try:
            from cryptography.hazmat.primitives import hashes
            from cryptography.hazmat.primitives.asymmetric import ec, utils
            from cryptography.exceptions import InvalidSignature
        except ImportError:
            self.skipTest('requires executor cryptography dependency')
        b=sample('a')
        private=ec.generate_private_key(ec.SECP256R1())
        numbers=private.private_numbers()
        def field(n):
            return k.encode(n.to_bytes(32,'big'))
        for key in ('jwtKeys','jwtJwks'):
            obj=json.loads(b[key])
            item=obj[0] if key=='jwtKeys' else obj['keys'][0]
            item.update(x=field(numbers.public_numbers.x),y=field(numbers.public_numbers.y))
            if key=='jwtKeys':
                item.update(d=field(numbers.private_value))
            b[key]=json.dumps(obj)
        for name in k.TOKENS:
            msg=b[name].rsplit('.',1)[0]
            r,s=utils.decode_dss_signature(private.sign(msg.encode(),ec.ECDSA(hashes.SHA256())))
            b[name]=msg+'.'+k.encode(r.to_bytes(32,'big')+s.to_bytes(32,'big'))
        k.authenticate(b,HS)
        with self.assertRaises(InvalidSignature):
            k.authenticate(dict(b,anonKeyAsymmetric=sample('a')['anonKeyAsymmetric']),HS)
