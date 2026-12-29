"""Non-authoritative, project-scoped Redis on A/B with three Sentinel voters."""
import base64
import ipaddress
import json
import re
import secrets
import time

from standard_entry import binding, require, dns, OWNER, _matches

LABEL = 'supabase-manager.io/redis'
SLOT = LABEL + '-slot'
IMAGE = 'redis:7.4-alpine'
VOTER_CPU = '100m'

# Read credentials from a Secret volume. Never put passwords in command lines.
# The service addresses survive pod recreation, including in DNS-free clusters.
START = r"""
umask 077
export REDISCLI_AUTH="$(cat /credentials/password)"
cd /data
choose() {
  a=0; b=0
  for ip in $VOTERS; do
    answer=$(timeout 2 redis-cli --raw -h "$ip" -p 26379 SENTINEL get-master-addr-by-name sbi 2>/dev/null | head -1)
    case "$answer" in
      "$FIRST") a=$((a+1));;
      "$SECOND") b=$((b+1));;
    esac
  done
  if [ "$a" -ge 2 ]; then master=$FIRST
  elif [ "$b" -ge 2 ]; then master=$SECOND
  else return 1; fi
}
if [ "$MODE" = voter ]; then
  if [ ! -f sentinel.conf ]; then
    choose || master=$FIRST
    cat >sentinel.conf <<EOF
port 26379
dir /data
requirepass $REDISCLI_AUTH
sentinel announce-ip $SELF
sentinel announce-port 26379
sentinel monitor sbi $master 6379 2
sentinel auth-pass sbi $REDISCLI_AUTH
sentinel down-after-milliseconds sbi 5000
sentinel failover-timeout sbi 30000
sentinel parallel-syncs sbi 1
EOF
  fi
  unset REDISCLI_AUTH
  exec redis-server /data/sentinel.conf --sentinel
fi
# Never restore a prior master's configuration or cache on restart.
# A full replication sync can leave a dump even when scheduled saves are
# disabled. This is the Redis pod's dedicated emptyDir, never the PG volume.
rm -f /data/dump.rdb
until choose; do sleep 1; done
cat >redis.conf <<EOF
port 6379
dir /data
save ""
appendonly no
requirepass $REDISCLI_AUTH
masterauth $REDISCLI_AUTH
replica-announce-ip $SELF
replica-announce-port 6379
replica-read-only yes
replica-serve-stale-data no
repl-diskless-sync-delay 0
maxmemory 32mb
maxmemory-policy allkeys-lru
EOF
if [ "$SELF" != "$master" ]; then echo "replicaof $master 6379" >>redis.conf; fi
unset REDISCLI_AUTH
exec redis-server /data/redis.conf
"""


def pod(node, role, addr, servers, voters, secret, port):
    env = dict(SELF=addr, MODE=role, FIRST=servers[0], SECOND=servers[1], VOTERS=' '.join(voters))
    c = dict(name='redis', image=IMAGE, imagePullPolicy='IfNotPresent',
             command=['sh','-ec',START], env=[dict(name=k,value=v) for k,v in env.items()],
             securityContext=dict(readOnlyRootFilesystem=True,allowPrivilegeEscalation=False,
                                  capabilities=dict(drop=['ALL'])),
             readinessProbe=dict(tcpSocket=dict(port=port),periodSeconds=2,timeoutSeconds=1),
             resources=dict(requests=dict(cpu='10m',memory='12Mi'),
                            limits=dict(memory='48Mi' if role=='voter' else '128Mi')),
             volumeMounts=[dict(name='data',mountPath='/data'),
                           dict(name='auth',mountPath='/credentials',readOnly=True)])
    spec = dict(nodeName=node['name'],enableServiceLinks=False,automountServiceAccountToken=False,
                securityContext=dict(runAsUser=999,runAsNonRoot=True,fsGroup=999,
                                     seccompProfile=dict(type='RuntimeDefault')),
                containers=[c],terminationGracePeriodSeconds=5,
                volumes=[dict(name='data',emptyDir=dict(sizeLimit='64Mi')),
                         dict(name='auth',secret=dict(secretName=secret,defaultMode=0o440))])
    if addr==voters[2]:
        c['command']=['sh','-ec',WATCH_START]
        spec['tolerations']=[dict(key='supabase-manager.io/starter-role',operator='Equal',
                                  value='witness',effect='NoSchedule')]
    # A spinning Sentinel must not consume the cores needed for synchronous
    # commits and etcd. Do not throttle either Redis data process.
    if role=='voter':
        c['resources']['limits']['cpu']=VOTER_CPU
    return spec


