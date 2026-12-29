"""Operator-only BGSGS releases, independent of project_worker and ordinary function APIs."""
import argparse
import base64
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys

import workloads
import v3_dispatcher
from standard_entry import OWNER

CHUNK = 512 * 1024
MAX = 8 * 1024 * 1024
REQUIRED = {'SUPABASE_URL', 'SUPABASE_ANON_KEY', 'SUPABASE_SERVICE_ROLE_KEY',
            'BGSGS_DATABASE_URL', 'HA_EDGE_JWT_SECRET'}
OPTIONAL = set(('BGSGS_CLOCK_TOKEN BGSGS_STORAGE_URL BGSGS_MAX_INFLIGHT BGSGS_DB_POOL BGSGS_MAIL_URL '
                'BGSGS_MAIL_SECRET BGSGS_ALERT_URL BGSGS_ALERT_TOKEN BGSGS_WEBHOOKS '
                'BGSGS_REALTIME_JWT_SECRET BGSGS_TURN_SECRET BGSGS_TURN_URLS '
                'BGSGS_RELAY_LEASE_SECONDS BGSGS_AUTHORITY_SECRET BGSGS_BILLING_ORIGIN '
                'STRIPE_SECRET_KEY STRIPE_WEBHOOK_SECRET STRIPE_PRO_PRICE_ID STRIPE_STUDIO_PRICE_ID '
                'HA_EDGE_EC_PUBLIC HA_EDGE_EC_PREVIOUS').split())
REV = 'supabase-manager.io/system-revision'
VERSION = 'supabase-manager.io/system-version'


def check(ok, message='invalid system release'):
    if not ok:
        raise ValueError(message)


def digest(data):
    return hashlib.sha256(data).hexdigest()


