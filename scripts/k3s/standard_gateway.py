"""Project-scoped private HTTPS gateways for the mixed-node pair."""
import base64
import hashlib
import ipaddress
import json
from pathlib import Path
import re
import subprocess

from standard_entry import OWNER, dns, require, _matches
import v3_auth_gateway as auth

TLS_ROOT = Path('/etc/sbi/manager/tls')
PORT = 18443
ROUTES = dict(rest=3000, functions=9000, auth=9999, storage=5000, realtime=4000)
REV = 'supabase-manager.io/gateway-revision'
LABEL = 'supabase-manager.io/https-gateway'


def certificate(host, op):
    require(dns(host) and re.fullmatch('[a-f0-9]{32}', op))
    root = TLS_ROOT / op
    if not root.exists():
        root = Path('/etc/letsencrypt/live') / host
    return read_certificate(root)


def read_certificate(root):
    chain, private = [root / name for name in ('fullchain.pem', 'privkey.pem')]
    for file in (chain, private):
        require(file.is_file() and file.stat().st_uid == 0 and not file.stat().st_mode & 0o022)
    require(not private.stat().st_mode & 0o077)
    return chain.read_bytes(), private.read_bytes()


def verify_tls(host, chain, key):
    def openssl(data, *args):
        result = subprocess.run(['openssl', *args], input=data, stdout=subprocess.PIPE,
                                stderr=subprocess.DEVNULL, timeout=8)
        require(result.returncode == 0)
        return result.stdout
    require(dns(host) and 0 < len(chain) < 131072 and 0 < len(key) < 32768)
    openssl(chain, 'x509', '-noout', '-checkend', '60')
    require(b'does match certificate' in openssl(chain, 'x509', '-noout', '-checkhost', host))
    require(openssl(chain, 'x509', '-noout', '-pubkey') ==
            openssl(key, 'pkey', '-passin', 'pass:', '-pubout'))


def owned(call, record, kind, name, optional=False):
    raw = call('get', kind+'/'+name, '--ignore-not-found', '-o', 'json')
    if not raw and optional:
        return None
    obj = json.loads(raw)
    meta = obj['metadata']
    require(meta['name']==name and meta['namespace']==record['namespace'] and
            meta['annotations'][OWNER]==record['operation'] and not meta.get('deletionTimestamp'))
    return obj


def legacy_keys(call, record):
    obj = owned(call, record, 'secret', record['name']+'-storage-keys')
    require(obj.get('immutable') is True)
    keys = [base64.b64decode(obj['data'][k], validate=True).decode() for k in ('anon','service')]
    require(keys[0]!=keys[1] and all(re.fullmatch(r'[\w-]+\.[\w-]+\.[\w-]{43}', k, re.ASCII) for k in keys))
    return keys


def upstreams(call, record):
    addresses = {}
    for role, port in ROUTES.items():
        spec = owned(call, record, 'service', record['name']+'-'+role)['spec']
        require(spec['type']=='ClusterIP' and any(p['port']==port for p in spec['ports']))
        addresses[role] = str(ipaddress.IPv4Address(spec['clusterIP']))+':'+str(port)
    system = owned(call, record, 'service', record['name']+'-sys-bgsgs', True)
    if system:
        spec = system['spec']
        require(spec['type']=='ClusterIP' and spec['ports'][0]['port']==9000
                and spec['selector'].get('sbi-system')==record['name']+'-sys-bgsgs')
        addresses['system-bgsgs'] = str(ipaddress.IPv4Address(spec['clusterIP']))+':9000'
    return addresses


