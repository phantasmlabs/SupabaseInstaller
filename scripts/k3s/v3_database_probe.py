"""Print only verified runtimeDatabase fields, using the rotation executor's binding.

This one-shot probe performs no installation, writes or reloads. PostgreSQL
reports the active settings; PgBouncer uses an immutable, pinned configuration.
"""
import argparse
import configparser
import json
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import checkpoint
import core_pg
import release
import v3_evolve

QUERY = """SELECT json_build_object(
    'maxConnections',current_setting('max_connections'),
    'sharedBuffers',current_setting('shared_buffers'),
    'restartRequired',EXISTS (SELECT FROM pg_settings
        WHERE name IN ('max_connections','shared_buffers') AND pending_restart),
    'system',system_identifier::text)
    FROM pg_control_system() WHERE NOT pg_is_in_recovery()"""


def require(ok):
    if not ok:
        raise ValueError('unverified V3 database or pool settings')


def project(pg, pool, system, port):
    require(pg['system']==system and pg['restartRequired'] is False)
    require(re.fullmatch(r'[1-9][0-9]*(?:kB|MB|GB)', pg['sharedBuffers']))
    require(re.fullmatch(r'[1-9][0-9]*',pg['maxConnections']))
    ini = configparser.ConfigParser(interpolation=None)
    ini.read_string(pool.decode('utf-8'))
    require(not ini.defaults() and set(ini.sections())=={'pgbouncer','databases','users'})
    cfg = ini['pgbouncer']
    require(cfg['listen_port']==str(port) and cfg['client_tls_sslmode']=='require')
    for key in ('default_pool_size','max_client_conn'):
        require(re.fullmatch(r'[1-9][0-9]*',cfg[key]))
    # No internalDbPoolSize: it is specific to Supavisor.
    return dict(maxConnections=pg['maxConnections'],sharedBuffers=pg['sharedBuffers'],
                poolSize=cfg['default_pool_size'],maxClientConnections=cfg['max_client_conn'])


def probe(call, binding, record):
    require(record['operation']==binding['operation'] and record['namespace']==binding['namespace']
            and record['name']==binding['name'] and record['identity']['cluster']==binding['cluster'])
    require(not record.get('migration') and record.get('evolution',{}).get('phase') in (None,'cancelled'))
    writer, material = v3_evolve._guard(call, record)
    dep = v3_evolve._get(call,record,'deployment/'+writer['primary'])
    require(dep['metadata']['uid']==writer['uid'] and dep['metadata']['generation']==dep['status']['observedGeneration']
            and all(dep['status'].get(k)==1 for k in ('readyReplicas','updatedReplicas','availableReplicas','replicas')))
    pod = dep['spec']['template']['spec']
    pool, = [c for c in pod['containers'] if c['name']=='pgbouncer']
    require(pool['command']==['/usr/bin/pgbouncer','/pool/pool.ini'] and not pool.get('args'))
    mount, = [m for m in pool['volumeMounts'] if m['mountPath']=='/pool']
    require(mount.get('readOnly') and not mount.get('subPath'))
    volume, = [v for v in pod['volumes'] if v['name']==mount['name']]
    secret = volume['secret']
    require(secret['secretName']==record['name']+'-pg-keys' and
            [item['key'] for item in secret['items'] if item['path']=='pool.ini']==['pool.ini'])
    port, = [p['containerPort'] for p in pool['ports'] if p['name']=='pool']
    pg = json.loads(core_pg.sql(call,writer['primary'],'supabase_admin',QUERY))
    return project(pg,material['pool.ini'],writer['system'],port)


def main():
    p=argparse.ArgumentParser(allow_abbrev=False)
    p.add_argument('--binding',type=Path,default=Path('/etc/sbi/manager/binding'))
    p.add_argument('--state',type=Path,required=True)
    p.add_argument('--kubeconfig',type=Path,required=True)
    args=p.parse_args()
    binding=json.loads(args.binding.read_text())
    call=release.kubectl(str(args.kubeconfig),binding['namespace'])
    print(json.dumps({'runtimeDatabase':probe(call,binding,checkpoint.snapshot(args.state))},sort_keys=True))


if __name__=='__main__':
    try:
        main()
    except Exception:
        sys.exit('Unable to verify active settings. Check the V3 single-writer binding and private rotation credentials.')
