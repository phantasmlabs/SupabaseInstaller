"""Upgrade a generated local Docker lab. Run from the private lab directory."""
from pathlib import Path
import copy
import json
import re

def patch(name, old, new):
    path = Path(name)
    text = path.read_text()
    if new in text:
        return
    if old not in text:
        raise ValueError((name, old))
    path.write_text(text.replace(old, new))

config = json.loads(Path('compose.yml').read_text())
services = config['services']
for role in ('pool','rt'):
    services[role+'-3'] = dict(copy.deepcopy(services[role+'-2']), profiles=['burst'])
services['pool-alt'] = dict(services['pool-front'],ports=['127.0.0.1:18434:5432','127.0.0.1:18544:6543'])
services['controller-alt'] = copy.deepcopy(services['controller'])
for name in ('controller','controller-alt'):
    services[name]['environment']['MEMBER']=name
Path('compose.yml').write_text(json.dumps(config,indent=2))
for file in ('pool.cfg','upstream.cfg','gateway.cfg'):
    p=Path(file)
    text=p.read_text()
    if not re.search('server (pool|rt)-3 ',text):
        text=re.sub(r'(?m)^  server (?:pool|rt)-2 .*$',lambda m:m[0]+'\n'+m[0].replace('-2','-3'),text)
        p.write_text(text)
c='controller.py'
patch(c,"project='ha.k3s-'", """import fcntl
leader_lock=open('/backups/controller.lock','a')
fcntl.flock(leader_lock,fcntl.LOCK_EX)
Path('/ops/active-controller').write_text(os.environ['MEMBER'])
project='ha.k3s-'""")
patch(c,"desired=2\n","desired=next((s['desired'] for s in read(ops/'status.json',{}).get('services',[]) if s['role']=='manager'),2)\n")
patch(c,"copies=[]","copies=[];links=[]")
patch(c,"SELECT application_name FROM pg_stat_replication","SELECT application_name,sync_state,pg_wal_lsn_diff(pg_current_wal_lsn(),replay_lsn) FROM pg_stat_replication")
patch(c,"copies=[r[0] for r in cur.fetchall()]","""links=[dict(name=n,mode=m,lag=None if lag is None else max(0,int(lag))) for n,m,lag in cur.fetchall() if n in ('node-a','node-b','node-c')]
                copies=[x['name'] for x in links]""")
patch(c,"replicas=copies,phase=","replicas=copies,links=links,phase=")
patch(c,"for i in (1,2):\n                try:\n                    with socket.create_connection((prefix+'-'+str(i),4000),timeout=.35):ready+=1","""for i in range(1,desired+1):
                try:
                    for port in ([5432,6543] if prefix=='pool' else [4000]):
                        with socket.create_connection((prefix+'-'+str(i),port),timeout=.35):pass
                    ready+=1""")
patch(c,"desired=2 if enabled[role] else 0,ready=ready,managed=False","desired=desired if enabled[role] else 0,ready=ready,managed=True")
patch(c,"r['pxname'] in ('gateway','panel','auth','storage'))","r['pxname'] in ('gateway','panel'))")
patch(c,"    save(ops/'status.json',snap)","""    host=read(ops/'runtime-host.json',{})
    if 0<=t-host.get('at',0)<25:
        snap['infrastructure']=host['infrastructure']
        snap['metrics']=host['metrics']
    snap['controller']=os.environ['MEMBER']
    save(ops/'status.json',snap)""")
p=Path(c)
p.write_text(re.sub(r'(    enabled=active_roles\(\)\n)+','    enabled=active_roles()\n',p.read_text()))
s='scale.py'
patch(s,"extra=[r+'-3' for r in roles]","extra=[r+'-3' for r in roles+['rt','pool']]")
patch(s,"for i in [1,2]:\n            cfg","for i in [1,2,3]:\n            cfg")
patch(s,"for i in [1,2]:\n        for role,service", "for i in ([1,2,3] if 'worker-3' in live else [1,2]):\n        for role,service")
patch(s,"        if unwanted:dc", """        for key,role in [('rt','realtime'),('pool','supavisor')]:
            if role not in disabled:needed.extend(f'{key}-{i}' for i in range(1,n+1))
        monitor.repair(state,live,dc)
        if unwanted:dc""")
patch(s,"elif n==2 and 'worker-3' in live", "elif n==2 and any(x in live for x in extra+['worker-3']) and all(x['ready']>=x['desired'] for x in state['services'] if x['role'] in ('realtime','supavisor'))")
patch(s,"    return subprocess.check_output(['docker','compose'", """    if args[0]=='exec' and 'controller' in args:
        try:
            return compose(*args)
        except subprocess.CalledProcessError:
            if 'cat' not in args and not any('print(p.read_text()' in a for a in args):raise
            return compose(*('controller-alt' if a=='controller' else a for a in args))
    return compose(*args)
def compose(*args):
    return subprocess.check_output(['docker','compose'""")
patch(s,"lock=open('scale.pid','a')","""lock=open('scale.pid','a')""")
patch(s,"fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)", """fcntl.flock(lock,fcntl.LOCK_EX)
import monitor
monitor.start()""")
patch('settings.py',"range(1,3 if role=='pool' else 4)","range(1,4)")



patch('lab','scale.py','scale_pair.py')
patch('lab','scale.pid','scale-pair.pid')


patch(c,"    if rate>=2:busy=t\n    target=3 if rate>=7 else 2 if t-busy>45 else desired","""    resources=read(ops/'runtime-host.json',{})
    fresh=0<=t-resources.get('at',0)<25
    cpu=max((sum(m['cpu'] for m in resources.get('metrics',[]) if m['name']==f'worker-{i}') for i in (1,2,3)),default=0) if fresh else 0
    if rate>=2 or cpu>=40 or not fresh:busy=t
    target=3 if rate>=7 or cpu>=85 else 2 if t-busy>45 else desired""")
patch(c,'API + dashboard ≥ 7 req/s · cooldown 45s','≥ 7 req/s or worker ≥ 0.85 CPU · cooldown 45s')