def configuration(host, slot, keys, addresses, cache=None, *, tus=True, dedicated=False):
    require(dns(host) and slot in ('a','b'))
    text = f'''worker_processes 1;
pid /tmp/nginx.pid;
error_log /dev/stderr crit;
events {{ worker_connections 2048; }}
http {{
 access_log off;
 server_tokens off;
 client_body_temp_path /tmp/body;
 proxy_temp_path /tmp/proxy;
 fastcgi_temp_path /tmp/fastcgi;
 uwsgi_temp_path /tmp/uwsgi;
 scgi_temp_path /tmp/scgi;
 map $http_upgrade $connection_upgrade {{ default upgrade; "" close; }}
 upstream sbi_rest {{
  server {addresses['rest']};
  keepalive 24;
  keepalive_requests 64;
  keepalive_time 10s;
  keepalive_timeout 2s;
 }}
 server {{
 listen 8443 ssl;
 server_name {host};
 ssl_certificate /cfg/tls.crt;
 ssl_certificate_key /cfg/tls.key;
 ssl_protocols TLSv1.2 TLSv1.3;
 client_max_body_size 50m;
 add_header X-Gate {slot} always;
 if ($host != "{host}") {{ return 421; }}
 set $sbi_key $http_apikey;
 if ($sbi_key = "") {{ set $sbi_key $arg_apikey; }}
 set $sbi_valid 0;
''' + auth.MARK
    for key in keys:
        text += ' if ($sbi_key = "'+key+'") { set $sbi_valid 1; }\n'
    text += ' include /cfg/opaque.conf;\n'
    if cache:
        import standard_cache
        text += standard_cache.route(cache['table'],keys[0],addresses['rest'])
    # Browser redirects cannot carry the SDK apikey header. GoTrue still
    # validates the verification token or OAuth state on these exact routes.
    for endpoint in ('verify','callback','authorize'):
        text += f''' location = /auth/v1/{endpoint} {{
  proxy_next_upstream off;
  proxy_set_header Host $host;
  proxy_set_header X-Forwarded-Proto https;
  proxy_set_header X-Forwarded-For $remote_addr;
  proxy_pass http://{addresses["auth"]}/{endpoint};
 }}
'''
    text += ''' location ~* ^/realtime/v1/api/(openapi|tenants) { return 403; }
'''
    for role, addr in addresses.items():
        if role == 'system-bgsgs':
            # Never send system traffic to an ordinary function, even on upstream failure.
            ip, port = addr.split(':')
            require(str(ipaddress.IPv4Address(ip))==ip and port=='9000')
            text += f""" location = /functions/v1/bgsgs {{ return 404; }}
 location = /functions/v1/bgsgs/v1/internal/poll {{ return 404; }}
 location = /functions/v1/bgsgs/v1/internal/reset {{ return 404; }}
 location = /functions/v1/bgsgs/v1/internal/match {{ return 404; }}
 location ^~ /functions/v1/bgsgs/ {{
  proxy_connect_timeout 1s;
  proxy_set_header X-BGSGS-Clock "";
  proxy_set_header X-BGSGS-Agent $http_x_bgsgs_agent;
  proxy_set_header X-BGSGS-Token $http_x_bgsgs_token;
  proxy_set_header X-Forwarded-Proto https;
  proxy_set_header X-Forwarded-Host $host;
  client_max_body_size 6m;
  if ($request_method = OPTIONS) {{
   add_header Access-Control-Allow-Origin "*" always;
   add_header Access-Control-Allow-Methods "POST, OPTIONS" always;
   add_header Access-Control-Allow-Headers "authorization, apikey, content-type, x-bgsgs-token, x-bgsgs-agent, x-client-info" always;
   return 204;
  }}
  if ($sbi_valid = 0) {{ return 401; }}
  if ($request_method != POST) {{ return 405; }}
  proxy_next_upstream off;
  proxy_set_header Host $host;
  proxy_set_header Authorization $sbi_auth;
  proxy_set_header apikey $sbi_forward_key;
  proxy_set_header X-Forwarded-For $remote_addr;
  proxy_pass http://{addr}/bgsgs/;
 }}
"""
            continue
        upstream_host = 'realtime-dev.supabase-realtime:4000' if role=='realtime' else '$host'
        # Reuse only plain REST sockets. Bound their lifetime so K3s can
        # distribute new connections after scaling. Never replay a failed RPC.
        if role == 'rest':
            addr = 'sbi_rest'
        # Pin resumable upload locations to the validated public origin.
        # Some Storage versions ignore the prefix and return /upload/...
        # directly. Never trust a prefix supplied by an API client.
        storage = ''
        if role == 'storage' and tus:
            storage = '''proxy_set_header X-Forwarded-Prefix /storage/v1;
  proxy_redirect ~^https?://[^/]+(?:/storage/v1)?(/upload/resumable/(?:sign/)?[A-Za-z0-9_-]+)$ https://$host/storage/v1$1;
  '''
        connection = '""' if role == 'rest' else '$connection_upgrade'
        upgrade = '""' if role == 'rest' else '$http_upgrade'
        # Preserve the HTTP /api prefix. Phoenix WebSocket uses /socket.
        rewrite = ('rewrite ^/realtime/v1/(?!api/)(.*)$ /socket/$1 break;' if role=='realtime' else '')
        timeouts = ("proxy_connect_timeout 75s; proxy_send_timeout 75s; proxy_read_timeout 75s;"
                    if dedicated and role=="functions" else "proxy_read_timeout 3600s;")
        text += f''' location /{role}/v1/ {{
  if ($sbi_valid = 0) {{ return 401; }}
  proxy_next_upstream off;
  {rewrite}
  proxy_http_version 1.1;
  proxy_set_header Host {upstream_host};
  proxy_set_header X-Forwarded-Proto https;
  proxy_set_header X-Forwarded-For $remote_addr;
  {storage}proxy_set_header Connection {connection};
  proxy_set_header Upgrade {upgrade};
  proxy_set_header Authorization $sbi_auth;
  proxy_set_header apikey $sbi_forward_key;
  proxy_hide_header X-Gate;
  {timeouts}
  proxy_pass http://{addr}/;
 }}
'''
    return (text+' location / { return 404; }\n }\n}\n').encode()


