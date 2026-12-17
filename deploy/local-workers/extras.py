"""Create local pooler and Realtime services on a pre-existing local-lab network."""
from pathlib import Path
import json, os, secrets, subprocess
os.umask(0o077)
path=Path('compose.yml')
config=json.loads(path.read_text())
services=config['services']
env=dict(line.split('=',1) for line in Path('.env').read_text().splitlines() if '=' in line)
keyfile=Path('extras.json')
if not keyfile.exists():
    keyfile.write_text(json.dumps({k:secrets.token_hex(n) for k,n in [('pool',20),('rt',20),('vault',16),('enc',8),('base',40),('api',32),('metrics',32)]}))
keys=json.loads(keyfile.read_text())
def dc(*args,**kwargs):
    return subprocess.check_output(['docker','compose','-p','sbi-full','--env-file','.env','-f','compose.yml',*args],**kwargs)
primary=json.loads(dc('exec','-T','controller','cat','/ops/status.json'))['database']['primary']
assert primary in ('node-a','node-b','node-c')
def sql(text):
    dc('exec','-T',primary,'psql','-X','-q','-U','postgres','-d','postgres','-v','ON_ERROR_STOP=1',input=text.encode(),stderr=subprocess.DEVNULL)
if not Path('extra-roles.done').exists():
    sql(f"""
    BEGIN;
    CREATE ROLE pgbouncer LOGIN PASSWORD '{keys['pool']}';
    CREATE ROLE local_realtime LOGIN REPLICATION PASSWORD '{keys['rt']}';
    CREATE ROLE dashboard_user NOLOGIN;
    CREATE ROLE supabase_admin NOLOGIN;
    CREATE ROLE supabase_realtime_admin NOINHERIT NOLOGIN NOREPLICATION;
    GRANT supabase_realtime_admin TO local_realtime;
    GRANT SET ON PARAMETER log_min_messages TO local_realtime;
    CREATE SCHEMA _realtime AUTHORIZATION local_realtime;
    CREATE SCHEMA realtime AUTHORIZATION local_realtime;
    GRANT USAGE, CREATE ON SCHEMA realtime TO supabase_realtime_admin;
    CREATE SCHEMA pgbouncer;
    CREATE FUNCTION pgbouncer.get_auth(text) RETURNS TABLE(username text,password text)
      LANGUAGE SQL SECURITY DEFINER SET search_path=pg_catalog AS $$
      SELECT rolname::text,rolpassword FROM pg_authid WHERE rolname=$1 AND rolname='postgres'
      AND rolcanlogin AND (rolvaliduntil IS NULL OR rolvaliduntil>now()) $$;
    REVOKE ALL ON FUNCTION pgbouncer.get_auth(text) FROM PUBLIC;
    GRANT USAGE ON SCHEMA pgbouncer TO pgbouncer;
    GRANT EXECUTE ON FUNCTION pgbouncer.get_auth(text) TO pgbouncer;
    GRANT USAGE ON SCHEMA public TO local_realtime;
    CREATE PUBLICATION supabase_realtime;
    COMMIT;
    CREATE DATABASE _supabase OWNER pgbouncer;
    \\connect _supabase
    CREATE SCHEMA _supavisor AUTHORIZATION pgbouncer;
    """)
    Path('extra-roles.done').touch()
for i in [1,2]:
    common=dict(restart='unless-stopped',networks=['apps'],security_opt=['no-new-privileges:true'])
    services[f'pool-{i}']=dict(**common,image='supabase/supavisor:2.10.2',
        volumes=['./pooler.exs:/etc/pooler/pooler.exs:ro'],
        command=['/bin/sh','-c','/app/bin/migrate && /app/bin/supavisor eval "$$(cat /etc/pooler/pooler.exs)" && /app/bin/server'],
        environment=dict(PORT='4000',POSTGRES_PORT='5432',POSTGRES_HOST='router',POSTGRES_DB='postgres',POSTGRES_PASSWORD=keys['pool'],
            DATABASE_URL='ecto://pgbouncer:'+keys['pool']+'@router:5432/_supabase',SECRET_KEY_BASE=keys['base'],VAULT_ENC_KEY=keys['vault'],
            API_JWT_SECRET=keys['api'],METRICS_JWT_SECRET=keys['metrics'],REGION='local',ERL_AFLAGS='+S 2:2 -proto_dist inet_tcp',
            POOLER_TENANT_ID='local-lab',POOLER_DEFAULT_POOL_SIZE='10',POOLER_MAX_CLIENT_CONN='100',POOLER_POOL_MODE='transaction',DB_POOL_SIZE='3'))
    services[f'rt-{i}']=dict(**common,image='supabase/realtime:v2.177.1',
        environment=dict(PORT='4000',DB_HOST='router',DB_PORT='5432',DB_USER='local_realtime',DB_PASSWORD=keys['rt'],DB_NAME='postgres',
            DB_AFTER_CONNECT_QUERY='SET search_path TO _realtime',DB_ENC_KEY=keys['enc'],API_JWT_SECRET=env['JWT_SECRET'],
            SECRET_KEY_BASE=keys['base'],METRICS_JWT_SECRET=keys['metrics'],ERL_AFLAGS='+S 2:2 -proto_dist inet_tcp',
            DNS_NODES="''",RLIMIT_NOFILE='10000',APP_NAME='realtime',SEED_SELF_HOST='true',RUN_JANITOR='true',
            DISABLE_HEALTHCHECK_LOGGING='true',MAX_CONNECTIONS='200',DB_POOL_SIZE='5',LOG_LEVEL='info'))
path.write_text(json.dumps(config,indent=2))
