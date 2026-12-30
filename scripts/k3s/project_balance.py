"""Place the two V3 stateless Deployments on the original host and admitted workers.

Keep Service selectors and Deployment UIDs intact, so subsequent updates to
function source, keys and settings continue to reach every replica.
"""
import json
import time
import re
from types import SimpleNamespace

import cluster_join as join
import compute_nodes
import topology
import v3_pool
from ssh_deploy import require

FLOOR = 'supabase-manager.io/ess-original-min'
MARK = 'supabase-manager.io/project-placement'
PATH = '/metadata/annotations/' + MARK.replace('/', '~1')
ROLES = ('rest', 'functions')


def _get(call, args, kind, role):
    name = args.project+'-'+role
    obj = json.loads(call('get', kind+'/'+name, '-o', 'json'))
    meta = obj['metadata']
    require(meta['namespace'] == args.namespace and meta['name'] == name and meta['uid']
            and not meta.get('deletionTimestamp') and meta['annotations'][join.OWNER] == args.operation,
            'Project resource replaced')
    return obj


def _healthy(obj):
    count = obj['spec']['replicas']
    status = obj.get('status', {})
    return count > 0 and status.get('observedGeneration', 0) >= obj['metadata']['generation'] and all(
        status.get(k) == count for k in ('updatedReplicas', 'replicas', 'availableReplicas', 'readyReplicas'))


def _endpoints(call, name, seats):
    slices = topology._items(call, 'endpointslices.discovery.k8s.io', '-l', 'kubernetes.io/service-name='+name)
    nodes = {e.get('nodeName') for s in slices for e in s.get('endpoints', [])
             if e.get('conditions', {}).get('ready') is True and not e['conditions'].get('terminating')}
    return nodes == {s['name'] for s in seats}


def _nodes(call, args, seats):
    inventory = {node['name']:(node,obj) for node,obj in compute_nodes._inventory(call)}
    require(len({s['name'] for s in seats}) == len(seats) == len({s['ip'] for s in seats}),
            'Duplicate application nodes')
    for index, seat in enumerate(seats):
        node, obj = inventory[seat['name']]
        labels = obj['metadata']['labels']
        require(node['schedulable'] and node['ip'] and node['ip'] == seat['ip'] and node['uid'] == seat['uid']
                and labels[topology.HOST] == node['name'] and (not index or (
                    labels.get(join.PROJECT) == args.operation and
                    (labels.get(join.ROLE)=='mixed' if node['control'] else labels.get(join.ROLE,'worker')=='worker'))),
                'Missing, replaced or unverified application node')


def _layout(obj, seats):
    if len(seats) == 1:
        return dict(nodeName=seats[0]['name'], topologySpreadConstraints=[dict(
            topologyKey=topology.HOST, maxSkew=1, whenUnsatisfiable='ScheduleAnyway',
            labelSelector=obj['spec']['selector'])])
    # Match topology.place's per-revision spread without rerendering (and
    # potentially replacing) the currently deployed code, credentials or limits.
    terms = [dict(matchFields=[dict(key='metadata.name', operator='In', values=[seat['name']])])
             for seat in seats]
    return dict(affinity=dict(nodeAffinity=dict(requiredDuringSchedulingIgnoredDuringExecution=dict(
        nodeSelectorTerms=terms))), topologySpreadConstraints=[dict(
            topologyKey=topology.HOST, minDomains=len(seats), maxSkew=1,
            nodeAffinityPolicy='Honor', nodeTaintsPolicy='Honor', whenUnsatisfiable='DoNotSchedule',
            matchLabelKeys=['pod-template-hash'], labelSelector=obj['spec']['selector'])])


def _targets(call,args):
    targets = {}
    for hpa in topology._items(call, 'horizontalpodautoscalers'):
        ref = hpa['spec']['scaleTargetRef']
        if ref['kind'] == 'Deployment' and ref['name'] in {args.project+'-'+r for r in ROLES}:
            require(ref['name'] not in targets, 'Multiple autoscalers for one workload')
            targets[ref['name']] = hpa
    return targets


