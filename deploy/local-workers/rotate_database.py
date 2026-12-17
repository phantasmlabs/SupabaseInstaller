"""Local-lab only. Run as the reconciler with a password received on stdin by PostgreSQL."""
import json,subprocess,time,re
from pathlib import Path

# Send only the SCRAM verifier to the server. Never put the password in argv.
CHANGE = """
import sys, psycopg2
from psycopg2.extensions import encrypt_password
conn=psycopg2.connect(dbname='postgres',user='postgres',connect_timeout=3)
with conn,conn.cursor() as cur:
    cur.execute('SELECT pg_is_in_recovery()')
    if cur.fetchone()[0]:raise RuntimeError('not primary')
    scram=encrypt_password(sys.stdin.read(),'postgres',conn,algorithm='scram-sha-256')
    cur.execute('ALTER ROLE postgres PASSWORD %s',(scram,))
conn.close()
"""

def rotate(state,cfg,dc):
    secret=state['databaseCredential']
    if not re.fullmatch(r'[0-9a-f]{64}',secret):raise ValueError('invalid credential')
    # Resume after interruption without repeating a completed switchover.
    stamp=Path('.credential-applied')
    if stamp.exists() and stamp.read_text()==str(state['revision']):return
    def healthy():
        script=Path('database.py').read_text().split('def plan():')[0]+'\nprint(healthy())'
        return dc('exec','-T','controller','python3','-c',script).decode().strip()
    primary=healthy()
    if primary not in ('node-a','node-b','node-c'):raise RuntimeError('election pending')
    subprocess.run(['docker','compose','-p','sbi-full','--env-file','.env','-f','compose.yml','exec','-T',
        primary,'python3','-c',CHANGE],input=secret.encode(),check=True,timeout=20)
    for name in ('node-a','node-b','node-c'):
        cfg['services'][name]['environment']['PATRONI_SUPERUSER_PASSWORD']=secret
    cfg['services']['studio']['environment']['POSTGRES_PASSWORD']=secret
    cfg['services']['meta']['environment']['PG_META_DB_PASSWORD']=secret
    tmp=Path('.env.next')
    tmp.write_text(re.sub('(?m)^DBPASS=.*$', 'DBPASS='+secret,Path('.env').read_text()))
    tmp.replace('.env')
    tmp=Path('compose.db-next')
    tmp.write_text(json.dumps(cfg,indent=2))
    tmp.replace('compose.yml')
    # Keep the writer online while both replicas refresh their environment.
    for name in sorted(['node-a','node-b','node-c'],key=lambda n:n==primary):
        if name==healthy():
            dc('exec','-T','controller','python3','-c',Path('database.py').read_text().split('def plan():')[0].replace('timeout=2','timeout=45')+
                "\napi(healthy(),'switchover','POST',{'leader':healthy(),'candidate':next(n for n in members if n!=healthy())})")
            wait_healthy(healthy)
            if name==healthy():raise RuntimeError('switchover failed')
        dc('up','-d','--no-deps',name)
        wait_healthy(healthy)
    stamp.write_text(str(state['revision']))

def wait_healthy(healthy):
    for _ in range(60):
        time.sleep(2)
        try:
            if healthy():return
        except subprocess.CalledProcessError:pass
    raise RuntimeError('replication recovery pending')