def pod_spec(node, name):
    addr = ipaddress.IPv4Address(node['ip'])
    require(addr.is_private and not addr.is_loopback and not addr.is_link_local and
            not addr.is_unspecified and dns(node['name']))
    container = dict(name='gateway', image='nginx:alpine', imagePullPolicy='IfNotPresent',
        command=['nginx','-c','/cfg/nginx.conf','-g','daemon off;'],
        securityContext=dict(readOnlyRootFilesystem=True,allowPrivilegeEscalation=False,
                             capabilities=dict(drop=['ALL'])),
        ports=[dict(containerPort=8443,hostIP=str(addr),hostPort=PORT)],
        readinessProbe=dict(tcpSocket=dict(port=8443),periodSeconds=2,failureThreshold=2),
        resources=dict(requests=dict(cpu='20m',memory='16Mi'),limits=dict(memory='96Mi')),
        volumeMounts=[dict(name='config',mountPath='/cfg',readOnly=True),dict(name='tmp',mountPath='/tmp')])
    return dict(nodeName=node['name'], automountServiceAccountToken=False, enableServiceLinks=False,
        securityContext=dict(runAsNonRoot=True,runAsUser=101,fsGroup=101,seccompProfile=dict(type='RuntimeDefault')),
        containers=[container],terminationGracePeriodSeconds=5,
        volumes=[dict(name='config',secret=dict(secretName=name,defaultMode=0o440)),
                 dict(name='tmp',emptyDir=dict(sizeLimit='64Mi'))])


def plan(call, record, slot, node, values, sidecar=None, *, observed):
    name = record['name']+'-gateway-'+slot
    labels = {LABEL:record['operation']+'-'+slot}
    meta = dict(name=name,namespace=record['namespace'],annotations={OWNER:record['operation']},labels=labels)
    data = {k:base64.b64encode(v).decode() for k,v in values.items()}
    revision = hashlib.sha256(json.dumps(data,sort_keys=True).encode()).hexdigest()
    secret = dict(apiVersion='v1',kind='Secret',metadata=meta.copy(),data=data)
    template = dict(metadata=dict(labels=labels,annotations={REV:revision}),spec=pod_spec(node,name))
    if sidecar:
        template['spec']['containers'].append(sidecar)
    deployment = dict(apiVersion='apps/v1',kind='Deployment',metadata=meta,spec=dict(
        replicas=1,selector=dict(matchLabels=labels),strategy=dict(type='Recreate'),template=template))
    changes = []
    for item in (secret, deployment):
        old = observed if item is secret else owned(call, record, 'deployment', name, True)
        if not old:
            changes.append(('create',item))
            continue
        require(old['metadata']['labels']==labels and old['metadata']['uid']
                and old['metadata']['resourceVersion'] and not old['metadata'].get('ownerReferences'))
        if item is secret:
            require(old.get('type','Opaque')=='Opaque' and not old.get('immutable')
                    and old['data'].keys()==data.keys())
            if old['data']==data:
                continue
        else:
            previous = old['spec']['template']['metadata']['annotations'][REV]
            require(observed and previous==hashlib.sha256(
                json.dumps(observed['data'],sort_keys=True).encode()).hexdigest())
            template['metadata']['annotations'][REV] = previous
            spec = old['spec']['template']['spec']
            c,*others = spec['containers']
            # Permit transitions only between our single gateway and the
            # gateway with its one local cache. Never adopt foreign sidecars.
            require(len(others)<=1 and all(x.get('name')=='read-cache' and
                x.get('image')=='docker.io/sbi/standard-cache:v1' and
                not any(x.get(k) for k in ('volumeMounts','lifecycle','envFrom','args'))
                and not x.get('securityContext',{}).get('privileged') for x in others))
            desired = template['spec']['containers']
            template['spec']['containers'] = [desired[0],*others]
            require(_matches(old, deployment) and not old['spec'].get('paused')
                    and not any(spec.get(k) for k in ('initContainers','hostNetwork','hostPID','hostIPC'))
                    and not any(c.get(k) for k in ('args','env','envFrom','lifecycle'))
                    and not c['securityContext'].get('privileged'))
            template['spec']['containers'] = desired
            if previous==revision and _matches(spec['containers'],desired):
                continue
            template['metadata']['annotations'][REV] = revision
        item['metadata']['resourceVersion'] = old['metadata']['resourceVersion']
        item['metadata']['uid'] = old['metadata']['uid']
        changes.append(('replace',item))
    return name,changes