def _validate_hpa(args,meta,hpa):
    m = hpa['metadata']
    annotations = m.get('annotations',{})
    require(m['name']==meta['name'] and m['namespace']==args.namespace and not m.get('ownerReferences')
            and annotations.get(join.OWNER)==args.operation
            and annotations.get('supabase-manager.io/scaling-target')==meta['uid']
            and not m.get('deletionTimestamp'), 'Foreign autoscaler')


def _inspect(args, withdrawing=None):
    import runtime_catalog
    if getattr(args, 'ess_call', None):
        call = args.ess_call
        nodes = compute_nodes.discover(call)
    else:
        call, nodes, _ = join._cluster(args)
    inventory = {n['name']:n for n in nodes}
    targets = _targets(call,args)
    pair, seats = {}, None
    for role in ROLES:
        obj = _get(call, args, 'deployment', role)
        svc = _get(call, args, 'service', role)['spec']
        spec, meta = obj['spec'], obj['metadata']
        ann, name = meta['annotations'], meta['name']
        pod = spec['template']['spec']
        app, = pod['containers']
        selector = {topology.INSTANCE:args.project, topology.COMPONENT:role, topology.MANAGER:'supabase-manager'}
        rolling = spec['strategy'].get('rollingUpdate', {})
        require(_healthy(obj) and not spec.get('paused') and topology.PLACEMENT not in ann
                and topology.AUTOSCALE not in ann and app['name'] == role and app['image'] == runtime_catalog.application(call,obj,role)
                and spec['selector'] == dict(matchLabels=selector) and svc['selector'] == selector
                and svc['type'] == 'ClusterIP' and svc.get('internalTrafficPolicy','Cluster') == 'Cluster'
                and not svc.get('publishNotReadyAddresses') and not pod.get('nodeSelector')
                and spec['strategy']['type'] == 'RollingUpdate' and rolling.get('maxUnavailable') == 0
                and rolling.get('maxSurge') == 1, 'Application unavailable or conflicting rollout policy')
        if MARK in ann:
            current = json.loads(ann[MARK])
            require(len(current) >= 2 and 'nodeName' not in pod, 'Invalid managed placement')
        else:
            anchor = inventory[pod['nodeName']]
            current = [{k:anchor[k] for k in ('name','uid','ip')}]
            require('affinity' not in pod, 'Unexpected application affinity')
        layout = _layout(obj, current)
        # A restarted drain may have completed only the first rollout.
        # Permit exactly one pinned worker to differ between the two layouts.
        remaining = [s for s in current if s != withdrawing]
        require(remaining and remaining[0] == current[0] and len(current)-len(remaining) <= 1
                and all(pod.get(k) == v for k,v in layout.items()) and (seats is None or remaining == seats),
                'Placement conflict; reconcile the project before adding servers')
        seats = remaining
        hpa = targets.get(name)
        if hpa:
            _validate_hpa(args,meta,hpa)
        else:
            require(len(current) <= spec['replicas'] <= max(8, len(current)), 'Unexpected application scale')
        require(_endpoints(call, name, current), 'Application service endpoints not Ready')
        pair[role] = obj, hpa
    if getattr(args, 'ess_call', None):
        require(seats[0] == args.anchor and inventory[seats[0]['name']]['control'], 'Unexpected ESS anchor')
    _nodes(call, args, seats)
    limits = {(h['spec'].get('minReplicas', 1), h['spec']['maxReplicas']) if h else None
              for _, h in pair.values()}
    require(len(limits)==1, 'Inconsistent application autoscalers')
    if getattr(args, 'ess_call', None):
        require(None not in limits,'ESS requires both project autoscalers')
        for dep,_ in pair.values():
            labels = dep['metadata'].get('labels',{})
            require(all(labels.get(k,v)==v for k,v in dep['spec']['selector']['matchLabels'].items()),
                    'Conflicting deployment labels')
    return call, pair, seats


