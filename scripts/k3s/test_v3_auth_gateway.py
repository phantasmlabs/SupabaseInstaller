import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import v3_auth_gateway as g
import v3_dispatcher
import workloads
from v3_auth_keys_test import sample


class TestGateway(unittest.TestCase):
    def test_pinned_site_idempotence(self):
        b=dict(api='https://shop.test',operation='a'*32)
        old=' server_name shop.test;\n'*2+' listen 443 ssl;\n set $sbi_valid 0;\n'+g.MARK+g.HEADER*5
        new=g.render(old,b)
        self.assertEqual(new,g.render(new,b))
        self.assertEqual(new.count('proxy_set_header apikey'),5)
        with self.assertRaises(ValueError):
            g.render(new,dict(b,operation='b'*32))
        with self.assertRaises(ValueError):
            g.render(old.replace('shop.test','wrong.test'),b)

    def test_rules(self):
        b=sample('a')
        rule=g.rules(b).decode()
        self.assertIn(b['anonKeyAsymmetric'],rule)
        self.assertNotIn(b['jwtKeys'],rule)
        self.assertNotIn('set $sbi_valid',g.rules(None).decode())
        with self.assertRaises(ValueError):
            g.rules(dict(b,supabaseSecretKey='bad";'))

    def test_restore(self):
        with tempfile.TemporaryDirectory() as d:
            path=Path(d)/'site'
            path.write_bytes(b'old')
            with patch.object(g,'reload_site',side_effect=[ValueError(),None]) as reload:
                with self.assertRaises(ValueError):
                    g.update(path,b'old',b'new')
                self.assertEqual(reload.call_count,2)
            self.assertEqual(path.read_bytes(),b'old')

    @unittest.skipUnless(shutil.which('node'),'node not installed')
    def test_dispatcher(self):
        js=v3_dispatcher.with_public_key(workloads.DISPATCHER).split('Deno.serve(')[0].replace('__NAMES__','[]')
        src="""import assert from 'node:assert/strict';
const env={HA_EDGE_JWT_SECRET:"x".repeat(43)}
const Deno={env:{get:k=>env[k]}}
"""+js+"""
const pair=await crypto.subtle.generateKey({name:'ECDSA',namedCurve:'P-256'},true,['sign','verify'])
const publicKey=JSON.stringify({...await crypto.subtle.exportKey('jwk',pair.publicKey),alg:'ES256',kid:'test'})
const hmac=await crypto.subtle.importKey('raw',encoder.encode(env.HA_EDGE_JWT_SECRET),{name:'HMAC',hash:'SHA-256'},false,['sign'])
const enc=value=>Buffer.from(JSON.stringify(value)).toString('base64url')
async function test(es,exp=Date.now()){
 const body=enc({typ:'JWT',alg:es?'ES256':'HS256',kid:'test'})+'.'+enc({iss:es?'supabase':'supabase-manager',role:'anon',exp})
 const sig=await crypto.subtle.sign(es?{name:'ECDSA',hash:'SHA-256'}:'HMAC',es?pair.privateKey:hmac,encoder.encode(body))
 return authorized({headers:new Headers({authorization:'Bearer '+body+'.'+Buffer.from(sig).toString('base64url')})})
}
assert(await test(false))
assert(!await test(true))
env.HA_EDGE_EC_PUBLIC=publicKey
assert(await test(true))
assert(!await test(true,1))
env.HA_EDGE_EC_PREVIOUS=publicKey
delete env.HA_EDGE_EC_PUBLIC
assert(await test(true))
delete env.HA_EDGE_EC_PREVIOUS
assert(!await test(true))
assert(await test(false))
"""
        subprocess.run(['node','--input-type=module'],input=src.encode(),check=True)
