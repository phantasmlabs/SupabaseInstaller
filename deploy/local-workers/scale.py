from settings import apply_auth_bundle,apply_capacity,storage_environment,AUTH_FIELDS,channel_environment,EXTRA_FIELDS
import json,subprocess,time,fcntl,os
os.umask(0o077)
lock=open('scale.pid','a')
fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
lock.truncate(0)
print(os.getpid(),file=lock,flush=True)
def dc(*args):
    return subprocess.check_output(['docker','compose','-p','sbi-full','--env-file','.env','-f','compose.yml','--profile','burst',*args],timeout=90)
roles=['auth','storage','rest','upstream','gateway','edge','panel']
extra=[r+'-3' for r in roles]
def rollout(state):
    from pathlib import Path
    if state.get('dbUpdate'):
        dc('exec','-T','controller','python3','-c',Path('database.py').read_text())
    path=Path('compose.yml')
    cfg=json.loads(path.read_text())
    if state.get('credentialRevision')==state['revision']:
        from rotate_database import rotate
        rotate(state,cfg,dc)
    values=state['values']
    public=values.get('publicBase','http://127.0.0.1:18089')
    studio=cfg['services']['studio']['environment']
    studio['SUPABASE_PUBLIC_URL']=public
    studio['ENABLED_FEATURES_LOGS_ALL']=values['services.logs']
    if values['services.logs']=='true':
        studio['LOGFLARE_URL']='http://analytics:4000'
        studio['LOGFLARE_PRIVATE_ACCESS_TOKEN']=cfg['services']['analytics']['environment']['LOGFLARE_PRIVATE_ACCESS_TOKEN']
    else:
        studio.pop('LOGFLARE_URL',None)
        studio.pop('LOGFLARE_PRIVATE_ACCESS_TOKEN',None)
    for service,role in [('meta','postgresMeta'),('studio','studio'),('direct-db','directDb'),('imgproxy','imgproxy'),('analytics','logs'),('vector','vector')]:
        cfg['services'][service]['profiles']=[] if values['services.'+role]=='true' else ['optional']
    for i in range(1,4):
        gateway=cfg['services'][f'gateway-{i}']
        if values['network.gateway']=='envoy':
            gateway.pop('environment',None)
            gateway.update(image='envoyproxy/envoy:v1.39.0',command=['-c','/etc/envoy/envoy.yaml','--concurrency','2','--log-level','warning'],
                           volumes=['./envoy.yaml:/etc/envoy/envoy.yaml:ro'])
        else:
            gateway.pop('command',None)
            gateway.update(image='kong:3.9.1',volumes=['./kong.yaml:/etc/kong/local.yaml:ro'],
                environment=dict(KONG_DATABASE='off',KONG_DECLARATIVE_CONFIG='/etc/kong/local.yaml',KONG_ADMIN_LISTEN='off',
                    KONG_PROXY_LISTEN='0.0.0.0:8088',KONG_NGINX_WORKER_PROCESSES='2',KONG_PROXY_ACCESS_LOG='off',
                    KONG_ANONYMOUS_REPORTS='off',KONG_DNS_ORDER='LAST,A,CNAME'))
        def env(role):
            return cfg['services'][f'{role}-{i}']['environment']
        env('auth').update(GOTRUE_DISABLE_SIGNUP='false' if values['signup']=='true' else 'true',
            GOTRUE_SITE_URL=values['site'],GOTRUE_URI_ALLOW_LIST=values['redirect'],
            GOTRUE_MAILER_AUTOCONFIRM='true' if values['emailConfirm']=='false' else 'false',
            GOTRUE_RATE_LIMIT_EMAIL_SENT=values['emailRate'],GOTRUE_MFA_TOTP_ENROLL_ENABLED=values['totp'])
        for name in list(env('auth')):
            if name.startswith(('GOTRUE_SMTP_','GOTRUE_SMS_','GOTRUE_EXTERNAL_','GOTRUE_SECURITY_CAPTCHA_')):
                del env('auth')[name]
        env('auth').update(channel_environment(state))
        env('auth')['GOTRUE_PASSWORD_REQUIRED_CHARACTERS']=values['email.passwordRequirements'].replace('$','$$')
        for key,field in AUTH_FIELDS.items():
            env('auth')['GOTRUE_'+field[0]]=values[key]
        env('edge')['HA_VERIFY_JWT']=values['verifyJWT']
        storage_environment(state,env('storage'))
        env('auth')['API_EXTERNAL_URL']=public+'/auth/v1'
        env('storage')['STORAGE_PUBLIC_URL']=public
        env('storage')['ENABLE_IMAGE_TRANSFORMATION']=values['services.imgproxy']
        if values['services.imgproxy']=='true':env('storage')['IMGPROXY_URL']='http://imgproxy:5001'
        else:env('storage').pop('IMGPROXY_URL',None)
        env('storage')['FILE_SIZE_LIMIT']=str(int(values['fileLimit'])*1048576)
        env('edge')['HA_FUNCTION_ENV']=json.dumps(state['secrets']).replace('$','$$')
    for key,(service,envName,default,_) in EXTRA_FIELDS.items():
        for i in [1,2]:
            cfg['services'][f'{service}-{i}']['environment'][envName]=values[key]
    apply_auth_bundle(cfg['services'],state.get('authBundle'))
    apply_capacity(cfg['services'],values)
    tls=state.get('tlsPair')
    cfg['services']['api-tls']['profiles']=[] if tls else ['optional']
    tmp=path.with_suffix('.next')
    tmp.write_text(json.dumps(cfg,indent=2))
    tmp.replace(path)
    if tls:
        for filename,key in [('project.pem','certificate'),('project.key','privateKey')]:
            dest=Path('api-tls')/filename
            staged=dest.with_suffix('.next')
            staged.write_text(tls[key])
            staged.replace(dest)
        dc('up','-d','--no-deps','api-tls')
        dc('exec','-T','api-tls','nginx','-t')
        dc('exec','-T','api-tls','nginx','-s','reload')
    else:
        if 'api-tls' in live:dc('stop','api-tls')
        for name in ['project.pem','project.key']:
            (Path('api-tls')/name).unlink(missing_ok=True)
    for name,role in [('studio','studio'),('meta','postgresMeta'),('direct-db','directDb'),('imgproxy','imgproxy'),('analytics','logs'),('vector','vector')]:
        if values['services.'+role]=='false' and name in live:dc('stop',name)
    for name,role in [('meta','postgresMeta'),('studio','studio'),('direct-db','directDb'),('imgproxy','imgproxy'),('analytics','logs'),('vector','vector')]:
        if values['services.'+role]!='true':continue
        dc('up','-d','--no-deps',name)
        for attempt in range(25):
            try:
                if name in ('meta','studio'):
                    port='8080/health' if name=='meta' else '3000/api/platform/profile'
                    dc('exec','-T',name,'node','-e',f"fetch('http://127.0.0.1:{port}').then(r=>process.exit(r.ok?0:1))")
                elif name=='analytics':dc('exec','-T',name,'curl','-fsS','-o','/dev/null','http://127.0.0.1:4000/health')
                elif name=='vector':dc('exec','-T',name,'wget','-qO-','http://127.0.0.1:9001/health')
                elif name=='imgproxy':dc('exec','-T',name,'imgproxy','health')
                else:dc('exec','-T','controller','python3','-c',"import socket;socket.create_connection(('direct-db',5432),2).close()")
                break
            except subprocess.CalledProcessError:time.sleep(1)
        else:raise RuntimeError('optional service startup failed')
    for i in [1,2]:
        for role,service in [('rt','realtime'),('pool','supavisor')]:
            name=f'{role}-{i}'
            if values['services.'+service]=='true':
                dc('up','-d','--no-deps',name)
                for _ in range(24):
                    try:
                        if role=='pool':
                            dc('exec','-T',name,'curl','-fsS','-o','/dev/null','http://localhost:4000/api/health')
                        else:
                            dc('exec','-T',name,'curl','-sS','-o','/dev/null','http://localhost:4000/')
                        break
                    except subprocess.CalledProcessError:time.sleep(1)
                else:raise RuntimeError('service startup failed')
            elif name in live:dc('stop',name)
    primary=json.loads(dc('exec','-T','controller','cat','/ops/status.json'))['database']['primary']
    if primary not in ('node-a','node-b','node-c'):raise RuntimeError('leader election pending')
    limit=int(values['realtime.maxConnections'])
    dc('exec','-T',primary,'psql','-X','-v','ON_ERROR_STOP=1','-U','postgres','-d','postgres','-c',
       f"update _realtime.tenants set max_concurrent_users={limit} where external_id='realtime-dev' and max_concurrent_users<>{limit}")
    for i in range(1,4):
        if f'worker-{i}' not in live:continue
        wanted=[f'{r}-{i}' for r in roles if values.get('services.'+{'upstream':'gateway','edge':'functions'}.get(r,r),'true')=='true' and r!='panel']
        stopped=[f'{r}-{i}' for r in roles if r!='panel' and f'{r}-{i}' not in wanted and f'{r}-{i}' in live]
        if stopped:dc('stop','-t','10',*stopped)
        if wanted:dc('up','-d','--no-deps',*wanted)
        for _ in range(20):
            time.sleep(2)
            node=next((x for x in json.loads(dc('exec','-T','controller','cat','/ops/status.json'))['nodes'] if x['name']==f'worker-{i}'),None)
            if node and node['ready'] and _>=2:break
        else:raise RuntimeError('worker rollout timed out')
    dc('exec','-T','-u','postgres','controller','python3','-c',"import os,sys;open('/backups/applied.tmp','w').write(sys.argv[1]);os.replace('/backups/applied.tmp','/backups/applied.json')",str(int(state['revision'])))

