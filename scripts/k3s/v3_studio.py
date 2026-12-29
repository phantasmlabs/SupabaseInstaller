"""Optional private V3 Studio. Keep the existing Manager as the session authority."""
import argparse
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import subprocess

STUDIO = 'supabase/studio:2026.11.30-sha-2135b29'
META = 'supabase/postgres-meta:v0.100.1'
OWNER = 'supabase-manager.io/elastic-install'
LABEL = 'sbi-v3-studio'
NGINX = r'''server {
    listen 127.0.0.1:18092;
    server_name 127.0.0.1;
    access_log off;
    client_max_body_size 5g;
    if ($http_host != "127.0.0.1:18092") { return 403; }
    if ($http_sec_fetch_site = cross-site) { return 403; }
    if ($http_origin !~ "^$|^http://127\.0\.0\.1:18092$") { return 403; }
    location = /_manager_session {
        internal;
        proxy_pass http://127.0.0.1:18080/api/host/studio-session;
        proxy_method GET;
        proxy_pass_request_body off;
        proxy_set_header Content-Length "";
        proxy_set_header Host 127.0.0.1:18080;
        proxy_set_header Origin "";
        proxy_set_header Authorization "";
    }
    location / {
        auth_request /_manager_session;
        proxy_pass http://127.0.0.1:18093;
        proxy_set_header Host $http_host;
        proxy_set_header Cookie "";
        proxy_set_header Authorization "";
        proxy_set_header X-Forwarded-Host $http_host;
        proxy_set_header X-Forwarded-Proto http;
        proxy_hide_header Set-Cookie;
        proxy_http_version 1.1;
        proxy_buffering off;
        proxy_read_timeout 300s;
        add_header X-Frame-Options DENY always;
    }
}
'''


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def container(name, image, env, refs, memory, heap, probe):
    env = dict(env, NODE_OPTIONS='--max-old-space-size='+str(heap))
    variables = [dict(name=k, value=v) for k, v in env.items()]
    variables.extend(dict(name=k,valueFrom=dict(secretKeyRef=dict(name=s,key=f))) for k,(s,f) in refs.items())
    check = "fetch('http://127.0.0.1:"+probe+"').then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))"
    return dict(name=name, image=image, imagePullPolicy='IfNotPresent', env=variables,
                securityContext=dict(allowPrivilegeEscalation=False,capabilities=dict(drop=['ALL'])),
                readinessProbe={'exec':dict(command=['node','-e',check]),'timeoutSeconds':5,
                                'periodSeconds':30,'initialDelaySeconds':5},
                resources=dict(requests=dict(cpu='25m',memory=str(memory//2)+'Mi'),
                               limits=dict(memory=str(memory)+'Mi',cpu='750m')))


def deployment(b, node, address):
    name, ns, uid, api = (b[k] for k in ('name','namespace','operation','api'))
    require(all(re.fullmatch(r'[a-z0-9](?:[a-z0-9-]{0,51}[a-z0-9])?', v) for v in (name,ns,node))
            and re.fullmatch('[a-f0-9]{32}',uid) and re.fullmatch('https://[A-Za-z0-9.-]+',api),
            'invalid project identity')
    ip = ipaddress.IPv4Address(address)
    require(any(ip in ipaddress.ip_network(s) for s in ['10.0.0.0/8','172.16.0.0/12','192.168.0.0/16']),
            'private node IP required')
    host = name+'-pg.'+ns+'.svc.cluster.local'
    db = (name+'-pg-keys','admin')
    store = name+'-storage-keys'
    crypto = (name+'-studio-keys','crypto')
    meta = container('meta',META,dict(PG_META_HOST='127.0.0.1',PG_META_PORT='8080',
        PG_META_DB_HOST=host,PG_META_DB_PORT='5432',PG_META_DB_NAME='postgres',PG_META_DB_USER='supabase_admin',
        PG_META_DB_SSL_MODE='verify-full',PGSSLMODE='verify-full',PG_META_MAX_RESULT_SIZE_MB='16',
        NODE_EXTRA_CA_CERTS='/etc/sbi-ca/ca.crt'),
        dict(PG_META_DB_PASSWORD=db,CRYPTO_KEY=crypto,PG_META_DB_SSL_ROOT_CERT=(store,'ca.crt')),224,144,'8080/health')
    meta['volumeMounts'] = [dict(name='ca',mountPath='/etc/sbi-ca',readOnly=True)]
    studio = container('studio',STUDIO,dict(HOST='127.0.0.1',HOSTNAME='127.0.0.1',NITRO_HOST='127.0.0.1',
        PORT='3000',DEFAULT_ORGANIZATION_NAME='Supabase Manager',DEFAULT_PROJECT_NAME=name,
        STUDIO_PG_META_URL='http://127.0.0.1:8080',POSTGRES_HOST=host,POSTGRES_USER_READ_WRITE='supabase_admin',
        POSTGRES_DB='postgres',POSTGRES_PORT='5432',SUPABASE_URL=api,SUPABASE_PUBLIC_URL=api,
        ENABLED_FEATURES_LOGS_ALL='false',PGRST_DB_SCHEMAS='public,storage,graphql_public',
        PGRST_DB_EXTRA_SEARCH_PATH='public',PGRST_DB_MAX_ROWS='1000'),
        dict(POSTGRES_PASSWORD=db,PG_META_CRYPTO_KEY=crypto,AUTH_JWT_SECRET=(store,'PGRST_JWT_SECRET'),
             SUPABASE_ANON_KEY=(store,'anon'),SUPABASE_SERVICE_KEY=(store,'service')),448,320,'3000/api/platform/profile')
    labels = {LABEL:name}
    spec = dict(automountServiceAccountToken=False,enableServiceLinks=False,nodeName=node,
                hostAliases=[dict(ip=address,hostnames=[api[8:]])],containers=[meta,studio],
                volumes=[dict(name='ca',secret=dict(secretName=store,items=[dict(key='ca.crt',path='ca.crt')]))])
    return dict(apiVersion='apps/v1',kind='Deployment',
                metadata=dict(name=name+'-studio',namespace=ns,annotations={OWNER:uid},labels=labels),
                spec=dict(replicas=1,strategy=dict(type='Recreate'),selector=dict(matchLabels=labels),
                          template=dict(metadata=dict(labels=labels),spec=spec)))


def apply(b, dep, node, address, kubectl):
    name, ns, owner = b['name'],b['namespace'],b['operation']
    def call(*args, data=None):
        return subprocess.run([kubectl,'-n',ns,*args],input=json.dumps(data).encode() if data else None,
                              stdout=subprocess.PIPE,check=True,timeout=210).stdout
    def get(ref):
        return json.loads(call('get',ref,'-o','json','--ignore-not-found') or b'null')
    require(get('namespace/kube-system')['metadata']['uid']==b['cluster'],'cluster changed')
    require(address in [a['address'] for a in get('node/'+node)['status']['addresses'] if a['type']=='InternalIP'],
            'node IP mismatch')
    for role in ('pg','storage','auth'):
        actual = get('deployment/'+name+'-'+role)
        require(actual and actual['metadata']['annotations'].get(OWNER)==owner,'foreign deployment')
    require(get('deployment/'+name+'-auth')['spec']['template']['spec'].get('nodeName') == node,
            'pin to the authorized V3 application node')
    key = name+'-studio-keys'
    existing = get('deployment/'+name+'-studio')
    if existing:
        require(existing['metadata']['annotations'].get(OWNER)==owner and
                existing['metadata']['labels'].get(LABEL)==name,'foreign Studio deployment')
    # Only read the ownership annotation, never the value of an existing key.
    old = call('get','secret/'+key,'--ignore-not-found','-o',
               'go-template={{index .metadata.annotations "'+OWNER+'"}}').decode()
    if old:
        require(old==owner,'foreign key')
    else:
        require(not existing,'restore the original Studio key')
        call('create','-f','-',data=dict(apiVersion='v1',kind='Secret',immutable=True,
            metadata=dict(name=key,namespace=ns,annotations={OWNER:owner}),stringData=dict(crypto=secrets.token_hex(32))))
    if existing:
        import v3_rotation
        v3_rotation.preserve_studio_key(existing,dep)
        dep['metadata']['resourceVersion']=existing['metadata']['resourceVersion']
        call('replace','-f','-',data=dep)
    else:
        call('create','-f','-',data=dep)
    call('rollout','status','deployment/'+name+'-studio','--timeout=180s')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--binding',type=Path,required=True)
    parser.add_argument('--node',required=True)
    parser.add_argument('--address',required=True)
    parser.add_argument('--output',type=Path,required=True)
    parser.add_argument('--apply',action='store_true')
    args = parser.parse_args()
    os.umask(0o077)
    b = json.loads(args.binding.read_text())
    dep = deployment(b,args.node,args.address)
    args.output.mkdir(mode=0o700,exist_ok=True)
    kubectl = shutil.which('kubectl') or '/usr/local/bin/kubectl'
    unit = f"""[Unit]
Description=Private Studio loopback transport
After=k3s.service
Wants=k3s.service
[Service]
Environment=KUBECONFIG=/etc/rancher/k3s/k3s.yaml
ExecStart={kubectl} -n {b['namespace']} port-forward --address=127.0.0.1 deployment/{b['name']}-studio 18093:3000
Restart=always
RestartSec=5
NoNewPrivileges=true
PrivateTmp=true
[Install]
WantedBy=multi-user.target
"""
    (args.output/'sbi-studio.service').write_text(unit)
    (args.output/'sbi-studio.conf').write_text(NGINX)
    (args.output/'deployment.json').write_text(json.dumps(dep,indent=2))
    if args.apply:
        apply(b,dep,args.node,args.address,kubectl)


if __name__ == '__main__':
    main()
