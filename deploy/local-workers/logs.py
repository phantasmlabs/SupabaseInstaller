"""Register the optional log sink in the local lab. No Docker socket is mounted."""
import json,os,secrets,subprocess
from pathlib import Path
os.umask(0o077)
p=Path('compose.yml')
cfg=json.loads(p.read_text())
services=cfg['services']
def sql(statement,db='postgres'):
    dc=['docker','compose','-p','sbi-full','--env-file','.env','-f','compose.yml','exec','-T']
    primary=json.loads(subprocess.check_output(dc+['controller','cat','/ops/status.json']))['database']['primary']
    assert primary in ['node-a','node-b','node-c']
    return subprocess.check_output(dc+[primary,'psql','-XAtq','-v','ON_ERROR_STOP=1','-U','postgres','-d',db],input=statement.encode()).strip()
if 'analytics' not in services:
    password=secrets.token_hex(32)
    public=secrets.token_hex(32)
    private=secrets.token_hex(32)
    if sql("SELECT rolname FROM pg_roles WHERE rolname='local_analytics'") or sql("SELECT datname FROM pg_database WHERE datname='local_analytics'"):
        raise RuntimeError('Analytics name already in use')
    sql("CREATE ROLE local_analytics LOGIN PASSWORD '"+password+"' NOSUPERUSER NOCREATEDB NOCREATEROLE; CREATE DATABASE local_analytics OWNER local_analytics; REVOKE CONNECT ON DATABASE local_analytics FROM PUBLIC;")
    sql("CREATE SCHEMA _analytics AUTHORIZATION local_analytics;",'local_analytics')
    services['analytics']=dict(image='supabase/logflare:1.43.1',networks=['studio'],profiles=['optional'],restart='unless-stopped',
        environment=dict(DB_DATABASE='local_analytics',DB_HOSTNAME='studio-entry',DB_PASSWORD=password,DB_PORT='15432',
            DB_SCHEMA='_analytics',DB_USERNAME='local_analytics',ERL_FLAGS='+S 2:2',LOGFLARE_FEATURE_FLAG_OVERRIDE='multibackend=true',
            LOGFLARE_NODE_HOST='127.0.0.1',LOGFLARE_PRIVATE_ACCESS_TOKEN=private,LOGFLARE_PUBLIC_ACCESS_TOKEN=public,
            LOGFLARE_SINGLE_TENANT='true',LOGFLARE_SUPABASE_MODE='true',POSTGRES_BACKEND_SCHEMA='_analytics',
            POSTGRES_BACKEND_URL=f'postgresql://local_analytics:{password}@studio-entry:15432/local_analytics'))
    services['vector']=dict(image='timberio/vector:0.53.0-alpine',networks=['apps','studio'],profiles=['optional'],restart='unless-stopped',
        command=['--config','/etc/vector/vector.yaml'],environment=dict(LOGFLARE_PUBLIC_ACCESS_TOKEN=public),
        volumes=['./vector.yaml:/etc/vector/vector.yaml:ro'])
    tmp=p.with_suffix('.logs')
    tmp.write_text(json.dumps(cfg,indent=2))
    tmp.replace(p)