def minimum(args):
    # A scale event may be in progress. Check ownership and limits, not
    # steady-state replicas or transient EndpointSlice availability.
    call, _, _ = join._cluster(args)
    targets = _targets(call,args)
    if not targets:
        return 0
    require(len(targets)==len(ROLES), 'Incomplete application autoscalers')
    limits = set()
    for role in ROLES:
        meta = _get(call,args,'deployment',role)['metadata']
        hpa = targets[meta['name']]
        _validate_hpa(args,meta,hpa)
        limits.add((hpa['spec'].get('minReplicas',1),hpa['spec']['maxReplicas']))
    require(len(limits)==1, 'Inconsistent application autoscalers')
    return limits.pop()[0]


def _floor(call, args, role, expected, count, original=False):
    # The HPA controller updates status even when policy has not changed.
    # Re-read its resourceVersion; never overwrite another operator's policy.
    hpa = _get(call, args, 'horizontalpodautoscaler', role)
    meta = hpa['metadata']
    require(meta['uid']==expected['metadata']['uid'] and hpa['spec']==expected['spec']
            and meta['annotations']==expected['metadata']['annotations'] and not meta.get('ownerReferences'),
            'Concurrent autoscaler change')
    patch = [dict(op='test',path='/metadata/'+k,value=meta[k]) for k in ('uid','resourceVersion')]
    if original is not False and meta['annotations'].get(FLOOR) != original:
        path = '/metadata/annotations/' + FLOOR.replace('/', '~1')
        patch.append(dict(op='remove',path=path) if original is None else dict(op='add',path=path,value=original))
    if hpa['spec'].get('minReplicas',1) != count:
        patch.append(dict(op='add',path='/spec/minReplicas',value=count))
    if len(patch) == 2:
        return hpa
    return json.loads(call('patch','horizontalpodautoscaler/'+meta['name'],'--type=json',
                           '-p',json.dumps(patch),'-o','json'))


def _unchanged(current, previous, hpa):
    # Scale updates are independent of template ownership and code releases.
    def spec(obj):
        return {k:v for k,v in obj['spec'].items() if not hpa or k!='replicas'}
    return (current['metadata']['uid']==previous['metadata']['uid']
            and current['metadata']['annotations'].get(topology.WORKER_RELEASE)
            == previous['metadata']['annotations'].get(topology.WORKER_RELEASE)
            and current['metadata']['annotations'].get(MARK)==previous['metadata']['annotations'].get(MARK)
            and spec(current)==spec(previous))


def _budget(pair, count):
    for role, (obj, hpa) in pair.items():
        if hpa:
            maximum = hpa['spec']['maxReplicas']
            require(max(count, obj['spec']['replicas'], hpa['spec'].get('minReplicas',1)) <= maximum <= 8,
                    'Application autoscaler maximum exceeded')
        if role == 'rest':
            peak = hpa['spec']['maxReplicas'] if hpa else max(count,obj['spec']['replicas'])
            require(v3_pool.fits_rest_budget(obj['spec'], peak), 'PgBouncer client budget exceeded')


def _require_unsigned(pair):
    require(all(topology.WORKER_RELEASE not in obj["metadata"]["annotations"] for obj,_ in pair.values()),
            "Worker-managed placement requires a signed change")


def preflight(args):
    _, pair, seats = _inspect(args)
    _require_unsigned(pair)
    _budget(pair, len(seats)+1)
    return True


def verify_mixed(args, anchor, peer):
    # Re-read both live EndpointSlices and their shared layout after rollout.
    # Existing application workers can also occupy seats.
    _, pair, seats = _inspect(args)
    a, b = ({k:node[k] for k in ('name','ip','uid')} for node in (anchor,peer))
    require(seats[0] == a and b in seats[1:], 'Mixed placement does not match the database pair')
    _budget(pair, len(seats))