# Run from one voter using its mounted credentials. TCP readiness alone
# does not mean a restarted Sentinel has rediscovered both other voters.
CHECK = r"""
export REDISCLI_AUTH="$(cat /credentials/password)"
master=''
for ip in $VOTERS; do
  redis() { timeout 2 redis-cli --raw -h "$ip" -p 26379 "$@"; }
  redis SENTINEL ckquorum sbi | grep -q '^OK ' || exit 1
  info=$(redis SENTINEL master sbi)
  get() { printf '%s\n' "$info" | awk -v key="$1" '$0==key {getline;print;exit}'; }
  [ "$(get flags)" = master ] && [ "$(get num-other-sentinels)" = 2 ] &&
    [ "$(get num-slaves)" = 1 ] || exit 1
  next=$(get ip)
  [ -z "$master" ] || [ "$master" = "$next" ] || exit 1
  master=$next
done
case "$master" in
  "$FIRST") slave=$SECOND;;
  "$SECOND") slave=$FIRST;;
  *) exit 1;;
esac
timeout 2 redis-cli --raw -h "$master" role | head -1 | grep -qx master || exit 1
timeout 2 redis-cli --raw -h "$slave" role | awk -v m="$master" '
  NR==1 && $0=="slave" {s++}
  NR==2 && $0==m {s++}
  NR==4 && $0=="connected" {s++}
  END {exit s!=3}' || exit 1
echo ready
"""

# redis/redis#15908: an ICMP error during ClusterIP endpoint turnover can
# leave hiredis polling a socket indefinitely. Only C monitors the triad.
# Renew the affected voter's data connections without resetting its epoch,
# peer links or process. Never print or pass the existing password in argv.
WATCH = r"""
export REDISCLI_AUTH="$(cat /credentials/password)"
last=''
while sleep 15; do
  hot=''
  for target in $VOTERS; do
    if timeout 2 redis-cli --raw -h "$target" -p 26379 info stats | awk -F: '
      /^instantaneous_eventloop_cycles_per_sec:/ {cycles=$2+0}
      /^instantaneous_ops_per_sec:/ {ops=$2+0;seen=1}
      END {exit !(seen && cycles>5000 && ops<100)}'; then
      hot=$target
      break
    fi
  done
  if [ -n "$hot" ] && [ "$last" = "$hot" ]; then
    if (
""" + CHECK + r"""
    ) >/dev/null; then
      if printf %s "$REDISCLI_AUTH" | timeout 2 redis-cli --raw -h "$hot" -p 26379 -x SENTINEL SET sbi auth-pass | grep -qx OK; then
        echo "Sentinel data links refreshed after sustained idle spin on $hot"
      fi
    fi
    hot=''
  fi
  last=$hot
done
"""
WATCH_START = START.replace('  unset REDISCLI_AUTH','(\n'+WATCH+'\n) &\n  unset REDISCLI_AUTH')


def _wait_voters(call,base):
    end=time.monotonic()+60
    while True:
        try:
            if call('exec','deployment/'+base+'-sc','--','sh','-ec',CHECK,timeout=20).strip()==b'ready':
                return
        except (RuntimeError, ValueError):
            pass
        require(time.monotonic()<end)
        time.sleep(2)


