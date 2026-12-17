"""Upgrade the existing local-lab compose definition, preserving data services."""
from pathlib import Path
import json,copy,os,re
os.umask(0o077)
base=Path('prev2')
config=json.loads((base/'compose.yml').read_text())
s=config['services']
hap=(base/'haproxy.cfg').read_text()
prefix=hap[:hap.index('frontend api')]
api=hap[hap.index('frontend api'):]
api=api[:api.index('frontend private_rest')]+api[api.rindex('backend rest'):]
api=api.replace(':8080',':8088')
roles={'auth':9999,'storage':5000,'rest':3000,'edge':9000,'gateway':8088,'panel':8080}
def pool(role):
    return ''.join(f'  server {role}-{i} worker-{i}:{roles[role]} check\n' for i in range(1,4))
for role in list(roles)[:4]:
    api=re.sub(r'(  server '+role+r'[^\n]*\n)+',pool(role),api)
Path('gateway.cfg').write_text(prefix[:prefix.index('listen writer')]+api)
entry=prefix
for role,path,port in zip(roles,('/health','/status','/replication_check?limit=0','/health','/auth/v1/health','/health/ready'),(9999,5000,3000,9000,8080,8081)):
    entry+=f'listen {role}\n  mode http\n  bind :{port}\n  option httpchk GET {path}\n'+pool(role)
Path('entry.cfg').write_text(entry)
router=s['router']
router['volumes']=['./entry.cfg:/usr/local/etc/haproxy/haproxy.cfg:ro']
router['networks']={'apps':{'ipv4_address':'172.30.190.11'},'front':{},'lab':{}}
router['ports']=['127.0.0.1:18089:8080','127.0.0.1:18088:8081']
alt=s['router-alt']=copy.deepcopy(router)
alt['networks']['apps']={'aliases':['router']}
alt['ports']=['127.0.0.1:18091:8080','127.0.0.1:18090:8081']
config['volumes']['ipc']={'external':True,'name':'sbi-live_manager-ipc'}
templates={'auth':s.pop('auth'),'storage':s.pop('storage'),'rest':s.pop('rest-b'),
'gateway':dict(image=router['image'],volumes=['./gateway.cfg:/usr/local/etc/haproxy/haproxy.cfg:ro']),
'panel':dict(image='supabase-manager:sbi-live',command=['serve-front'],read_only=True,cap_drop=['ALL'],security_opt=['no-new-privileges:true'],volumes=['ipc:/run/manager-ha:ro'])}
del s['rest-c']
for i in range(1,4):
    node=f'worker-{i}'
    s[node]=dict(image='nginx:alpine',entrypoint=['sleep','infinity'],networks=['apps'],restart='unless-stopped',cap_drop=['ALL'],read_only=True)
    templates['edge']=s.pop(f'edge-{i}')
    for key,t in templates.items():
        item=s[f'{key}-{i}']=copy.deepcopy(t)
        item.pop('networks',None)
        item.update(network_mode='service:'+node,restart='unless-stopped')
        if i==3:item['profiles']=['burst']
binding=json.load(open('binding.json'))
binding['storageIP']=binding['authIP']
Path('binding.json').write_text(json.dumps(binding))
Path('compose.yml').write_text(json.dumps(config,indent=2))
src=(base/'controller.py').read_text().replace('desired=1','desired=2').replace("f'{desired} {version}","f'3 {version}")
src=src[:src.index('    with urllib.request.urlopen(\'http://router:8404')]+'''
    stats=[]
    for host in ['172.30.190.11','router-alt']:
        try:
            with urllib.request.urlopen('http://'+host+':8404/stats;csv',timeout=1) as res:
                stats.extend(csv.DictReader(res.read().decode().lstrip('# ').splitlines()))
        except OSError:pass
    if not stats:raise RuntimeError('No stats')
    up={r['svname'] for r in stats if r['status'].startswith('UP')}
    t=time.time()
    hits=sum(int(r['stot']) for r in stats if r['svname']=='FRONTEND' and r['pxname'] in ('gateway','panel','auth','storage'))
    rate=max(0,(hits-last)/max(1,t-last_time)) if last_time else 0
    last,last_time=hits,t
    if rate>=2:busy=t
    target=3 if rate>=7 else 2 if t-busy>45 else desired
    signal='hold'
    if target!=desired:
        signal='up' if target>desired else 'down'
        event(f'Docker workers {desired} → {target}','worker-3','compute')
        desired=target
'''+src[src.index('    nodes=[]'):]
src=src[:src.index('    for role,names')]+'''
    roles=dict(auth='auth',storage='storage',rest='rest',edge='functions',gateway='gateway',panel='manager')
    for i in range(1,4):
        workloads=[dict(role=v,ready=1,running=1) for k,v in roles.items() if f'{k}-{i}' in up]
        if i<=desired or workloads:
            nodes.append(dict(name=f'worker-{i}',control=False,ready=len(workloads)==len(roles),schedulable=True,workloads=workloads))
    for k,v in roles.items():
        services.append(dict(role=v,desired=desired,ready=sum(f'{k}-{i}' in up for i in range(1,4)),managed=True,rps=sum(int(r['rate'] or 0) for r in stats if r['pxname']==k and r['svname']=='FRONTEND') if k in ('gateway','panel') else None))
'''+src[src.index("    services.append(dict(role='database'"):]
src=re.sub("reason='Edge Functions[^']*'","reason='2–3 Docker workers · API + dashboard ≥ 7 req/s · cooldown 45s'",src)
Path('controller.py').write_text(src)
src=src.replace('def handle(req):',Path('settings.py').read_text()+'\ndef handle(req):').replace("    if a=='history':","    if a=='settings':return runtime_settings(req)\n    if a=='history':")
src=src.replace('version=digest(reg)',"version=digest([reg,'settings-v1'])").replace("script=data['main.index.ts']",'''script=data['main.index.ts'].replace('envVars:[]', 'envVars:Object.entries(JSON.parse(Deno.env.get("HA_FUNCTION_ENV") || "{}"))')''')
Path('controller.py').write_text(src)
exec(Path('upgrade.py').read_text())
exec(Path('manager_secrets.py').read_text())
