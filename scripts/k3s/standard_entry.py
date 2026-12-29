"""Three-node private TLS passthrough. The caller locks and verifies the project journal and voters."""
from datetime import datetime, timezone
import hashlib
import ipaddress
import json
import re

OWNER = 'supabase-manager.io/elastic-install'
ENTRY = 'supabase-manager.io/entry'
SLOT = ENTRY+'-slot'
HASH = ENTRY+'-revision'
NLB = ENTRY+'-nlb'
TLS_PORT, HEALTH_PORT = 19443, 19404


def require(ok):
    if not ok:
        raise ValueError('Unverified Elastic HA ingress binding')


def dns(value):
    return isinstance(value, str) and len(value)<=253 and all(
        re.fullmatch(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?', part) for part in value.split('.'))


def config(host, addresses, preferred=None, port=443):
    require(port in (443,18443))
    require(dns(host) and len(addresses)==2 and (not preferred or dns(preferred)))
    servers = ''
    for label, ip in zip('ab', addresses):
        require(str(ipaddress.IPv4Address(ip))==ip and ip.startswith(('10.', '172.', '192.168.'))
                and ipaddress.ip_address(ip).is_private)
        servers += f'  server {label} {ip}:{port} check check-ssl verify none check-sni {host}\n'
    # Data stays TLS-encrypted through both proxy hops; only synthetic health
    # checks terminate TLS here. Client certificate verification is unchanged.
    via = '  use_backend preferred if { nbsrv(preferred) gt 0 }\n' if preferred else ''
    probe = ('  http-request return status 200 content-type text/plain string preferred '
             'if { path /preferred } { nbsrv(preferred) gt 0 }\n') if preferred else ''
    return f"""global
  maxconn 2048
  nbthread 1
defaults
  mode tcp
  retries 0
  timeout connect 2s
  timeout check 2s
  timeout client 1h
  timeout server 1h
  default-server inter 2s fall 2 rise 2
frontend private_tls
  bind :8443
{via}  default_backend gateways
backend gateways
  balance leastconn
  option httpchk
  http-check send meth GET uri /rest/v1/ ver HTTP/1.1 hdr Host {host}
  http-check expect status 401
{servers}frontend health
  bind :8404
  mode http
{probe}  http-request return status 200 content-type text/plain string paired if {{ path /paired }} {{ nbsrv(gateways) eq 2 }}
  http-request return status 200 if {{ path /ready }} {{ nbsrv(gateways) gt 0 }}
  http-request return status 503
""" + (f"""backend preferred
  option httpchk GET /ready
  http-check expect status 200
  server witness "${{{preferred.upper().replace("-", "_")}_SERVICE_HOST}}:8443" check port 8404
""" if preferred else '')


def binding(record):
    name, ns, op = record['name']+'-entry', record['namespace'], record['operation']
    require(len(name)<=61 and dns(name) and '.' not in name and dns(ns) and '.' not in ns
            and re.fullmatch('[a-f0-9]{32}', op))
    return name, ns, op


def render(record, image, api_host, port=443, *, nlb=False):
    name, ns, op = binding(record)
    evolution = record['evolution']
    layout = evolution['ha']['identity']
    require(evolution['phase']=='complete' and layout['starterRole']=='mixed'
            and len(layout['replicas'])==1 and layout.get('witness'))
    nodes = [layout['db'], layout['replicas'][0], layout['witness']]
    require(all(len({node[k] for node in nodes})==3 and all(node[k] for node in nodes)
                for k in ('ip','uid','name')) and all(dns(n['name']) for n in nodes))
    require(re.fullmatch(r'[a-z0-9./:_-]+(?:@sha256:[a-f0-9]{64})?', image) and
            (re.search(r'@sha256:[a-f0-9]{64}$', image) or image in ('haproxy:3.0','docker.io/library/haproxy:3.0')))
    base = {ENTRY: op}
    objects = []

    def add(kind, suffix, labels, **fields):
        meta = dict(name=name+suffix, namespace=ns, labels=labels, annotations={OWNER:op})
        obj = dict(apiVersion='apps/v1' if kind=='Deployment' else 'v1',kind=kind,metadata=meta,**fields)
        meta['annotations'][HASH] = hashlib.sha256(json.dumps(obj,sort_keys=True).encode()).hexdigest()
        objects.append(obj)
    if nlb:
        require(port==18443)
        for slot in 'ab':
            add('Service','-'+slot,base,spec=dict(type='ClusterIP',selector={**base,SLOT:slot},
                ports=[dict(name='health',port=8404,targetPort=8404)]))
    else:
        add('Service', '-c', base, spec=dict(type='ClusterIP', selector={**base,SLOT:'c'},ports=[
            dict(name='tls',port=8443,targetPort=8443), dict(name='health',port=8404,targetPort=8404)]))
    for slot, node in zip('ab' if nlb else 'abc', nodes):
        labels = {**base,SLOT:slot}
        cfg = config(api_host, [nodes[0]['ip'], nodes[1]['ip']],
                     None if nlb or slot=='c' else name+'-c',port)
        suffix = '-'+slot
        add('ConfigMap',suffix,labels,data={'haproxy.cfg':cfg})
        container = dict(name='entry',image=image,imagePullPolicy='IfNotPresent',
            command=['haproxy','-W','-db','-f','/config/haproxy.cfg'],
            securityContext=dict(allowPrivilegeEscalation=False,readOnlyRootFilesystem=True,
                                 capabilities=dict(drop=['ALL'])),
            readinessProbe=dict(httpGet=dict(path='/ready', port=8404),periodSeconds=2,
                                failureThreshold=2,timeoutSeconds=1,initialDelaySeconds=8),
            resources=dict(requests=dict(cpu='25m',memory='24Mi'),limits=dict(memory='96Mi')),
            volumeMounts=[dict(name='cfg',mountPath='/config',readOnly=True)])
        if nlb:
            container['ports'] = [dict(containerPort=p,hostIP=node['ip'],hostPort=h)
                                  for p,h in ((8443,TLS_PORT),(8404,HEALTH_PORT))]
        pod = dict(nodeName=node['name'],enableServiceLinks=True,automountServiceAccountToken=False,
                   securityContext=dict(runAsNonRoot=True,runAsUser=99,seccompProfile=dict(type='RuntimeDefault')),
                   containers=[container], volumes=[dict(name='cfg',configMap=dict(name=name+suffix))])
        if slot=='c':
            pod['tolerations']=[dict(key='supabase-manager.io/starter-role',operator='Equal',
                                    value='witness',effect='NoSchedule')]
        add('Deployment',suffix,labels,spec=dict(replicas=1,selector=dict(matchLabels=labels),
            template=dict(metadata=dict(labels=labels,annotations={OWNER:op,HASH:objects[-1]['metadata']['annotations'][HASH]}),
                          spec=pod)))
    add('Service','',{**base,NLB:'true'} if nlb else base,spec=dict(type='ClusterIP',selector=base,ports=[
        dict(name='tls',port=443,targetPort=8443)]))
    return objects


def fetch(call, ref, ns, op):
    raw = call('get', ref, '--ignore-not-found', '-o', 'json')
    if not raw:
        return None
    obj = json.loads(raw)
    m = obj['metadata']
    require(m['namespace']==ns and m['name']==ref.split('/')[1] and
            m.get('annotations',{}).get(OWNER)==op and m.get('labels',{}).get(ENTRY)==op
            and not m.get('deletionTimestamp'))
    return obj


def _matches(actual, desired):
    # API defaulting adds fields such as DNS policy, targetPort protocol,
    # terminationMessagePath and resource limits. Check every declared field.
    if isinstance(desired, dict):
        return isinstance(actual, dict) and all(k in actual and _matches(actual[k],v)
                                                for k,v in desired.items())
    if isinstance(desired, list):
        return (isinstance(actual,list) and len(actual)==len(desired)
                and all(_matches(a,b) for a,b in zip(actual,desired)))
    return actual == desired


RESTART = ENTRY+'-retry'


def _stalled(obj):
    if obj.get('status',{}).get('readyReplicas'):
        return False
    created = obj['metadata'].get('creationTimestamp')
    stamp = obj['spec']['template']['metadata']['annotations'].get(RESTART,created)
    if not stamp:
        return False
    return (datetime.now(timezone.utc)-datetime.fromisoformat(stamp.replace('Z','+00:00'))).total_seconds()>=120


def verify_object(old,obj):
    require(old['metadata']['annotations'].get(HASH)==obj['metadata']['annotations'][HASH])
    require(_matches(old,obj))
    if obj['kind']=='ConfigMap':
        require(old['data']==obj['data'])
    elif obj['kind']=='Service':
        require(old['spec']['selector']==obj['spec']['selector'] and old['spec']['type']=='ClusterIP'
                and not old['spec'].get('externalIPs'))
    else:
        spec = old['spec']['template']['spec']
        require(not any(spec.get(k) for k in ('initContainers','hostNetwork','hostPID','hostIPC'))
                and not any(spec['containers'][0].get(k) for k in ('args','env','envFrom','lifecycle'))
                and not spec['containers'][0]['securityContext'].get('privileged'))


def deploy(call, record, *, image, api_host, preview=False, port=443, nlb=False):
    name, ns, op = binding(record)
    todo, restart = [], []
    if nlb:
        for kind in ('service','deployment','configmap'):
            require(not fetch(call,kind+'/'+name+'-c',ns,op))
    for obj in render(record, image, api_host, port,nlb=nlb):
        ref = obj['kind'].lower()+'/'+obj['metadata']['name']
        old = fetch(call, ref, ns, op)
        if old:
            verify_object(old,obj)
            if obj['kind']=='Deployment':
                if _stalled(old):
                    restart.append((ref,old['metadata']['resourceVersion']))
        else:
            todo.append(obj)
    if not preview:
        for item in todo:
            call('create','-f','-',body=json.dumps(item).encode())
        for ref,rv in restart:
            patch = dict(metadata=dict(resourceVersion=rv),
                         spec=dict(template=dict(metadata=dict(annotations={
                             RESTART: datetime.now(timezone.utc).isoformat()}))))
            call('patch',ref,'--type=merge','-p',json.dumps(patch))
    return dict(service=name, changed=bool(todo or restart))


def status(call, record):
    name, ns, op = binding(record)
    svc = fetch(call, 'service/'+name, ns, op)
    result = dict(phase='absent', service=name, address='', primary=False, backups=0)
    if not svc:
        return result
    require(svc['spec']['selector']=={ENTRY:op} and svc['spec']['type']=='ClusterIP')
    result.update(phase='starting', address=svc['spec']['clusterIP'])
    if svc['metadata']['labels'].get(NLB)=='true':
        layout = record['evolution']['ha']['identity']
        ready=0
        for slot,node in zip('ab',(layout['db'],layout['replicas'][0])):
            ref=name+'-'+slot
            obj=fetch(call,'deployment/'+ref,ns,op)
            health=fetch(call,'service/'+ref,ns,op)
            if not obj or not health or _stalled(obj):
                result['phase']='degraded'
                continue
            if obj.get('status',{}).get('readyReplicas')!=1:
                continue
            if obj.get('status',{}).get('observedGeneration')!=obj['metadata']['generation']:
                result['phase']='degraded'
                continue
            ready+=1
            pod=obj['spec']['template']['spec']
            require(pod['nodeName']==node['name'] and health['spec']['selector']=={ENTRY:op,SLOT:slot}
                    and _matches(pod['containers'][0]['ports'],[dict(containerPort=p,hostIP=node['ip'],hostPort=h)
                        for p,h in ((8443,TLS_PORT),(8404,HEALTH_PORT))]))
            try:
                if call('get',f'--raw=/api/v1/namespaces/{ns}/services/http:{ref}:health/proxy/paired').strip()==b'paired':
                    result['backups']+=1
            except RuntimeError:
                pass
        if result['backups']==2:
            result['phase']='ready'
        elif ready==2:
            result['phase']='degraded'
        result['nlb']=True
        return result
    for slot in 'abc':
        obj = fetch(call,'deployment/'+name+'-'+slot,ns,op)
        if not obj or _stalled(obj):
            result['phase']='degraded'
        if obj and obj.get('status',{}).get('readyReplicas',0):
            if slot=='c':
                result['primary']=True
            else:
                result['backups']+=1
    if result['primary'] and result['backups']==2:
        result['phase']='degraded'
        try:
            if call('get',f'--raw=/api/v1/namespaces/{ns}/services/http:{name}-c:health/proxy/paired').strip()==b'paired':
                result['phase']='ready'
        except (ValueError, RuntimeError):
            pass
    return result


def managed(call, record):
    # Never replace a pre-existing external TLS gateway during a retry.
    name, ns, op = binding(record)
    cfg = fetch(call, 'configmap/'+name+'-a', ns, op)
    if not cfg:
        return True
    return ':18443 check check-ssl' in cfg['data']['haproxy.cfg']
