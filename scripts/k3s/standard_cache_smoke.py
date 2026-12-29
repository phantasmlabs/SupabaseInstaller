"""Three-node offline lab: real TLS, REST, PostgreSQL, Redis and Sentinel."""
from collections import Counter
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import time
sys.path.insert(0,str(Path(__file__).resolve().parent))
import core_pg
import p8_control as lab
import standard_cache as cache
import standard_entry_smoke
import standard_redis_smoke
import starter_manager_smoke
import v3_smoke


def sql(call,record,query):
    name=record['evolution']['ha']['database']['failover']['primary']
    return core_pg.sql(call,name,'supabase_admin',query)


def prepare(call,record,root):
    layout=record['evolution']['ha']['identity']
    src=Path(__file__).resolve().parent/'standard_cache_agent'
    work=root/'cache-build'
    work.mkdir()
    env=dict(os.environ,GOOS='linux',GOARCH=lab.docker('version','--format','{{.Server.Arch}}'),CGO_ENABLED='0')
    subprocess.run(['go','build','-trimpath','-o',str(work/'cache'),'.'],cwd=src,env=env,check=True)
    shutil.copy(src/'Dockerfile',work/'Dockerfile')
    lab.docker('build','--network=none','-t',cache.IMAGE,str(work))
    archive=root/'cache-image'
    lab.docker('save','-o',str(archive),cache.IMAGE,'redis:7.4-alpine')
    for n in [layout['db'],layout['replicas'][0],layout['witness']]:
        with archive.open('rb') as f:
            lab.docker('exec','-i',n['name'],'ctr','images','import','-',stdin=f)
    sql(call,record,"""CREATE TABLE IF NOT EXISTS public.products(id int PRIMARY KEY);
        GRANT SELECT ON public.products TO anon; TRUNCATE public.products;
        INSERT INTO public.products VALUES (1);""")
    print('cache images loaded, public fixture ready',flush=True)


def verify(call,record,client,addr):
    def query(statement):
        return sql(call,record,statement)
    def get(value,extra=(),path='products'):
        response=lab.docker('exec',client,'curl','--silent','--max-time','8','--cacert','/tmp/crt',
            '--resolve','shop.test:443:'+addr,'-H','@/tmp/auth','-i',*extra,'https://shop.test/rest/v1/'+path)
        head,_,body=response.replace('\r','').partition('\n\n')
        assert ' 200 ' in head and json.loads(body)==([{'id':value}] if value else []),head[:50]
        status=re.search(r'(?im)^x-sbi-cache: (\w+)',head)
        return status[1] if status else 'DIRECT'
    lab.wait(lambda:get(1)=='HIT',60)
    assert get(1,('-H','Cookie: test=yes')) in ('DIRECT','BYPASS')
    assert get(1,path='products?select=id')=='DIRECT'
    assert get(102,path='starter_orders?order=id.desc&limit=1')=='DIRECT'
    query("BEGIN; UPDATE public.products SET id=2; ROLLBACK")
    assert get(1)=='HIT'
    query("UPDATE public.products SET id=3")
    assert get(3)=='MISS' and get(3)=='HIT'
    query('DELETE FROM public.products')
    assert get(None)=='MISS'
    query('INSERT INTO public.products VALUES (4)')
    assert get(4)=='MISS'
    query('TRUNCATE public.products')
    assert get(None)=='MISS'
    print('rollback preserved hit, update/delete/insert/truncate invalidated; orders and filters bypassed',flush=True)
    query('INSERT INTO public.products VALUES (5)')
    raw=lab.docker('exec',client,'sh','-ec','''
      d=$(mktemp -d)
      export d
      export addr="$1"
      seq 1 16 | xargs -P16 -n1 sh -ec '
        curl -fsS --max-time 8 --cacert /tmp/crt --resolve shop.test:443:$addr -H @/tmp/auth \
          -D "$d/h$0" https://shop.test/rest/v1/products -o "$d/b$0"
        grep -q "\"id\":5" "$d/b$0" || grep -q "id.*5" "$d/b$0"'
      grep -hiE "^X-(SBI-Cache|Gate):" "$d"/h*
    ''','burst',addr)
    counts=Counter(re.findall(r'(?im)^x-sbi-cache: (\w+)',raw))
    gates=Counter(re.findall(r'(?im)^x-gate: (\w+)',raw))
    print('cold burst',dict(counts),dict(gates),flush=True)
    assert counts['MISS']==1 and counts['HIT']+counts['COALESCED']==15 and len(gates)==2
    def during():
        query('UPDATE public.products SET id=6')
        lab.wait(lambda:get(6)=='HIT',45)
        print('new version served by elected Redis primary',flush=True)
    verify_voters=standard_redis_smoke.verify(call,record,during=during)
    lab.wait(lambda:get(6)=='HIT',45)
    query('ALTER TABLE public.products ENABLE ROW LEVEL SECURITY')
    try:
        assert get(None)=='BYPASS'
    finally:
        query('ALTER TABLE public.products DISABLE ROW LEVEL SECURITY')
    print('RLS enabled, shared read disabled, anonymous policy respected',flush=True)
    deps=['deployment/shop-redis-'+slot for slot in 'ab']
    call('scale',*deps,'--replicas=0')
    try:
        lab.wait(lambda:all(not json.loads(call('get',d,'-o','json'))['status'].get('readyReplicas') for d in deps))
        query('UPDATE public.products SET id=7')
        lab.wait(lambda:get(7)=='BYPASS',30)
        assert get(102,path='starter_orders?order=id.desc&limit=1')=='DIRECT'
        print('both Redis instances offline, committed version served directly',flush=True)
    finally:
        call('scale',*deps,'--replicas=1')
    lab.wait(lambda:get(7)=='HIT',90)
    verify_voters()
    print('cache warmed again after complete outage',flush=True)
    query('REVOKE SELECT ON public.products FROM anon')
    try:
        code=lab.docker('exec',client,'curl','-s','--cacert','/tmp/crt','--max-time','5','--resolve',
                        'shop.test:443:'+addr,'-H','@/tmp/auth','https://shop.test/rest/v1/products','-o','/dev/null','-w','%{http_code}')
        assert code in ('401','403','404'),code
    finally:
        query('GRANT SELECT ON public.products TO anon')
    print('permission revocation did not return cached data',flush=True)


def exercise(call,args,journal,action='all'):
    if action=='sql':
        return cache.install(call,journal.read(),'products')
    standard_entry_smoke.exercise(call,args,journal,'cache')


def drill(call,args,journal,join):
    starter_manager_smoke.verify(call,args,journal,join)
    exercise(call,args,journal)


if __name__=='__main__':
    v3_smoke.run(drill,evolving=True,starter=True,mixed_mib=2048)