def apply(call, plans, preview):
    changed = any(changes for _,changes in plans)
    if not preview:
        for name, changes in plans:
            for action, item in changes:
                call(action,'-f','-',body=json.dumps(item).encode())
            if changes or changed:
                call('rollout','status','deployment/'+name,'--timeout=50s',timeout=55)
    return dict(changed=changed,port=PORT)


def managed_variant(current,host,slot,keys,addresses):
    # Reconstruct the previous cache route and optional system function.
    # Only byte-identical Installer output may be rolled forward.
    found=re.findall(rb'if \(\$request_uri != "/rest/v1/([a-z][a-z0-9_]{0,62})"\)',current)
    require(len(found)<=1)
    cache=dict(table=found[0].decode()) if found else None
    options=[addresses]
    if "system-bgsgs" in addresses:
        options.append({k:v for k,v in addresses.items() if k!="system-bgsgs"})
    for endpoints in options:
        for tus in (False,True):
            if current==configuration(host,slot,keys,endpoints,cache,tus=tus):
                return tus
    raise ValueError("Unrecognized managed gateway configuration")


def sources(call, record, api_host, cache, *, inputs=None):
    """Resolve the managed ingress once for both initial install and release."""
    layout = record['evolution']['ha']['identity']
    require(record['evolution']['phase']=='complete' and layout['starterRole']=='mixed'
            and len(layout['replicas'])==1 and layout['witness'])
    if inputs is not None:
        chain,key,rules=inputs
    else:
        chain,key=certificate(api_host,record['operation'])
        path = auth.include_path(record)
        rules = auth.rules(None)
        if path.exists():
            auth.check(path)
            rules = path.read_bytes()
    verify_tls(api_host,chain,key)
    keys = legacy_keys(call,record)
    addresses = upstreams(call,record)
    sidecar=None
    if cache:
        import standard_cache
        sidecar=standard_cache.sidecar(record,cache,addresses['rest'])
    # An Installer-only update must not silently roll existing Nginx Secrets.
    # Select legacy rendering only for a byte-for-byte known previous config.
    variants, observed = set(), {}
    for slot in ('a','b'):
        old = owned(call, record, 'secret', record['name']+'-gateway-'+slot, True)
        observed[slot] = old
        if old:
            current = base64.b64decode(old['data']['nginx.conf'],validate=True)
            if inputs is not None:
                require(current==configuration(api_host,slot,keys,addresses,dedicated=True))
                variants.add(True)
            else:
                variants.add(managed_variant(current,api_host,slot,keys,addresses))
    require(len(variants)<=1)
    tus = next(iter(variants),True)
    values = {slot:{'tls.crt':chain,'tls.key':key,'opaque.conf':rules,
                    'nginx.conf':configuration(api_host,slot,keys,addresses,cache,tus=tus,dedicated=inputs is not None)}
              for slot in observed}
    return dict(keys=keys,addresses=addresses,sidecar=sidecar,observed=observed,values=values)


def deploy(call, record, *, api_host, preview=False, cache=None, inputs=None):
    layout = record['evolution']['ha']['identity']
    source = sources(call,record,api_host,cache,inputs=inputs)
    plans = []
    for slot,node in [('b',layout['replicas'][0]),('a',layout['db'])]:
        plans.append(plan(call,record,slot,node,source['values'][slot],source['sidecar'],
                          observed=source['observed'][slot]))
    if inputs is not None:
        require(all(action=="create" for _,changes in plans for action,_ in changes))
    return apply(call,plans,preview)
