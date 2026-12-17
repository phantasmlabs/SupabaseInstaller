"""Apply the two local PostgreSQL restart settings, one healthy member at a time."""
import json, os, time, urllib.request
from pathlib import Path
import psycopg2

members=['node-a','node-b','node-c']
logical=os.environ.get('ENABLE_REALTIME')=='1'
values=json.loads(Path('/backups/runtime.json').read_text())['values']
wanted=(int(values['database.maxConnections']),int(values['database.sharedBuffers'][:-2]))

def api(host,path,method='GET',body=None):
    req=urllib.request.Request('http://'+host+':8008/'+path,method=method,
        data=json.dumps(body).encode() if body is not None else None,headers={'Content-Type':'application/json'})
    with urllib.request.urlopen(req,timeout=25) as response:
        raw=response.read()
        return json.loads(raw) if method=='GET' else None

def current(host):
    conn=psycopg2.connect(host=host,dbname='postgres',user='monitor',password=os.environ['MONPASS'],connect_timeout=2)
    try:
        with conn.cursor() as cursor:
            cursor.execute("SELECT current_setting('max_connections')::int,pg_size_bytes(current_setting('shared_buffers'))/1048576")
            result=cursor.fetchone()
            if logical:
                cursor.execute('SHOW wal_level')
                if cursor.fetchone()[0]!='logical':return (result[0],-1)
            return result
    finally:conn.close()

def healthy():
    rows=[api(host,'patroni') for host in members]
    primary=[row['role']=='primary' for row in rows]
    if sum(primary)!=1 or any(row['state']!='running' for row in rows):raise RuntimeError('cluster recovering')
    host=members[primary.index(True)]
    copies=api(host,'cluster')['members']
    if sum(row.get('state')=='streaming' for row in copies)!=2:raise RuntimeError('waiting for both standbys')
    return host

def plan():
    primary=healthy()
    observed={host:current(host) for host in members}
    if all(v==wanted for v in observed.values()):return
    parameters={'max_connections':wanted[0],'shared_buffers':str(wanted[1])+'MB'}
    if logical:parameters['wal_level']='logical'
    api(primary,'config','PATCH',{'postgresql':{'parameters':parameters}})
    order=sorted(members,key=lambda h:(h==primary) if wanted[0]>=observed[primary][0] else (h!=primary))
    for host in order:
        if current(host)==wanted:continue
        for attempt in range(12):
            if api(host,'patroni').get('pending_restart'):break
            time.sleep(1)
        else:raise RuntimeError('pending restart was not reported')
        if healthy()!=primary:raise RuntimeError('leader changed')
        api(host,'restart','POST',{'restart_pending':True,'timeout':20})
        for attempt in range(25):
            time.sleep(1)
            try:
                if healthy()==primary and current(host)==wanted:break
            except Exception:continue
        else:raise RuntimeError('waiting for PostgreSQL recovery')
    if not all(current(host)==wanted for host in members):raise RuntimeError('settings differ')
plan()
