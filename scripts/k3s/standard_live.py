"""Read-only P0 probes. Does not create fixtures, change ESS or inject faults."""
import argparse
import hashlib
import http.client
import json
import math
import os
from pathlib import Path
import re
import statistics
import subprocess
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import checkpoint
import core_pg
import release
import shop_cpu_profile as cpu
import standard_entry
import starter_evolve

SQL = """BEGIN READ ONLY;
SET LOCAL statement_timeout='3s';
SELECT json_build_object(
 'writer', NOT pg_is_in_recovery(),
 'safe', current_setting('fsync')='on' AND current_setting('full_page_writes')='on'
   AND current_setting('synchronous_commit') IN ('on','remote_apply')
   AND current_setting('synchronous_standby_names') <> '',
 'copies', (SELECT count(*) FROM pg_stat_replication JOIN pg_stat_ssl USING(pid)
   WHERE state='streaming' AND sync_state IN ('sync','quorum') AND ssl),
 'lag_bytes', (SELECT max(pg_wal_lsn_diff(pg_current_wal_flush_lsn(),replay_lsn))
   FROM pg_stat_replication WHERE state='streaming' AND sync_state IN ('sync','quorum')),
 'active', count(*), 'locks', count(*) FILTER (WHERE wait_event_type='Lock'),
 'io', count(*) FILTER (WHERE wait_event_type='IO'),
 'sync_wait', count(*) FILTER (WHERE wait_event='SyncRep'))
 FROM pg_stat_activity WHERE state='active' AND pid<>pg_backend_pid() AND backend_type='client backend';
ROLLBACK;"""
HOST = ('busy_pct','steal_pct','iowait_pct','disk_busy_pct','read_mib_s','write_mib_s',
        'rx_mbps','tx_mbps','available_mib','postgres_cores','k3s_cores','redis_cores','entry_cores')
PG = ('active','locks','io','sync_wait','lag_bytes')


def check(ok, reason):
    if not ok:
        raise ValueError(reason)


def no_purchase(policy, ledger, record):
    digest = hashlib.sha256(json.dumps(policy,sort_keys=True).encode()).hexdigest()
    check(policy['cluster']==record['identity']['cluster'] and ledger['identity']==digest
          and (ledger['namespace'],ledger['name'])==(record['namespace'],record['name']),
          'ESS project mismatch')
    check(ledger['pending'] is None and (ledger.get('paused') is True
          or ledger.get('purchases') is False), 'purchases not blocked or action pending')


def no_controller():
    for unit in ('sbi-compute.service','sbi-project-ess.service'):
        reply=subprocess.run(['systemctl','show',unit,'-p','LoadState','-p','ActiveState'],
                             capture_output=True,text=True,timeout=4)
        check(reply.returncode in (0,4) and set(reply.stdout.splitlines())=={'LoadState=not-found','ActiveState=inactive'},
              'ESS service present')
    check(not Path('/run/sbi-compute').exists(),'compute sockets present')


def database(args, first):
    r=checkpoint.snapshot(args.state)
    if args.without_controller:
        check(not args.policy and not args.ess,'choose one ESS check')
        no_controller()
    else:
        check(args.policy and args.ess,'missing ESS checkpoint or policy')
        no_purchase(json.loads(args.policy.read_bytes()),checkpoint.snapshot(args.ess),r)
    check(r['evolution']['phase']=='complete','incomplete evolution')
    ha=r['evolution']['ha']
    layout=ha['identity']
    f=ha['database']['failover']
    check(layout['starterRole']=='mixed' and f['phase']=='watch' and f['armed'],'controller not armed')
    call=release.kubectl(str(args.kubeconfig),r['namespace'])
    if first:
        check(layout["cluster"]==r["identity"]["cluster"] and ha["operation"]==r["operation"],"wrong HA binding")
        for name,uid in [('kube-system',r['identity']['cluster']),(r['namespace'],layout['namespaceUID'])]:
            check(json.loads(call('get','namespace/'+name,'-o','json'))['metadata']['uid']==uid,'wrong cluster')
        starter_evolve.guard(call,layout,r['operation'])
        check(standard_entry.status(call,r)['phase']=='ready','private ingress not ready')
    starter_evolve.live_witness(call,layout)
    dep=json.loads(call('get','deployment/'+f['primary'],'-o','json'))['metadata']
    check(dep['uid']==f['uid'] and dep['annotations'][standard_entry.OWNER]==r['operation'],'writer replaced')
    result=json.loads(core_pg.sql(call,f['primary'],'supabase_admin',SQL))
    check(result['writer'] is True and result['safe'] is True and result['copies']==1
          and result['lag_bytes'] is not None,'synchronous copy unverified')
    return {key:result[key] for key in PG}


