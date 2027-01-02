"""Paired V3 controllers. One Kubernetes CAS covers both the term and HA journal."""
import base64
import copy
import json
import re
import secrets
import time
from contextlib import nullcontext

import checkpoint
from compute import require
import starter_evolve

TIMEOUT = 15
KEY = 'supabase-manager.io/starter-controller'
# The Worker pins field ownership across activation, election and renewal.
FIELD_MANAGER = 'kubectl-replace'


def _payload(state):
    raw = checkpoint._encode(state)
    require(len(raw) < 900000, 'controller record too large')
    return {'journal': base64.b64encode(raw).decode()}


def _binding(record):
    layout = record['identity']
    require(layout.get('starterRole') == 'mixed' and layout.get('witness')
            and len(layout['replicas']) == 1 and record.get('installed')
            and not record.get('migration') and not layout.get('readers')
            and re.fullmatch('[a-f0-9]{32}', record['operation']), 'standard mixed HA required')
    return dict(cluster=record['cluster'], namespace=record['namespace'],
                operation=record['operation'], name=record['name'])


def bootstrap(call, record):
    bind = _binding(record)
    failover = record['database']['failover']
    require(failover['phase']=='watch' and failover.get('armed'), 'verified HA sample required')
    starter_evolve.guard(call,record['identity'],record['operation'])
    starter_evolve.live_witness(call,record['identity'])
    for name, uid in [('kube-system',bind['cluster']), (bind['namespace'],record['identity']['namespaceUID'])]:
        require(json.loads(call('get','namespace/'+name,'-o','json'))['metadata']['uid']==uid,
                'wrong controller cluster')
    meta = dict(name=bind['name']+'-controller',namespace=bind['namespace'],
                annotations={KEY:bind['operation']})
    state = dict(record=record,term=0,holder='',busy=False)
    obj = dict(apiVersion='v1',kind='Secret',metadata=meta,type='Opaque',data=_payload(state))
    uid = call('create','-f','-','-o','jsonpath={.metadata.uid}',body=checkpoint._encode(obj)).decode().strip()
    require(uid, 'missing controller UID')
    return dict(bind,uid=uid)