def _patch(call, obj, seats, replicas):
    meta = obj['metadata']
    patch = [dict(op='test', path='/metadata/'+k, value=meta[k]) for k in ('uid','resourceVersion')]
    if len(seats)>1:
        patch.append(dict(op='add',path=PATH,value=json.dumps(seats,sort_keys=True,separators=(',',':'))))
    elif MARK in meta['annotations']:
        patch.append(dict(op='remove',path=PATH))
    pod = obj['spec']['template']['spec']
    layout = _layout(obj,seats)
    for k in ('nodeName','affinity','topologySpreadConstraints'):
        path = '/spec/template/spec/'+k
        if k in layout:
            patch.append(dict(op='add',path=path,value=layout[k]))
        elif k in pod:
            patch.append(dict(op='remove',path=path))
    if replicas is not None:
        patch.append(dict(op='replace',path='/spec/replicas',value=replicas))
    return json.loads(call('patch','deployment/'+meta['name'],'--type=json','-p',json.dumps(patch),'-o','json'))


def _wait(call,args,role,changed,seats):
    deadline = time.monotonic()+120
    while True:
        current = _get(call,args,'deployment',role)
        require(current['metadata']['uid'] == changed['metadata']['uid']
                and current['spec']['template'] == changed['spec']['template'], 'Concurrent release detected')
        if _healthy(current) and _endpoints(call,current['metadata']['name'],seats):
            return
        require(time.monotonic()<deadline,'Application endpoints did not converge')
        time.sleep(2)


def _change(args,worker,remove):
    call, pair, before = _inspect(args)
    _require_unsigned(pair)
    seat = {k:worker[k] for k in ('name','ip','uid')}
    elastic = bool(getattr(args, 'ess_call', None))
    if elastic and remove:
        after = [s for s in before if s != seat]
        require(after and after[0]==before[0], 'Cannot remove anchor')
    elif remove:
        require(len(before)>1 and before[-1]==seat,'Only the latest worker can be withdrawn')
        after = before[:-1]
    else:
        if seat in before[1:]:
            return worker
        after = before+[seat]
    _budget(pair,len(after))
    _nodes(call,args,after)
    changed, raised = {}, {}
    try:
        for role,(_,hpa) in pair.items():
            if hpa and hpa['spec'].get('minReplicas',1) < len(after):
                base = hpa['metadata']['annotations'].get(FLOOR, str(hpa['spec'].get('minReplicas',1)))
                raised[role] = _floor(call,args,role,hpa,len(after),base if elastic else False)

        for role,(obj,hpa) in pair.items():
            if after == before:
                break
            # A prior rollout may take minutes. Recheck identity and use the
            # latest resourceVersion without overwriting a concurrent release.
            current = _get(call,args,'deployment',role)
            require(_unchanged(current,obj,hpa), 'Application changed during rollout')
            _nodes(call,args,after)
            # Disabling HPA retains its last scale. Adding a host must not
            # silently discard that capacity; only withdraw a single seat.
            replicas = max(len(after),current["spec"]["replicas"] - int(remove))
            if hpa:
                expected = raised.get(role,hpa)
                _floor(call,args,role,expected,expected['spec'].get('minReplicas',1))
                require(0 < current['spec']['replicas'] <= expected['spec']['maxReplicas'], 'Unexpected scale')
                if current['spec']['replicas'] >= replicas:
                    replicas = None
            changed[role] = _patch(call,current,after,replicas)
            _wait(call,args,role,changed[role],after)
        _nodes(call,args,after)
        # Lower the temporary floor only once both Services have evacuated the host.
        if elastic and remove:
            for role,(_,hpa) in pair.items():
                if hpa and FLOOR in hpa['metadata']['annotations']:
                    base = int(hpa['metadata']['annotations'][FLOOR])
                    require(1 <= base <= hpa['spec']['minReplicas'], 'Invalid ESS floor')
                    raised[role] = _floor(call,args,role,hpa,max(base,len(after)),
                                          None if len(after)<=base else str(base))
    except Exception:
        failures = []
        for role in reversed(raised):
            try:
                prior = pair[role][1]
                _floor(call,args,role,raised[role],prior['spec'].get('minReplicas',1),
                       prior['metadata']['annotations'].get(FLOOR))
            except Exception:
                failures.append(role+' HPA')
        for role in reversed(changed):
            try:
                now = _get(call,args,'deployment',role)
                previous = changed[role]
                require(_unchanged(now,previous,pair[role][1]), 'Concurrent deployment change')
                replicas = pair[role][0]["spec"]["replicas"]
                if pair[role][1]:
                    replicas = None
                    if (role in raised and role+' HPA' not in failures and
                            now['spec']['replicas'] == len(after) and pair[role][0]['spec']['replicas'] < len(after)):
                        replicas = pair[role][0]['spec']['replicas']
                reverted = _patch(call,now,before,replicas)
                _wait(call,args,role,reverted,before)
            except Exception:
                failures.append(role)
        require(not failures,'Reconcile application placement: '+','.join(failures))
        raise
    return worker