def counters(disk, nic, root=Path('/sys')):
    stat=list(map(int,(root/'block'/disk/'stat').read_text().split()))
    network=root/'class/net'/nic/'statistics'
    return [stat[9],stat[2],stat[6],int((network/'rx_bytes').read_text()),int((network/'tx_bytes').read_text())]


def host(args):
    cpu.NAMES.update({b'haproxy':'nginx'})
    # Separate Redis from generic Node.js tasks without changing the shared sampler.
    cpu.GROUPS=(*cpu.GROUPS,'redis')
    cpu.NAMES.update({b'redis-server':'redis',b'redis-sentinel':'redis'})
    prior=cpu.snapshot()
    old=counters(args.disk,args.nic)
    for _ in range(args.duration):
        time.sleep(1)
        now=cpu.snapshot()
        current=counters(args.disk,args.nic)
        seconds=now[0]-prior[0]
        check(all(b>=a for a,b in zip(old,current)),'counter reset')
        busy,read,write,rx,tx=[(b-a)/seconds for a,b in zip(old,current)]
        row=cpu.delta(prior,now,os.sysconf('SC_CLK_TCK'),{})
        ticks=sum(now[2])-sum(prior[2])
        mem=next(line for line in Path('/proc/meminfo').read_text().splitlines() if line.startswith('MemAvailable:'))
        cores=row['cpu_pct']
        yield dict(time=row['time'],busy_pct=row['busy_pct'],steal_pct=row['steal_pct'],
                   iowait_pct=100*(now[2][4]-prior[2][4])/ticks,available_mib=int(mem.split()[1])/1024,
                   disk_busy_pct=busy/10,read_mib_s=read/2048,write_mib_s=write/2048,
                   rx_mbps=rx/125000,tx_mbps=tx/125000,postgres_cores=cores['postgres']/100,
                   k3s_cores=cores['k3s']/100,redis_cores=cores['redis']/100,entry_cores=cores['nginx']/100)
        prior,old=now,current


def edge(domain):
    start=time.monotonic()
    conn=http.client.HTTPSConnection(domain,443,timeout=3)
    try:
        conn.request('GET','/rest/v1/')
        res=conn.getresponse()
        gate=res.getheader('X-Gate')
        return dict(ok=res.status==401 and gate in ('a','b'),ms=1000*(time.monotonic()-start))
    except (OSError,http.client.HTTPException):
        return dict(ok=False,ms=None)
    finally:
        conn.close()


def rows(path):
    return [json.loads(line) for line in path.read_text().splitlines() if line.strip()]