def deploy(call, record, preview=False):
    _, ns, op = binding(record)
    base = record['name']+'-redis'
    e = record['evolution']
    layout = e['ha']['identity']
    require(e['phase']=='complete' and layout['starterRole']=='mixed' and layout['witness']
            and len(layout['replicas'])==1 and len(base)<=60)
    a,b,c = layout['db'],layout['replicas'][0],layout['witness']
    require(all(len({n[k] for n in (a,b,c)})==3 for k in ('name','uid','ip'))
            and all(dns(n['name']) for n in (a,b,c)))
    slots = dict(sa=a,sb=b,sc=c,a=a,b=b)
    refs = {}
    for kind, names in [('secret',['']),('service',slots),('deployment',slots)]:
        for slot in names:
            name = base+('-'+slot if slot else '')
            raw = call('get',kind+'/'+name,'--ignore-not-found','-o','json')
            if not raw:
                continue
            obj=json.loads(raw)
            meta=obj['metadata']
            require(meta['name']==name and meta['namespace']==ns and not meta.get('deletionTimestamp')
                    and meta['annotations'][OWNER]==op and meta['labels'][LABEL]==op)
            refs[kind,slot]=obj
    changed = len(refs)!=11
    upgrades=[]
    require(not refs or ('secret','') in refs)
    if any(k=='deployment' for k,_ in refs):
        require(all(('service',s) in refs for s in slots))

    def ensure(kind,slot,**fields):
        name = base+('-'+slot if slot else '')
        labels = {LABEL:op,SLOT:slot} if slot else {LABEL:op}
        meta=dict(namespace=ns,name=name,labels=labels,annotations={OWNER:op})
        obj=dict(apiVersion='apps/v1' if kind=='Deployment' else 'v1',kind=kind,metadata=meta,**fields)
        old=refs.get((kind.lower(),slot))
        if old:
            if kind=='Deployment' and slot.startswith('s'):
                prior=old['spec']['template']['spec']['containers'][0]
                desired=obj['spec']['template']['spec']['containers'][0]
                changes=[]
                prefix='/spec/template/spec/containers/0'
                if 'cpu' not in prior['resources']['limits']:
                    del desired['resources']['limits']['cpu']
                    changes.append(dict(op='add',path=prefix+'/resources/limits/cpu',value=VOTER_CPU))
                if slot=='sc' and prior['command']==['sh','-ec',START]:
                    changes.append(dict(op='replace',path=prefix+'/command/2',value=WATCH_START))
                    desired['command']=['sh','-ec',START]
                if changes:
                    upgrades.append(('deployment/'+name,old['metadata']['resourceVersion'],changes))
            require(_matches(old,obj))
            if kind=='Service':
                require(old['spec']['selector']==labels and not old['spec'].get('externalIPs'))
            if kind=='Deployment':
                spec=old['spec']['template']['spec']
                container,=spec['containers']
                require(not any(spec.get(k) for k in ('initContainers','hostNetwork','hostPID','hostIPC'))
                        and not any(container.get(k) for k in ('args','envFrom','lifecycle','ports'))
                        and not container['securityContext'].get('privileged'))
            return old
        if not preview:
            return json.loads(call('create','-f','-','-o','json',body=json.dumps(obj).encode()))

    secret = refs.get(('secret',''))
    if secret:
        pw=secret['data']['password']
        require(re.fullmatch(b'[0-9a-f]{64}',base64.b64decode(pw,validate=True)))
    else:
        pw=base64.b64encode(secrets.token_hex(32).encode()).decode()
    ensure('Secret','',type='Opaque',immutable=True,data=dict(password=pw))
    addresses={}
    for slot in slots:
        port=26379 if slot.startswith('s') else 6379
        item=ensure('Service',slot,spec=dict(type='ClusterIP',selector={LABEL:op,SLOT:slot},
                    ports=[dict(port=port,targetPort=port,protocol='TCP')]))
        if item:
            addresses[slot]=str(ipaddress.IPv4Address(item['spec']['clusterIP']))
    if len(addresses)!=5:
        require(preview)
        return dict(changed=True)
    require(len(set(addresses.values()))==5)
    servers=[addresses[i] for i in 'ab']
    voters=[addresses['s'+i] for i in 'abc']
    for slot,node in slots.items():
        voter=slot.startswith('s')
        spec=pod(node,'voter' if voter else 'data',addresses[slot],servers,voters,base,26379 if voter else 6379)
        labels={LABEL:op,SLOT:slot}
        ensure('Deployment',slot,spec=dict(replicas=1,strategy=dict(type='Recreate'),
            selector=dict(matchLabels=labels),template=dict(metadata=dict(labels=labels),spec=spec)))
    if upgrades and not preview:
        _wait_voters(call,base)
        for ref,version,changes in upgrades:
            patch=[dict(op='test',path='/metadata/resourceVersion',value=version),*changes]
            call('patch',ref,'--type=json','-p',json.dumps(patch))
            call('rollout','status',ref,'--timeout=60s',timeout=65)
            _wait_voters(call,base)
    return dict(changed=changed or bool(upgrades),secret=base,master='sbi',servers=[ip+':6379' for ip in servers],
                sentinels=[ip+':26379' for ip in voters])
