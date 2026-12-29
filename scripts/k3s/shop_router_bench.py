"""Compare single-pod REST admission locally, without K3s, replica reads or cloud access."""
import argparse
import base64
import contextlib
import hmac
import json
import os
from pathlib import Path
import secrets
import subprocess
import time
import urllib.request
import uuid

import shop_catalog_v3
import shop_client

ROOT = Path(__file__).resolve().parent
CASES = [('before', 'sbi_shop_baseline'), ('after', 'sbi_shop_adaptive')]


def docker(*args, data=None, env=None):
    return subprocess.check_output(['docker', *args], input=data, text=True, timeout=45,
                                   env=dict(os.environ, **(env or {}))).strip()


def token(secret, schema, user):
    def encode(data):
        return base64.urlsafe_b64encode(data).rstrip(b'=')
    claims = dict(role='authenticated', sub=str(uuid.uuid4()), shop_run=schema,
                  shop_user=user, exp=int(time.time()) + 300)
    payload = encode(b'{"alg":"HS256","typ":"JWT"}') + b'.' + encode(json.dumps(claims).encode())
    return (payload + b'.' + encode(hmac.digest(secret.encode(), payload, 'sha256'))).decode()


def compare(stack, reverse, baseline=None):
    network = 'p4-' + secrets.token_hex(6)
    docker('network', 'create', network)
    stack.callback(docker, 'network', 'rm', network)

    def create(name, env, image, *args):
        flags = [arg for key in env for arg in ('-e', key)]
        cid = docker('run', '--pull=never', '--rm', '-d', '--name', network + name,
                     '--network', network, *args, *flags, image, env=env)
        stack.callback(docker, 'rm', '-fv', cid)
        return cid

    secret = secrets.token_hex(32)
    pwd = secrets.token_hex(24)
    pg = create('pg', dict(POSTGRES_PASSWORD=pwd), 'postgres:16', '--cpus=2')
    for _ in range(80):
        if 'accepting' in docker('exec', pg, 'sh', '-c', 'pg_isready -h 127.0.0.1 || true'):
            break
        time.sleep(.25)
    else:
        raise RuntimeError('PostgreSQL startup timeout')

    def query(sql):
        return docker('exec', '-i', pg, 'psql', '-U', 'postgres', '-Atq', '-v', 'ON_ERROR_STOP=1', data=sql)

    seed = (ROOT / 'shop_fixture.sql').read_text()
    query("create role authenticated; create role anon; create role service_role;"
          f"create role api login password '{pwd}'; grant authenticated,anon to api;" +
          ''.join(shop_catalog_v3.catalog_fixture(seed.replace('sbi_shop_example', s)) for _, s in CASES))
    admin = dict(PGRST_ADMIN_SERVER_PORT='3001') if baseline else {}
    extra = ['-p','127.0.0.1::3001'] if baseline else []
    rest = create('rest', dict(**admin, PGRST_DB_URI=f'postgres://api:{pwd}@{network}pg/postgres',
                  PGRST_DB_SCHEMAS='public', PGRST_DB_ANON_ROLE='anon', PGRST_DB_POOL='4',
                  PGRST_DB_POOL_ACQUISITION_TIMEOUT='2', PGRST_JWT_SECRET=secret, PGRST_LOG_LEVEL='error'),
                  'postgrest/postgrest:v14.18', '--cpus=1', '-p', '127.0.0.1::3000', *extra)
    port = docker('port', rest, '3000/tcp').split(':')[-1]
    for _ in range(25):
        try:
            with urllib.request.urlopen('http://127.0.0.1:' + port + '/', timeout=1):
                break
        except OSError:
            time.sleep(.2)
    else:
        raise RuntimeError('REST startup timeout')
    for label, schema in reversed(CASES) if reverse else CASES:
        print(label)
        script = """require('./shop_gateway.cjs').serve(
          ['local','local',process.argv[1],'127.0.0.1','38761','plain'],
          {port:Number(process.argv[2]),routed:process.argv[3]==='after'})"""
        args = [schema, port, label]
        if baseline:
            # Both arms use the same RPC adapter, connection budget and seed.
            args += [docker('port', rest, '3001/tcp').split(':')[-1],
                     str(baseline.resolve() if label == 'before' else ROOT)]
            script = """const path=require('node:path')
            const load=file=>require(path.join(process.argv[5],file))
            const dispatcher=load('rest_dispatch.cjs').createDispatcher({
              poolSize:4,headroom:0,port:Number(process.argv[2]),
              readyPort:Number(process.argv[4]),endpoints:['127.0.0.1']})
            const proxy=load('rest_proxy.cjs').createProxy(dispatcher)
            proxy.listen(0,'127.0.0.1',()=>require('./shop_gateway.cjs').serve(
              ['local','local',process.argv[1],'127.0.0.1','38761','plain'],
              {port:proxy.address().port,routed:false}))"""
        p = subprocess.Popen(['node', '-e', script, *args], cwd=ROOT,
                             stdout=subprocess.PIPE, text=True)
        try:
            if p.stdout.readline().strip() != 'ready':
                raise RuntimeError('gateway failed')
            ok = shop_client.run('/rpc/' + schema, 38761, [token(secret, schema, i) for i in range(1000)],
                                 shop_client.STAGES[:4])
        finally:
            p.terminate()
            print(p.communicate(timeout=6)[0])
        totals, mismatch = query(f"""
            select count(*)-100000,count(distinct id)-100000,
              (select sum(1000-stock) from {schema}.products) from {schema}.orders;
            select count(*) from {schema}.products p left join
              (select product,count(*) n from {schema}.orders where id>100000 group by product)t
              on p.id=t.product where 1000-stock<>coalesce(n,0);
        """).splitlines()
        print(totals, mismatch)
        if len(set(totals.split('|'))) != 1 or mismatch != '0' or not ok:
            raise RuntimeError('ledger mismatch or client stop condition')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--reverse', action='store_true')
    parser.add_argument('--gateway-baseline', type=Path,
                        help='execute trusted prior rest_dispatch.cjs and rest_proxy.cjs from this directory vs current')
    args = parser.parse_args()
    with contextlib.ExitStack() as stack:
        compare(stack, args.reverse, args.gateway_baseline)