class Member:
    def __init__(self, call, binding, member, mirror=None):
        target = getattr(call, "kube_target", None)
        if isinstance(target, tuple) and target[1] == binding["namespace"]:
            try:
                import compute_reads
            except ModuleNotFoundError as error:
                if error.name != "compute_reads":
                    raise
            else:
                call = compute_reads.wrap(*target, call, controller=binding["name"])
        self.call, self.binding, self.member, self.mirror = call, binding, member, mirror
        self.holder = member+'/'+secrets.token_hex(16)
        self.last = self.rv = None

    def _load(self):
        b = self.binding
        obj = json.loads(self.call('get','secret/'+b['name']+'-controller','-o','json'))
        meta = obj['metadata']
        require(meta['uid']==b['uid'] and meta['namespace']==b['namespace']
                and meta['annotations'][KEY]==b['operation'] and not meta.get('deletionTimestamp')
                and obj['type']=='Opaque', 'controller object replaced')
        state = json.loads(base64.b64decode(obj['data']['journal'],validate=True))
        record = state['record']
        require(dict(_binding(record),uid=meta['uid'])==b and type(state['term']) is int
                and type(state['busy']) is bool, 'controller identity mismatch')
        layout = record['identity']
        require(self.member in (layout['db']['name'],layout['replicas'][0]['name']),
                'controller outside data pair')
        if self.mirror:
            old = self.mirror.read()
            require(checkpoint._binding(old)==checkpoint._binding(record)
                    and old['database']['failover']['generation']<=record['database']['failover']['generation'],
                    'controller state regressed')
            if old!=record:
                self.mirror.write(record)
        self.obj,self.state = obj,state
        self.rv = meta['resourceVersion']

    def _commit(self):
        require(self.state['holder']==self.holder, 'controller not elected')
        self._replace(heartbeat=True)

    def _replace(self,*,heartbeat=False):
        self.obj['data'] = _payload(self.state)
        self.obj['metadata']['resourceVersion'] = self.rv
        # A renewal must change the object even if no sample has changed.
        if heartbeat:
            self.obj['metadata']['annotations'][KEY+'-beat'] = secrets.token_hex(8)
            self.obj['metadata']['annotations'][KEY+'-observed'] = str(int(time.time()))
        self.rv = self.call('replace','-f','-','--field-manager='+FIELD_MANAGER,
                            '-o','jsonpath={.metadata.resourceVersion}',
                            body=checkpoint._encode(self.obj)).decode().strip()
        require(self.rv,'controller commit not confirmed')

    def reserve_runtime(self, nonce):
        """One CAS parks the current term. Older peers also see a foreign busy holder."""
        state=self.state
        require(state["holder"] and state["term"]>0 and not state["busy"]
                and "maintenance" not in state and re.fullmatch("[a-f0-9]{32}",nonce)
                and state["record"]["database"]["failover"]["phase"]=="watch","controller is not idle")
        state.update(maintenance=dict(holder=state["holder"],nonce=nonce),
                     busy=True,holder="maintenance/"+nonce)
        self._replace()

    def resume_runtime(self, nonce, record):
        state=self.state
        pin=state["maintenance"]
        require(state["busy"] and state["holder"]=="maintenance/"+nonce and pin["nonce"]==nonce
                and checkpoint._binding(record)==checkpoint._binding(state["record"])
                and record["database"]["failover"]["phase"]=="watch"
                and record["database"]["failover"]["armed"], "maintenance binding changed")
        del state["maintenance"]
        state.update(holder=pin["holder"],busy=False,record=record)
        self._replace()

    def elect(self):
        self._load()
        state = self.state
        if "maintenance" in state:
            require(state["busy"],"invalid maintenance receipt")
            return False
        if self.last != self.rv:
            self.last,self.since = self.rv,time.monotonic()
        if state['holder']!=self.holder:
            # No time-based theft during a potentially unacknowledged SQL,
            # fencing or routing mutation. Recovery needs physical exclusion.
            if state['busy'] or (state['holder'] and time.monotonic()-self.since<TIMEOUT):
                return False
            starter_evolve.live_witness(self.call,state['record']['identity'])
            state.update(term=state['term']+1,holder=self.holder)
        state['busy'] = state['record']['database']['failover']['phase']!='watch'
        self._commit()
        return True

    def read(self):
        return copy.deepcopy(self.state['record'])

    def write(self,record):
        require(checkpoint._binding(self.state['record'])==checkpoint._binding(record),
                'changed controller binding')
        self.state['record']=copy.deepcopy(record)
        self._commit()
        if self.mirror:
            self.mirror.write(record)

    def step(self, transport=None):
        import v3
        if not self.elect():
            return 'following'
        result = v3.reconcile(self.call,self,transport)
        if self.state['busy']:
            self.state['busy']=False
            self._commit()
        return result


def watch(member, transport=None, *, root=None):
    previous = None
    while True:
        try:
            with checkpoint.controller_tick(root) if root else nullcontext():
                phase = member.step(transport)
            print(phase,flush=True)
            # Every step still re-elects by CAS and validates the live witness.
            # Only poll slowly when idle or waiting on the same phase. Re-arm
            # immediately after finish, before accepting another failure.
            advanced = phase != previous and phase != 'following' and (phase != 'watch' or previous == 'finish')
            previous = phase
            if advanced:
                continue
        except checkpoint.RuntimeBusy:
            pass
        except (ValueError,RuntimeError,KeyError,TypeError,IndexError,OSError) as exc:
            print('paired controller blocked',type(exc).__name__,flush=True)
        time.sleep(1)


def initialize(call, root, journal):
    import v3_evolve
    require(isinstance(journal,v3_evolve.Target),'completed starter evolution required')
    data=root.read()
    require('pairedController' not in data,'controller already bound or initialization interrupted')
    record=journal.read()
    _binding(record)
    # A crash between the local intent and Secret creation must not reactivate
    # a legacy local-only watch. Never automatically adopt a same-name Secret.
    data['pairedController'] = {}
    root.write(data)
    binding = bootstrap(call,record)
    data['pairedController'] = binding
    root.write(data)
    return binding


