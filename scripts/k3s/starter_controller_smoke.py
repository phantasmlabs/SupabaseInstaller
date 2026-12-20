"""End-of-drill whole-node loss in the isolated three-server Docker lab."""
import json
import time

import core_pg
from compute import require
import p8_control as lab
import p8_upgrade
import starter_controller as pair
import v3_evolve


def verify(call,args,journal):
    live=v3_evolve.active(journal)
    record=live.read()
    f=record['database']['failover']
    b=f['anchor']['name']
    a,=[node['name'] for node in f['followers']]
    require(a==args.database_node and b in args.replica_node,'expected B writer after drill')
    def local_b(*cmd,body=None,timeout=60):
        return p8_upgrade.docker('exec','-i',b,'kubectl','-n',record['namespace'],
                                 *cmd,data=body,timeout=timeout).encode()
    from types import SimpleNamespace
    staged=[]
    def capture(script,*,data,timeout):
        require('systemctl enable --now sbi-starter-peer@shop.service' in script,'missing peer service')
        staged.append(json.loads(data))
    cfg=SimpleNamespace(project=record['name'],namespace=record['namespace'],
                        cluster=record['cluster'],operation=record['operation'])
    if not hasattr(args,'lab_controller_binding'):
        args.lab_controller_binding=pair.stage_peer(call,capture,cfg,b)
        require(staged==[args.lab_controller_binding],'peer binding mismatch')
    binding=args.lab_controller_binding
    pair.activate(call,binding,record)
    old=pair.Member(local_b,binding,b)
    new=pair.Member(call,binding,a,live)
    lab.wait(lambda:old.step()=='watch',60)
    require(not new.elect(),'two active controllers')
    term=old.state['term']+1
    def ready():
        status=json.loads(call('get','node/'+b,'-o','json'))['status']
        return any(c['type']=='Ready' and c['status']=='True' for c in status['conditions'])
    start=time.monotonic()
    lab.docker('pause',b)
    try:
        lab.wait(new.elect,75)
        require(new.state['term']==term and new.read()==old.read(),'takeover record mismatch')
        print('controller term',term,'on A after B paused',round(time.monotonic()-start,1),flush=True)
        lab.wait(lambda:not ready(),100)
        try:
            new.step()
        except ValueError as exc:
            require('starter voter' in str(exc) or 'cannot verify core host' in str(exc),
                    'unexpected failover rejection: '+str(exc))
        else:
            raise ValueError('unfenced failover')
        peer,=f['receiverNames']
        require(core_pg.sql(call,peer,'supabase_admin',
            "SELECT count(*) FROM starter_orders WHERE pg_is_in_recovery() AND current_setting('transaction_read_only')='on'")=='102',
            'standby writable or incomplete')
        print('B unavailable, no retirement proof, A still read-only with 102 orders',flush=True)
    finally:
        lab.docker('unpause',b)
    def b_online():
        try:
            return local_b('get','--raw=/readyz')==b'ok'
        except RuntimeError:
            return False
    lab.wait(b_online,120)
    try:
        old.write(old.read())
    except (ValueError,RuntimeError):
        pass
    else:
        raise ValueError('old term wrote after takeover')
    def recovered():
        try:
            return (ready() and new.step()=='watch' and new.state['term']==term and
                    new.read()['database']['failover']['generation']==f['generation'] and
                    core_pg.sql(call,f['primary'],'supabase_admin',
                        'SELECT count(*) FROM starter_orders WHERE NOT pg_is_in_recovery()')=='102')
        except (RuntimeError,ValueError):
            return False
    lab.wait(recovered,180)
    require(not old.elect(),'old controller not demoted')
    print('stale term rejected, synchronous B recovered and 102 orders verified',flush=True)