while True:
    try:
        state=json.loads(dc('exec','-T','controller','cat','/ops/status.json'))
        if abs(time.time()-state['at'])>15:raise ValueError('stale')
        live=set(dc('ps','--services','--status','running').decode().split())
        pending=json.loads(dc('exec','-T','controller','python3','-c',"""import json,pathlib
p=pathlib.Path('/backups/runtime.json')
a=p.with_name('applied.json')
print(p.read_text() if p.exists() and (not a.exists() or json.loads(p.read_text())['revision']!=int(a.read_text())) else 'null')"""))
        if pending:
            rollout(pending)
            continue
        n=next(x['desired'] for x in state['services'] if x['role']=='manager')
        disabled={x['role'] for x in state['services'] if x['desired']==0}
        needed=[f'{r}-{i}' for i in range(1,n+1) for r in roles if {'upstream':'gateway','edge':'functions','panel':'manager'}.get(r,r) not in disabled]
        unwanted=[f'{r}-{i}' for i in range(1,n+1) for r in roles if f'{r}-{i}' in live and f'{r}-{i}' not in needed]
        if unwanted:dc('stop','-t','10',*unwanted)
        if set(needed)-live:dc('up','-d','--no-build',*needed)
        elif n==2 and 'worker-3' in live and all(x['ready'] for x in state['nodes'] if x['name'] in ('worker-1','worker-2')):
            dc('stop','-t','10',*extra)
            dc('rm','-f','-s',*extra,'worker-3')
    except Exception as e:print(type(e).__name__,flush=True)
    time.sleep(4)