def peer(argv):
    import argparse
    from pathlib import Path
    import core_fence
    import release
    p=argparse.ArgumentParser(allow_abbrev=False)
    p.add_argument('--binding',required=True,type=Path)
    p.add_argument('--kubeconfig',required=True)
    p.add_argument('--management',type=Path)
    args=p.parse_args(argv)
    bind=json.loads(args.binding.read_bytes())
    call=release.kubectl(args.kubeconfig,bind['namespace'])
    require(json.loads(call('get','namespace/kube-system','-o','json'))['metadata']['uid']==bind['cluster'],
            'wrong cluster')
    while True:
        secret=json.loads(call('get','secret/'+bind['name']+'-controller','-o','json'))
        require(secret['metadata']['uid']==bind['uid'],'controller object replaced')
        data=json.loads(base64.b64decode(secret['data']['journal'],validate=True))
        if 'pending' not in data:
            break
        time.sleep(10)
    record=data['record']
    require(dict(_binding(record),uid=bind['uid'])==bind,'wrong controller')
    node=record['identity']['replicas'][0]
    watch(Member(call,bind,node['name']),core_fence.management(args.management) if args.management else None)


def stage_peer(call,run,args,hostname,*,reuse_template=False,dedicated=False):
    """Pin the pending object on B while the approved one-shot SSH session is alive."""
    require(re.fullmatch('[a-z][a-z0-9-]{0,47}',args.project),'invalid controller project')
    if dedicated:
        require(not reuse_template and re.fullmatch("[0-9a-f]{32}",args.operation),"invalid dedicated peer")
    binding=dict(cluster=args.cluster,namespace=args.namespace,name=args.project,operation=args.operation)
    meta=dict(name=args.project+'-controller',namespace=args.namespace,annotations={KEY:args.operation})
    obj=dict(apiVersion='v1',kind='Secret',metadata=meta,type='Opaque',data=_payload(dict(pending=hostname)))
    uid=call('create','-f','-','-o','jsonpath={.metadata.uid}',body=checkpoint._encode(obj)).decode().strip()
    require(uid,'missing peer registration')
    binding['uid']=uid
    # Never replace another project's template, even if it appeared after preview.
    template = 'cmp -s sbi-starter-peer@.service "$unit"' if reuse_template else """
tmp=$(mktemp /etc/systemd/system/.sbi-peer.XXXXXXXX)
trap 'rm -f "$tmp"' EXIT
install -m 0644 sbi-starter-peer@.service "$tmp"
ln -T "$tmp" "$unit"
systemctl daemon-reload
"""
    directory = "/opt/sbi-peer-"+args.operation if dedicated else "/opt/sbi/scripts/k3s"
    if dedicated:
        template = f'test "$(systemctl show sbi-starter-peer@{args.project}.service -p FragmentPath --value)" = "/etc/systemd/system/sbi-starter-peer@{args.project}.service"'
    run(f"""
cd {directory}
test -s starter_controller.py
python3 -IB v3.py controller-peer --help >/dev/null
if ! test -d /etc/sbi/manager; then
  install -d -m 0700 /etc/sbi/manager
fi
test "$(realpath /etc/sbi/manager)" = /etc/sbi/manager
test "$(stat -c %u /etc/sbi/manager)" = 0
test -z "$(find /etc/sbi/manager -maxdepth 0 -perm /022 -print)"
f=/etc/sbi/manager/{args.project}-controller.json
test ! -e "$f" && test ! -L "$f" || exit 1
(umask 077; set -C; cat >"$f")
unit=/etc/systemd/system/sbi-starter-peer@.service
{template}
systemctl enable --now sbi-starter-peer@{args.project}.service
""",data=checkpoint._encode(binding),timeout=60)
    return binding


def activate(call,binding,record):
    """Complete the empty placeholder exactly once under A's install lock."""
    require(dict(_binding(record),uid=binding['uid'])==binding,'unexpected peer registration')
    obj=json.loads(call('get','secret/'+binding['name']+'-controller','-o','json'))
    meta=obj['metadata']
    require(meta['uid']==binding['uid'] and not meta.get('deletionTimestamp')
            and meta['namespace']==binding['namespace'] and meta['annotations'][KEY]==binding['operation']
            and obj['type']=='Opaque','peer registration replaced')
    if obj['data']==_payload(dict(pending=record['identity']['replicas'][0]['name'])):
        require(record['database']['failover']['phase']=='watch','expected observation phase')
        starter_evolve.guard(call,record['identity'],record['operation'])
        starter_evolve.live_witness(call,record['identity'])
        obj['data']=_payload(dict(record=record,term=0,holder='',busy=False))
        call('replace','-f','-','--field-manager='+FIELD_MANAGER,body=checkpoint._encode(obj))
