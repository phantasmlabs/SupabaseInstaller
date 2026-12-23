"""One-shot external witness for the disposable local Patroni fixture only.

This process never stops a database or promotes a replica. It observes Docker
death independently and conditionally relinquishes only the dead generation's
leader key. Patroni still elects the winner under strict synchronous replication.
"""
import json
import os
import re
import subprocess
import sys
import time


def require(ok):
    if not ok:
        raise ValueError('unverified local retirement')


def identity(obj, project, member):
    require(obj['Name']=='/'+project+'-'+member+'-1')
    require(obj['Config']['Image']=='sbi-ecs:patroni')
    require(obj['Config']['Labels']['com.docker.compose.project']==project)
    require(obj['Config']['Labels']['com.docker.compose.service']==member)
    require(obj['HostConfig']['RestartPolicy']['Name'] in ('','no'))
    require(re.fullmatch('[0-9a-f]{64}',obj['Id']))
    require(any(m['Destination']=='/data' and m.get('Name')==project+'_'+member for m in obj['Mounts']))
    return obj['Id'],obj['State']['StartedAt'],obj['RestartCount']


def retired(obj, project, member, pinned):
    state=obj['State']
    require(identity(obj,project,member)==pinned)
    require(state['Status']=='exited' and state['ExitCode']==137 and state['Pid']==0)
    require(not any(state[k] for k in ('Running','Paused','Restarting','Dead')))


# Executed inside the pinned synchronous replica. No external endpoints or credentials.
CHECK = """
import json,sys,base64,urllib.request as u
def get(url, data=None):
    req=u.Request('http://'+url, data=json.dumps(data).encode() if data else None,
                  headers={'Content-Type':'application/json'})
    return json.load(u.build_opener(u.ProxyHandler({})).open(req,timeout=1))
def enc(s): return base64.b64encode(s.encode()).decode()
def check(ok):
    if not ok: raise ValueError('unverified consensus')
leader,candidate,mode=sys.argv[1:4]
url='dcs-'+candidate[-1]+':2379/v3/kv/'
prefix='/service/local-lab/'
result=get(url+'range',dict(key=enc(prefix),range_end=enc(prefix[:-1]+'0')))
rows={base64.b64decode(x['key']).decode()[len(prefix):]:x for x in result['kvs']}
def value(key): return base64.b64decode(rows[key]['value']).decode()
check(value('leader')==leader)
lease=rows['leader']['lease']
check(int(lease)>0 and lease==rows['members/'+leader]['lease'])
sync=json.loads(value('sync'))
check(sync['leader']==leader and sync['sync_standby']==candidate)
cfg=json.loads(value('config'))
check(cfg['synchronous_mode'] is True and cfg['synchronous_mode_strict'] is True)
check(not cfg.get('pause') and 'failover' not in rows)
replica=get('127.0.0.1:8008/patroni')
check(replica['database_system_identifier']==value('initialize'))
check(replica['patroni']['name']==candidate and replica['role']=='replica')
check(replica['state']=='running' and not replica['xlog']['paused'])
check(replica['xlog']['replayed_location']==replica['xlog']['received_location'])
keys=['leader','initialize','config','sync']
proof=[result['header']['cluster_id'],lease]+[rows[k]['mod_revision'] for k in keys]
if mode=='arm':
    check(replica['sync_standby'] and replica['replication_state']=='streaming')
    print(json.dumps(proof))
else:
    check(mode=='release' and proof==json.loads(sys.argv[4]))
    compare=[dict(key=enc(prefix+k),target='MOD',result='EQUAL',mod_revision=rows[k]['mod_revision']) for k in keys]
    compare.append(dict(key=enc(prefix+'failover'),target='VERSION',result='EQUAL',version='0'))
    tx=get(url+'txn',dict(compare=compare,success=[dict(request_delete_range=dict(key=enc(prefix+'leader')))]))
    check(tx.get('succeeded') and tx['responses'][0]['response_delete_range']['deleted']=='1')
    print('released')
"""


def witness(lab, leader, candidate):
    require(not os.getenv('DOCKER_HOST') and re.fullmatch('[a-f0-9]{16}',lab))
    require(leader!=candidate and all(re.fullmatch('node-[abc]',m) for m in (leader,candidate)))
    def docker(*args, timeout=3):
        return subprocess.check_output(['docker',*args],timeout=timeout,stderr=subprocess.DEVNULL).decode().strip()
    require(docker('context','show')=='desktop-linux')
    project='bgsgs-dr-'+lab+'-source'
    def inspect(member):
        obj=json.loads(docker('inspect',project+'-'+member+'-1'))[0]
        require(list(obj['NetworkSettings']['Networks'])==[project+'_default'])
        return obj
    old=inspect(leader)
    require(old['State']['Running'] and not old['State']['Paused'])
    pinned=identity(old,project,leader)
    peer=identity(inspect(candidate),project,candidate)
    def execute(*args):
        return docker('exec',peer[0],'python3','-c',CHECK,leader,candidate,*args)
    proof=execute('arm')
    print('armed',flush=True)
    require(docker('wait',pinned[0],timeout=15)=='137')
    observed=time.time_ns()//1000000
    retired(inspect(leader),project,leader,pinned)
    require(identity(inspect(candidate),project,candidate)==peer)
    require(execute('release',proof)=='released')
    print(json.dumps(dict(observed=observed,released=time.time_ns()//1000000)),flush=True)


if __name__=='__main__':
    try:
        witness(*sys.argv[1:])
    except (ValueError,KeyError,IndexError,TypeError,OSError,subprocess.SubprocessError):
        sys.exit('Witness abstained. Leave normal lease expiry in control.')