def report(args):
    data=rows(args.client)
    check(data and data[-1]['kind']=='total','missing client summary')
    total=data[-1]
    elapsed=total['elapsed']
    start=total['start']
    end=start+elapsed
    check(600<=elapsed<=610 and not total['stop_reason'] and total['concurrency'] in (16,32,64),
          'incomplete test')
    windows=data[1:-1] if data[0]['kind']=='warmup' else data[:-1]
    check(len(windows)==total['windows'] and all(abs(w['start']-start-i*10)<.01 for i,w in enumerate(windows)),
          'missing or duplicated client windows')
    check(all(type(total[k]) in (int,float) and math.isfinite(total[k]) and total[k]>=0
              for k in ('qps','p95','p99')),'invalid latency')
    for key in ('ops','failed_ops'):
        check(total[key]==[sum(w[key][i] for w in windows) for i in range(3)]
              and all(type(n) is int and n>=0 for n in total[key]),'client counts differ')
    check(all(w['kind']=='window' and w['concurrency']==total['concurrency'] for w in windows)
          and abs(sum(w['elapsed'] for w in windows)-elapsed)<.1,'invalid windows')
    good=sum(total['ops'])
    bad=sum(total['failed_ops'])
    check(good>0 and abs(good/elapsed-total['qps'])<.01,'invalid throughput')
    out=dict(concurrency=total['concurrency'],qps=total['qps'],p95=total['p95'],p99=total['p99'],
             failed_pct=100*bad/(bad+good),orders=total['ops'][2])
    for name in ('a','b','c','pg','edge'):
        samples=[r for r in rows(getattr(args,name)) if start<=r['time']<=end]
        stamps=[start]+[r['time'] for r in samples]+[end]
        check(all(0<=y-x<=(15 if name=='pg' else 5) for x,y in zip(stamps,stamps[1:])),
              'missing or unordered samples')
        check(all(r.get('role')==name for r in samples),'wrong sample role')
        if name=='edge':
            good_ms=sorted(s['ms'] for s in samples if s['ok'] is True)
            out[name]=dict(failures=len(samples)-len(good_ms),
                           p95_ms=good_ms[math.ceil(.95*len(good_ms))-1] if good_ms else None)
        else:
            out[name]={}
            for field in PG if name=='pg' else HOST:
                values=[s[field] for s in samples]
                check(all(math.isfinite(v) and v>=0 for v in values),'bad measurement')
                out[name][field]=dict(mean=round(statistics.mean(values),3),
                                      worst=round((min if field=='available_mib' else max)(values),3))
    return out


def main():
    p=argparse.ArgumentParser(description=__doc__)
    modes=p.add_subparsers(dest='mode',required=True)
    h=modes.add_parser('host')
    h.add_argument('--disk',required=True)
    h.add_argument('--nic',required=True)
    h.add_argument('--role',choices=('a','b','c'),required=True)
    db=modes.add_parser('pg')
    for k in ('state','kubeconfig','policy','ess'):
        db.add_argument('--'+k,required=k in ('state','kubeconfig'),type=Path)
    db.add_argument('--without-controller',action='store_true')
    e=modes.add_parser('edge')
    e.add_argument('--domain',required=True)
    for parser in (h,db,e):
        parser.add_argument('--duration',type=int,default=1)
    r=modes.add_parser('report')
    for k in ('a','b','c','pg','edge','client'):
        r.add_argument('--'+k,required=True,type=Path)
    args=p.parse_args()
    def emit(row):
        print(json.dumps(row,allow_nan=False),flush=True)
    if args.mode=='report':
        return emit(report(args))
    check(1<=args.duration<=3600,'duration out of bounds')
    if args.mode=='host':
        check(all(re.fullmatch(r'[a-zA-Z0-9][a-zA-Z0-9_.-]{0,31}',x)
                  for x in [args.nic,args.disk]),'invalid device')
        for row in host(args):
            emit(dict(row,role=args.role))
        return
    if args.mode=='edge':
        check(standard_entry.dns(args.domain),'invalid hostname')
    start=time.monotonic()
    first=True
    while time.monotonic()-start<args.duration:
        before=time.monotonic()
        row=database(args,first) if args.mode=='pg' else edge(args.domain)
        emit(dict(row,time=time.time(),role=args.mode))
        first=False
        time.sleep(max(0,min(start+args.duration,before+(5 if args.mode=='pg' else 1))-time.monotonic()))


if __name__=='__main__':
    try:
        main()
    except Exception as exc:
        sys.exit('P0 check stopped ('+type(exc).__name__+'). Verify ESS, cluster identity, health and sample coverage.')