def verify(directory, public, operation):
    root = Path(directory)
    check(not root.is_symlink() and {p.name for p in root.iterdir()} ==
          {'bgsgs.eszip', 'manifest.json', 'manifest.sig'})
    for p in root.iterdir():
        check(not p.is_symlink() and p.is_file() and 0 < p.stat().st_size <=
              (MAX if p.name == 'bgsgs.eszip' else 4096))
    raw = (root/'manifest.json').read_bytes()
    check(subprocess.run(['openssl', 'dgst', '-sha256', '-verify', str(public),
                          '-signature', str(root/'manifest.sig')], input=raw,
                         stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0,
          'untrusted signature')
    m = json.loads(raw)
    src = (root/'bgsgs.eszip').read_bytes()
    check(re.fullmatch('[a-z0-9][a-z0-9.-]{0,39}', m['version']) and
          m == dict(format=1, runtime=workloads.FUNCTIONS_IMAGE, operation=operation, name='bgsgs', version=m['version'],
                    bytes=len(src), sha256=digest(src)))
    return m, src


def dispatcher(keys, revision):
    # The verifier keys stay in main. Only explicitly approved keys cross the worker boundary.
    names = sorted(k for k in keys if not k.startswith('HA_EDGE_'))
    template = v3_dispatcher.with_public_key(workloads.DISPATCHER)
    check(template.count('envVars:[]') == 1 and template.count('return await worker.fetch(req)') == 1)
    # Run the actual worker on the kubelet startup request, including its Supabase stream tag.
    template = template.replace('Deno.serve(', 'const archive = await Deno.readFile("/home/deno/functions/bgsgs/bgsgs.eszip")\nDeno.serve(')
    template = template.replace('const name = path.split("/")[1]', 'const startup = path==="/startup" && req.method==="GET"; const ready = path==="/ready" && req.method==="GET"; const name = startup || ready ? "bgsgs" : path.split("/")[1]')
    template = template.replace('if(!await authorized(req))', '''
 const clock = path==="/bgsgs/v1/internal/poll"
 const key = Deno.env.get("BGSGS_CLOCK_TOKEN")
 if(clock && (req.method!=="POST" || !key || key.length<43 ||
    req.headers.get("x-bgsgs-clock")!==key)) return new Response(null,{status:403})
 if(!startup && !ready && !clock && !await authorized(req))''')
    template = template.replace('envVars:[]', 'maybeEszip:archive.slice(),maybeEntrypoint:"file:///src/index.ts",envVars:[]')
    return (template.replace('__NAMES__', '["bgsgs"]')
            .replace('envVars:[]', 'envVars:'+json.dumps(names)+'.map(k=>[k,Deno.env.get(k)])')
            .replace('return await worker.fetch(req)', '''
   const res = await worker.fetch(req)
   if(startup){await res.body?.cancel();return new Response(null,{status:res.status===404?204:503})}
   const headers = new Headers(res.headers)
   headers.set("X-SBI-Revision", "'''+revision+'''")
   return new Response(res.body,{status:res.status,headers})
'''))


# Per deployment, not ordinary tenant functions. Account for a draining pool too.
MEMORY_MIB = 512
WORKERS = 2
MAX_POOL = 2
MAX_PODS = 4


def budget(deployments, target, replicas, operation):
    count = replicas
    for item in deployments:
        meta = item['metadata']
        check(meta['annotations'][OWNER]==operation and not meta.get('deletionTimestamp'), 'foreign deployment')
        if meta['name'] != target:
            count += item['spec']['replicas']
    check(count <= MAX_PODS, 'retire inactive revision before staging')
    return dict(pods=count, memoryMiB=count*MEMORY_MIB, peakConnections=count*WORKERS*MAX_POOL*2)


def plan(namespace, project, manifest, src, secret, keys, replicas=2):
    check(REQUIRED <= set(keys) <= REQUIRED | OPTIONAL, 'unexpected or missing credential')
    base = project+'-sys-bgsgs'
    check(re.fullmatch('[a-z][a-z0-9-]{0,42}', project) and len(base)<=53)
    check(secret.startswith(base+'-key-') and re.fullmatch(workloads.LABEL, secret))
    operation = manifest['operation']
    rev = digest(json.dumps([manifest, secret, sorted(keys), workloads.FUNCTIONS_IMAGE,
                            dispatcher(keys, ''), MEMORY_MIB, WORKERS], sort_keys=True).encode())[:24]
    name = 'sys-bgsgs-'+rev
    labels = {'sbi-system':base, 'sbi-release':rev}
    annotations = {OWNER:operation, REV:rev, VERSION:manifest['version']}
    def meta(n):
        return dict(name=n, namespace=namespace, annotations=annotations.copy(), labels=labels.copy())
    maps = []
    parts = []
    for i in range(0, len(src), CHUNK):
        part = 'part-%03d'%(i//CHUNK)
        cm = name+'-'+part
        maps.append(dict(apiVersion='v1', kind='ConfigMap', immutable=True, metadata=meta(cm),
                         binaryData={part:base64.b64encode(src[i:i+CHUNK]).decode()}))
        parts.append({'configMap':{'name':cm}})
    main = dict(apiVersion='v1', kind='ConfigMap', immutable=True, metadata=meta(name),
                data={'main.index.ts':dispatcher(keys, rev)})
    maps.append(main)
    container, volume = workloads._functions(secret, main)
    container['env'] = workloads._env(HOME='/tmp', DENO_DIR='/tmp/deno') + [
        workloads._secret_env(secret, k, k) for k in sorted(keys)]
    container['volumeMounts'].append(dict(name='code', mountPath='/home/deno/functions/bgsgs', readOnly=True))
    svc, dep = workloads._pair(namespace, project, 'sys-bgsgs', replicas, (container, volume))
    svc['metadata'] = meta(base)
    svc['spec']['selector'] = labels
    svc['spec']['trafficDistribution'] = 'PreferSameNode'
    dep['metadata'] = meta(name)
    dep['spec']['selector'] = {'matchLabels':labels}
    template = dep['spec']['template']
    template['metadata']['labels'] = labels
    pod = template['spec']
    container['startupProbe']['httpGet']['path'] = '/startup'
    container['args'] += ['--max-parallelism', str(WORKERS)]
    container['resources']['limits'] = {'memory':str(MEMORY_MIB)+'Mi'}
    container['readinessProbe'] = dict(httpGet=dict(path='/ready', port=9000),
                                       periodSeconds=2,timeoutSeconds=1,failureThreshold=2,successThreshold=2)
    pod['topologySpreadConstraints'][0]['labelSelector']['matchLabels'] = labels
    pod['securityContext']['fsGroup'] = 10001
    pod['volumes'] += [dict(name='parts', projected={'sources':parts}),
                       dict(name='code', emptyDir={'sizeLimit':'10Mi'})]
    command = ('cat /parts/part-* > /code/bgsgs.eszip && echo "'+manifest['sha256']+
               '  /code/bgsgs.eszip" | sha256sum -c -')
    pod['initContainers'] = [dict(name='assemble', image='busybox:1.37.0', imagePullPolicy='Never',
        command=['sh','-ec',command], securityContext=container['securityContext'],
        volumeMounts=[dict(name='parts',mountPath='/parts',readOnly=True),dict(name='code',mountPath='/code')])]
    return maps, dep, svc


def release(k, project, namespace, operation, manifest, src, secret, expected, activate, rollback=False, retire=False, prune=False):
    """Caller supplies a trusted admin kubectl transport, never an end-user token."""
    check(re.fullmatch('[a-f0-9]{32}', operation) and manifest['operation']==operation)
    check(re.fullmatch(workloads.LABEL, namespace) and re.fullmatch(workloads.LABEL, project))
    check(re.fullmatch(workloads.LABEL, secret) and secret.startswith(project+'-sys-bgsgs-key-'))
    # Atomic create serializes the budget decision, scale and selector CAS.
    # A killed operator leaves a fail-closed lock for manual reconciliation.
    lock = project+'-sys-bgsgs-release-lock'
    k('create','-f','-',body=dict(apiVersion='v1',kind='ConfigMap',immutable=True,
        metadata=dict(name=lock,namespace=namespace,annotations={OWNER:operation})))
    try:
        return _locked(k,project,namespace,operation,manifest,src,secret,expected,activate,rollback,retire,prune)
    finally:
        k('delete','configmap/'+lock)


def _locked(k,project,namespace,operation,manifest,src,secret,expected,activate,rollback,retire,prune):
    def get(kind, name, optional=False):
        raw = k('get', kind+'/'+name, '--ignore-not-found', '-o', 'json')
        if not raw and optional:
            return None
        obj = json.loads(raw)
        meta = obj['metadata']
        check(meta['namespace']==namespace and meta['name']==name and
              meta['annotations'][OWNER]==operation and not meta.get('deletionTimestamp'), 'owner mismatch')
        return obj
    get('service', project+'-functions')
    credentials = get('secret', secret)
    check(credentials.get('immutable') and all(credentials['data'].values()), 'expected immutable credentials')
    if 'BGSGS_DB_POOL' in credentials['data']:
        check(base64.b64decode(credentials['data']['BGSGS_DB_POOL'],validate=True) in
              [str(i).encode() for i in range(1,MAX_POOL+1)], 'connection budget exceeded')
    maps, dep, svc = plan(namespace, project, manifest, src, secret, credentials['data'])
    rev = svc['metadata']['annotations'][REV]
    current = get('service', svc['metadata']['name'], True)
    old = current['metadata']['annotations'][REV] if current else 'none'
    check(old == expected, 'stale current revision')
    if rollback:
        check(activate and current and
              current['metadata']['annotations'].get('supabase-manager.io/previous-revision')==rev,
              'not the previous revision')
    # Keep ordinary function pods out of the system endpoint, including staged releases.
    base = svc['metadata']['name']
    target = dep['metadata']['name']
    if current:
        check(current['spec']['selector']=={'sbi-system':base,'sbi-release':old}, 'selector drift')
    def scale(existing, replicas):
        k('scale','deployment/'+target,'--resource-version='+existing['metadata']['resourceVersion'],
          '--replicas='+str(replicas))
    if retire or prune:
        check(not activate and not rollback and current and rev!=old, 'cannot retire active release')
        existing = get('deployment',target)
        check(existing['metadata']['annotations'][REV]==rev and
              existing['spec']['selector']==dep['spec']['selector'], 'deployment drift')
        live = get('deployment','sys-bgsgs-'+old)
        check(live.get('status',{}).get('availableReplicas',0)>=2, 'active release degraded')
        selector = 'sbi-system='+base+',sbi-release='+rev
        if prune:
            check(not existing['spec']['replicas'] and
                  current['metadata']['annotations'].get('supabase-manager.io/previous-revision')!=rev,
                  'only retired versions outside rollback window may be pruned')
            check(not k('get','pods','-l',selector,'-o','name'), 'waiting for pod drain')
            # Verify every remaining shard before removing any. Partial cleanup can be resumed.
            names = []
            for obj in maps:
                name = obj['metadata']['name']
                shard = get('configmap',name,True)
                if shard:
                    check(shard.get('immutable') and shard['metadata']['annotations'][REV]==rev and
                          all(shard.get(f)==obj.get(f) for f in ('data','binaryData')), 'artifact drift')
                    names.append('configmap/'+name)
            if names:
                k('delete',*names)
            k('delete','deployment/'+target,'--cascade=foreground','--timeout=90s')
            return dict(active=old,pruned=rev,removedMaps=len(names))
        if existing['spec']['replicas']:
            scale(existing,0)
        if k('get','pods','-l',selector,'-o','name'):
            k('wait','--for=delete','pod','-l',selector,'--timeout=100s')
        return dict(active=old,retired=rev)
    selector = 'sbi-system='+base
    deployments = json.loads(k('get','deployments','-l',selector,'-o','json'))['items']
    limits = budget(deployments,target,dep['spec']['replicas'],operation)
    pods = json.loads(k('get','pods','-l',selector,'-o','json'))['items']
    check(not any(p['metadata'].get('deletionTimestamp') for p in pods), 'waiting for pod drain')
    policy = dict(apiVersion='networking.k8s.io/v1',kind='NetworkPolicy',
        metadata=dict(name=base,namespace=namespace,annotations={OWNER:operation}),
        spec=dict(podSelector=dict(matchLabels={'sbi-system':base}),policyTypes=['Ingress'],
                  ingress=[{'from':[{'podSelector':{'matchExpressions':[{
                      'key':'supabase-manager.io/https-gateway','operator':'In',
                      'values':[operation+'-a',operation+'-b']}]}}],
                      'ports':[dict(protocol='TCP',port=9000)]}]))
    old_policy = get('networkpolicy',base,True)
    if old_policy:
        check(old_policy['spec']==policy['spec'], 'system network policy drift')
    else:
        k('create','-f','-',body=policy)
    def ensure(obj):
        name = obj['metadata']['name']
        existing = get(obj['kind'].lower(), name, True)
        if not existing:
            k('create','-f','-', body=obj)
        elif obj['kind']=='ConfigMap':
            check(existing.get('immutable') and all(existing.get(f)==obj.get(f)
                  for f in ('data','binaryData')), 'immutable artifact conflict')
        else:
            check(existing['metadata']['annotations'][REV]==rev and
                  existing['spec']['template']['metadata']['labels']==dep['spec']['selector']['matchLabels'])
            # Kubernetes defaults are normalized by the apiserver.
            clean = json.loads(k('create','--dry-run=server','-f','-','-o','json',body={
                **obj,'metadata':{**obj['metadata'],'name':name+'-check'}}))
            check(clean['spec']['template']==existing['spec']['template'] and
                  existing['spec']['replicas'] in (0,dep['spec']['replicas']), 'deployment drift')
            if not existing['spec']['replicas']:
                scale(existing,dep['spec']['replicas'])
    for obj in maps+[dep]:
        ensure(obj)
    k('rollout','status','deployment/'+dep['metadata']['name'],'--timeout=120s')
    if activate and current and current['spec'].get('trafficDistribution')!='PreferSameNode':
        k('patch','service/'+base,'--type=json','-p',json.dumps([
          dict(op='test',path='/metadata/resourceVersion',value=current['metadata']['resourceVersion']),
          dict(op='add',path='/spec/trafficDistribution',value='PreferSameNode')]))
        current = get('service',base)
        check(current['metadata']['annotations'][REV]==old,'revision changed')
    if activate and old != rev:
        if current:
            check(current['spec']['selector']==dict(current['metadata']['labels']) and
                  current['spec']['selector']['sbi-release']==old)
            patch = [dict(op='test',path='/metadata/resourceVersion',value=current['metadata']['resourceVersion']),
                     dict(op='replace',path='/spec/selector',value=svc['spec']['selector']),
                     dict(op='replace',path='/metadata/labels',value=svc['metadata']['labels']),
                     dict(op='replace',path='/metadata/annotations',value={
                         **current['metadata']['annotations'],**svc['metadata']['annotations'],
                         'supabase-manager.io/previous-revision':old})]
            k('patch','service/'+svc['metadata']['name'],'--type=json','-p',json.dumps(patch))
        else:
            k('create','-f','-',body=svc)
    return dict(revision=rev, budget=limits, version=manifest['version'], previous=old,
                active=rev if activate else old, chunks=len(maps)-1)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('action',choices=['stage','activate','rollback','retire','prune'])
    for key in ('namespace','project','operation','public-key','package','secret','expected','context'):
        p.add_argument('--'+key, required=True)
    args = p.parse_args()
    m, src = verify(args.package, args.public_key, args.operation)
    def k(*cmd, body=None):
        return subprocess.run(['kubectl','--context',args.context,'-n',args.namespace,*cmd],
            input=json.dumps(body).encode() if body else None, stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL, timeout=140, check=True).stdout
    print(json.dumps(release(k,args.project,args.namespace,args.operation,m,src,
                             args.secret,args.expected,args.action in ('activate','rollback'),args.action=='rollback',args.action=='retire',args.action=='prune')))


if __name__ == '__main__':
    try:
        main()
    except (ValueError, OSError, KeyError, subprocess.SubprocessError) as error:
        sys.exit('System release rejected: '+type(error).__name__)
