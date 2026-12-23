"""Read-only BGSGS deployment checks. Never read secret values or change the cluster."""
import json
import re

from system_edge import OWNER, REV, MEMORY_MIB, MAX_PODS, WORKERS, MAX_POOL


# Inputs are workload specs, never Secret values. Check the integrations used by
# the scheduled jobs as well as the credentials needed for a basic health check.
REQUIRED = ('BGSGS_DATABASE_URL', 'SUPABASE_URL', 'SUPABASE_SERVICE_ROLE_KEY', 'SUPABASE_ANON_KEY',
            'BGSGS_CLOCK_TOKEN', 'BGSGS_MAIL_URL', 'BGSGS_MAIL_SECRET', 'BGSGS_ALERT_TOKEN',
            'BGSGS_ALERT_URL', 'HA_EDGE_JWT_SECRET')


def bindings(pod, required, base):
    env = {e['name']: e.get('valueFrom',{}).get('secretKeyRef',{})
           for e in pod['spec']['containers'][0].get('env',[])}
    names = set()
    for name in required:
        ref = env.get(name,{})
        if (ref.get('key') != ('BGSGS_CLOCK_TOKEN' if name == 'CLOCK' else name)
                or ref.get('optional') or not ref.get('name','').startswith(base+'-key-')):
            raise ValueError('missing integration '+name)
        names.add(ref['name'])
    return names


def check(k, project, namespace, operation):
    if not all(re.fullmatch(r'[a-z][a-z0-9-]{0,62}', s) for s in (project, namespace)):
        raise ValueError("invalid target")
    if not re.fullmatch('[a-f0-9]{32}', operation):
        raise ValueError("invalid owner")
    base = project + '-sys-bgsgs'
    service = json.loads(k('get', 'service/'+base, '-o', 'json'))
    meta = service['metadata']
    rev = meta['annotations'][REV]
    if not (meta['namespace'] == namespace and meta['annotations'][OWNER] == operation
            and not meta.get('deletionTimestamp') and re.fullmatch('[a-f0-9]{24}', rev)
            and service['spec']['type'] == 'ClusterIP'
            and service['spec'].get('trafficDistribution') == 'PreferSameNode'
            and service['spec']['selector'] == {'sbi-release': rev, 'sbi-system': base}):
        raise ValueError("active service drift")
    nodes = json.loads(k('get', 'nodes', '-o', 'json'))['items']
    ready = {n['metadata']['name'] for n in nodes if healthy(n)}
    pods = json.loads(k('get', 'pods', '-o', 'json'))['items']
    # Include terminating and inactive pods. A new rollout may not fit yet.
    fleet = [p for p in pods if p['metadata'].get('namespace')==namespace and
             p['metadata'].get('labels',{}).get('sbi-system')==base]
    if len(fleet)>MAX_PODS:
        raise ValueError('overlapping system releases exceed budget')
    for pod in fleet:
        containers = pod['spec']['containers']
        c = containers[0]
        if (len(containers)!=1 or c.get('resources',{}).get('limits',{}).get('memory')!=str(MEMORY_MIB)+'Mi'
                or c.get('args',[])[-2:]!=['--max-parallelism',str(WORKERS)]
                or c.get('readinessProbe',{}).get('httpGet',{}).get('path')!='/ready'
                or c.get('livenessProbe',{}).get('httpGet',{}).get('path')!='/health'):
            raise ValueError('system resource or probe drift')
    secrets = set()
    def count(labels=None, names=None):
        def matches(p):
            m = p['metadata']
            if m.get('namespace') != namespace:
                return False
            if names is not None:
                return m['name'] in names and m.get('annotations',{}).get(OWNER) == operation
            return all(m.get('labels',{}).get(key) == value for key,value in labels.items())
        active = [p for p in pods if matches(p) and healthy(p) and p['spec'].get('nodeName') in ready]
        if labels:
            for p in active:
                secrets.update(bindings(p, ('CLOCK',) if 'sbi-clock' in labels else REQUIRED, base))
        return len({p['spec']['nodeName'] for p in active})
    report = dict(edge=count(service['spec']['selector']), clock=count({'sbi-clock':base}),
                  gateway=count(names={project+'-gateway-a',project+'-gateway-b'}))
    if min(report.values()) < 2:
        raise ValueError("insufficient ready nodes "+str(report))
    if len(secrets) != 1:
        raise ValueError('clock and release secret drift')
    def placement(role):
        return {p['spec']['nodeName'] for p in pods if healthy(p) and p['metadata'].get('namespace')==namespace
                and p['spec'].get('nodeName') in ready and role(p['metadata'])}
    edge_nodes = placement(lambda m: m.get('labels',{}).get('sbi-system')==base and
                           m['labels'].get('sbi-release')==rev)
    gateways = placement(lambda m: m['name'] in (project+'-gateway-a',project+'-gateway-b') and
                         m.get('annotations',{}).get(OWNER)==operation)
    if not gateways.issubset(edge_nodes):
        raise ValueError('gateway without local edge')
    return dict(active=rev, readyNodes=report, integrationsBound=True,
                budget=dict(pods=len(fleet),memoryMiB=len(fleet)*MEMORY_MIB,
                            peakConnections=len(fleet)*WORKERS*MAX_POOL*2))


def healthy(resource):
    return not resource['metadata'].get('deletionTimestamp') and any(
        c['type']=='Ready' and c['status']=='True' for c in resource.get('status',{}).get('conditions',[]))
