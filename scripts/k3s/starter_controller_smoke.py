"""End-of-drill whole-node loss in the isolated three-server Docker lab."""
import json
import time

import core_pg
from compute import require
import p8_control as lab
import p8_upgrade
import starter_controller as pair
import starter_evolve
import v3_evolve


def verify(call,args,journal,*,faults=None):
    orders = "103" if faults else "102"
    live=v3_evolve.active(journal)
    record=live.read()
    f=record['database']['failover']
    b=f['anchor']['name']
    a,=[node['name'] for node in f['followers']]
    require(a==args.database_node and b in args.replica_node,'expected B writer after drill')
    class StaleVersion(Exception):
        pass
    check_stale = False
    def local_b(*cmd,body=None,timeout=60):
        if check_stale and cmd[0]=="replace":
            # Errors can contain Secret contents. Match inside the transport.
            p8_upgrade.docker('exec','-i',b,'kubectl','-n',record['namespace'],
                              *cmd,data=body,timeout=timeout,reject="(Conflict)")
            raise StaleVersion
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
    if faults:
        # Stop renewing the first lease while both databases remain available.
        # B must wait for the actual timeout and win a fresh CAS.
        first=pair.Member(call,binding,a,live)
        require(first.step()=="watch" and not old.elect(),"controller overlap")
        original=first.state["term"]
        faults.event("controller-renewal-stopped",holder=a,term=original)
        lab.wait(old.elect,60)
        require(old.state["term"]==original+1 and old.read()==first.read(),"handoff changed database state")
        require(not first.elect(),"former controller retained ownership")
        faults.event("controller-takeover",holder=b,term=old.state["term"],generation=f["generation"])
    lab.wait(lambda:old.step()=='watch',60)
    require(not new.elect(),'two active controllers')
    term=old.state['term']+1
    def ready():
        node=json.loads(call('get','node/'+b,'-o','json'))
        require(node['metadata']['uid']==f['anchor']['uid'] and not node['metadata'].get('deletionTimestamp'),
                'primary node replaced')
        status=node['status']
        return any(c['type']=='Ready' and c['status']=='True' for c in status['conditions'])
    start=time.monotonic()
    identity = json.loads(lab.docker("inspect","--format",
        '{{json .NetworkSettings.Networks}}',b))
    network = a.removesuffix('-db')
    require(set(identity)=={network} and identity[network]["IPAddress"]==f["anchor"]["ip"] and ready(),
            "unexpected primary container")
    cid = lab.docker("inspect","--format","{{.Id}}",b)
    lab.docker('pause',cid)
    try:
        lab.wait(new.elect,75)
        require(new.state['term']==term and new.read()==old.read(),'takeover record mismatch')
        print('controller term',term,'on A after B paused',round(time.monotonic()-start,1),flush=True)
        if faults:
            faults.event("primary-node-paused",holder=a,term=term,generation=f["generation"])
        lab.wait(lambda:not ready(),100)
        if faults:
            starter_evolve.guard(call,record["identity"],record["operation"],offline=b)
        try:
            new.step()
        except ValueError as exc:
            require('starter voter' in str(exc) or 'cannot verify core host' in str(exc),
                    'unexpected failover rejection: '+str(exc))
        else:
            raise ValueError('unfenced failover')
        peer,=f['receiverNames']
        require(core_pg.sql(call,peer,'supabase_admin',
            "SELECT count(*) FROM starter_orders WHERE pg_is_in_recovery() AND current_setting('transaction_read_only')='on'")==orders,
            'standby writable or incomplete')
        require(new.read()["database"]["failover"]["generation"]==f["generation"],"unfenced generation changed")
        if faults:
            faults.event("no-fence-no-promotion",term=term,orders=int(orders),readOnly=True)
        print('B unavailable, no retirement proof, A still read-only with',orders,'orders',flush=True)
    finally:
        lab.docker('unpause',cid)
    def b_online():
        try:
            return local_b('get','--raw=/readyz')==b'ok'
        except RuntimeError:
            return False
    lab.wait(b_online,120)
    check_stale = bool(faults)
    try:
        old.write(old.read())
    except StaleVersion:
        check_stale = False
    except (ValueError,RuntimeError):
        if faults:
            raise
    else:
        raise ValueError('old term wrote after takeover')
    new._load()
    require(new.state['holder']==new.holder and new.state['term']==term and
            new.read()['database']['failover']['generation']==f['generation'],
            'stale term altered the elected controller')
    def recovered():
        if faults and not faults.voters_ready(call,new.read()):
            return False
        try:
            return (ready() and new.step()=='watch' and new.state['term']==term and
                    new.read()['database']['failover']['generation']==f['generation'] and
                    core_pg.sql(call,f['primary'],'supabase_admin',
                        'SELECT count(*) FROM starter_orders WHERE NOT pg_is_in_recovery()')==orders)
        except ValueError as exc:
            if faults and str(exc) not in ("configured synchronous receivers must be ready",
                    "probe inconclusive while Kubernetes reports a healthy writer"):
                raise
            return False
        except RuntimeError:
            return False
    lab.wait(recovered,180)
    require(not old.elect(),'old controller not demoted')
    if faults:
        faults.event("old-term-rejected",term=term,generation=f["generation"],writer=b)
    print('stale term rejected, synchronous B recovered and',orders,'orders verified',flush=True)
