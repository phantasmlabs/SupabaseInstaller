"""Publish only aggregate metrics and known service names."""
import subprocess
import json
import threading
import time
import re

GROUPS={

    'router':['router','router-alt'],'sql':['pool-front','pool-alt'],
    'managerBackend':['live/manager-1','live/manager-2'],
    'dcs':['dcs-a','dcs-b','dcs-c'],'studio':['studio'],'meta':['meta'],
    'controller':['controller','controller-alt'],
    'backup':['recovery/recovery-1','recovery/recovery-2'],
    'provisioner':['live/provisioner-1'],'studioEntry':['studio-entry'],
    'oauth':['live/oauth-gateway-1','live/oauth-gateway-b-1']
}
def name(key):
    if '/' in key:return 'sbi-'+key.replace('/','-')
    return 'sbi-full-'+key+'-1'

def sample():
    def docker(*args):
        return subprocess.check_output(['docker',*args],timeout=12,text=True).splitlines()
    live=dict(line.split('|',1) for line in docker('ps','--filter','name=sbi-','--format','{{.Names}}|{{.Status}}'))
    infra=[]
    from pathlib import Path
    if Path("objects-enabled").exists():GROUPS["objectPool"]=["objects1","objects2","objects3","objects4"]
    for role,keys in GROUPS.items():
        up=[k for k in keys if name(k) in live and '(' not in live[name(k)].replace('(healthy)','')]
        infra.append(dict(role=role,instances=up,desired=len(keys)))
    metrics=[]
    for line in docker('stats','--no-stream','--format','{{.Name}}|{{.CPUPerc}}|{{.MemUsage}}'):
        n,cpu,mem=line.split('|')
        match=re.fullmatch(r'sbi-full-(node-[abc]|(?:auth|storage|rest|gateway|upstream|panel|worker|edge)-[123])-1',n)
        if not match:continue
        service=match[1]
        node=service if service.startswith('node-') else 'worker-'+service[-1]
        memory=re.match(r'([0-9.]+)([GMKk]?i?B)',mem)
        if not memory:continue
        size=float(memory[1])*dict(GiB=1024,MiB=1,KiB=1/1024,kiB=1/1024,B=1/1048576).get(memory[2],1)
        metrics.append(dict(name=node,service=service,cpu=float(cpu.rstrip('%')),memory=round(size,2)))
    payload=json.dumps(dict(at=int(time.time()),infrastructure=infra,metrics=metrics))
    for host in ('controller','controller-alt'):
        if name(host) in live:
            docker('exec','-u','postgres',name(host),'python3','-c',
              "import pathlib,sys;p=pathlib.Path('/ops/runtime-host.new');p.write_text(sys.argv[1]);p.replace('/ops/runtime-host.json')",payload)
            return

def loop():
    while True:
        try:sample()
        except Exception as e:print('monitor',type(e).__name__,flush=True)
        time.sleep(4)

def start():
    threading.Thread(target=loop,daemon=True).start()


# A backend may remain alive with a broken PostgreSQL connection after promotion.
# Wait for a stable writer, require consecutive failed samples and restart one
# backend at a time. Never recycle healthy siblings or a disabled service.
failed={}
last_restart={}
def repair(snapshot,live,dc):
    now=time.monotonic()
    db=snapshot['database']
    if db['primary'] not in ('node-a','node-b','node-c') or not db['replicas']:
        failed.clear()
        return
    for service in snapshot['services']:
        if service['role'] not in ('rest','storage','auth','functions','gateway'):continue
        prefix={'functions':'edge'}.get(service['role'],service['role'])
        for i in range(1,service['desired']+1):
            name=f'{prefix}-{i}'
            worker=next((n for n in snapshot['nodes'] if n['name']==f'worker-{i}'),None)
            if name not in live or not worker or any(w['role']==service['role'] and w['ready'] for w in worker['workloads']):
                failed.pop(name,None)
                continue
            if now-failed.setdefault(name,now)<8 or now-last_restart.get(name,-100)<60:continue
            last_restart[name]=now
            print('recovering',name,flush=True)
            dc('restart','-t','8',name)
            return