def apply(args,worker):
    return _change(args,worker,False)


def rollback(args,worker):
    return _change(args,worker,True)


def _ess_args(call, namespace, name, anchor, operation):
    db = json.loads(call('get','deployment/'+name+'-pg','-o','json'))['metadata']
    owner = db.get('annotations',{}).get(join.OWNER,'')
    require(db['namespace']==namespace and db['name']==name+'-pg' and db['uid']
            and operation==owner and not db.get('deletionTimestamp') and re.fullmatch('[a-f0-9]{32}',owner),
            'Unexpected ESS project')
    return SimpleNamespace(ess_call=call, namespace=namespace, project=name, operation=owner,
                           anchor={k:anchor[k] for k in ('name','ip','uid')})


def ess_inspect(call, namespace, name, anchor, *, operation):
    _, pair, seats = _inspect(_ess_args(call,namespace,name,anchor,operation))
    _budget(pair,len(seats))
    return pair, seats


def ess_change(call, namespace, name, worker, anchor, remove=False, *, operation):
    """Only called with a pinned worker from the compute controller's ESS journal."""
    args = _ess_args(call,namespace,name,anchor,operation)
    require(worker['id'] and worker['operation'] and worker['uid'], 'Missing ESS identity')
    _, pair, seats = _inspect(args)
    enrolled = any(s['uid']==worker['uid'] for s in seats)
    _budget(pair,len(seats)+int(not remove and not enrolled))
    live,obj = compute_nodes._pin(call,worker['name'],worker['ip'],worker['uid'])
    meta = obj['metadata']
    labels = meta['labels']
    require(live['schedulable'] and labels.get(join.PROJECT,args.operation)==args.operation
            and labels.get(join.ROLE,'worker')=='worker' and labels[topology.HOST]==live['name'],
            'ESS worker unavailable or owned by another project')
    if join.PROJECT not in labels:
        require(not remove,'Unowned ESS worker')
        patch = [dict(op='test',path='/metadata/'+k,value=meta[k]) for k in ('uid','resourceVersion')]
        patch.append(dict(op='add',path='/metadata/labels/'+join.PROJECT.replace('/','~1'),value=args.operation))
        call('patch','node/'+live['name'],'--type=json','-p',json.dumps(patch),'-o','json')
    # Older releases marked the Pod templates but not the Deployments. Pin
    # resourceVersion before filling missing labels required by compute drain.
    for dep,_ in pair.values():
        meta = dep['metadata']
        labels = dep['spec']['selector']['matchLabels']
        if not labels.items() <= meta.get('labels',{}).items():
            patch = [dict(op='test',path='/metadata/'+k,value=meta[k]) for k in ('uid','resourceVersion')]
            patch.append(dict(op='add',path='/metadata/labels',value={**meta.get('labels',{}),**labels}))
            call('patch','deployment/'+meta['name'],'--type=json','-p',json.dumps(patch),'-o','json')
    return _change(args,worker,remove)
