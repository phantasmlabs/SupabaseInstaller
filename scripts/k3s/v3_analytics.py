"""Opt-in single-node analytics. Isolate the log database from application data."""
import secrets

PG = 'public.ecr.aws/supabase/postgres:17.6.1.156'
BOOT = """set -eu
export PGDATA=/data/db
if [ ! -s "$PGDATA/PG_VERSION" ]; then
 initdb --no-locale -E UTF8 -U postgres --auth-local=trust --auth-host=scram-sha-256 -D /data/staging >/dev/null
 mv /data/staging "$PGDATA"
fi
pg_ctl -D "$PGDATA" -o "-k /tmp -h '' -c shared_buffers=16MB -c max_connections=50" -w start >/dev/null
psql -Xq -h /tmp -U postgres -v ON_ERROR_STOP=1 <<SQL
SELECT 'CREATE ROLE log_writer NOSUPERUSER NOCREATEDB NOCREATEROLE LOGIN PASSWORD ''$WRITER_PASSWORD''' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname='log_writer') \\gexec
SELECT 'CREATE DATABASE logs OWNER log_writer' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname='logs') \\gexec
REVOKE CONNECT ON DATABASE postgres FROM PUBLIC;
\\connect logs
CREATE SCHEMA IF NOT EXISTS _analytics AUTHORIZATION log_writer;
SQL
pg_ctl -D "$PGDATA" -m fast -w stop >/dev/null
unset WRITER_PASSWORD
exec postgres -k /tmp -h 127.0.0.1 -c shared_buffers=16MB -c max_connections=50 -c work_mem=1MB -c jit=off
"""
VECTOR = r"""
sources:
  events:
    type: socket
    mode: udp
    address: 0.0.0.0:9158
transforms:
  whitelist:
    type: remap
    inputs: [events]
    drop_on_error: true
    source: |
      e = parse_regex!(.message, r' sbi: (?P<fn>[a-z0-9][a-z0-9-]{0,62}) (?P<status>[1-5][0-9]{2}) (?P<ts>[0-9T:+-]+)$')
      . = {"event_message": e.fn + " HTTP " + e.status, "metadata": {"function_name": e.fn, "status_code": to_int!(e.status), "time": e.ts}}
sinks:
  logs:
    type: http
    inputs: [whitelist]
    uri: http://127.0.0.1:4000/api/logs?source_name=deno-relay-logs
    method: post
    encoding:
      codec: json
    request:
      headers:
        x-api-key: ${LOGFLARE_PUBLIC_ACCESS_TOKEN}
    healthcheck:
      enabled: false
"""


def resources(studio, host_ip):
    from ipaddress import IPv4Address
    host_ip = str(IPv4Address(host_ip))
    m = studio['metadata']
    app = m['labels']['sbi-v3-studio']
    ns = m['namespace']
    name = app+'-analytics'
    labels = {'sbi-analytics': app}
    owner = 'supabase-manager.io/elastic-install'
    meta = dict(name=name, namespace=ns, labels=labels, annotations={owner:m['annotations'][owner]})
    selector = dict(matchLabels=labels)
    def item(kind, spec, api='v1'):
        return dict(apiVersion=api, kind=kind, metadata=meta, spec=spec)
    yield item('NetworkPolicy',dict(podSelector=selector,policyTypes=['Ingress'],ingress=[
        {'from':[dict(podSelector=dict(matchLabels={'sbi-v3-studio':app}))],
         'ports':[dict(protocol='TCP',port=4000)]},
        {'from':[dict(ipBlock=dict(cidr=host_ip+'/32'))],
         'ports':[dict(protocol='UDP',port=9158)]}]),'networking.k8s.io/v1')
    yield item('PersistentVolumeClaim',dict(accessModes=['ReadWriteOnce'],storageClassName='local-path',
                                            resources=dict(requests=dict(storage='2Gi'))))
    pw = secrets.token_hex(32)
    yield dict(apiVersion='v1',kind='Secret',metadata=meta,immutable=True,stringData=dict(
        password=pw,public=secrets.token_hex(32),private=secrets.token_hex(32),
        url=f'postgresql://log_writer:{pw}@127.0.0.1:5432/logs'))
    yield item('Service',dict(selector=labels,ports=[dict(name='logs',port=4000),dict(name='events',port=9158,protocol='UDP')]))
    def container(role, image, memory, cpu, env, refs, **extra):
        variables = [dict(name=k,value=v) for k,v in env.items()]
        variables.extend(dict(name=k,valueFrom=dict(secretKeyRef=dict(name=name,key=v))) for k,v in refs.items())
        return dict(name=role,image=image,imagePullPolicy='IfNotPresent',env=variables,
                    resources=dict(requests=dict(cpu='20m',memory=str(memory//2)+'Mi'),
                                   limits=dict(cpu=str(cpu)+'m',memory=str(memory)+'Mi')),
                    securityContext=dict(allowPrivilegeEscalation=False,capabilities=dict(drop=['ALL']),
                                         runAsUser=100,runAsGroup=101) if role=='logs-db' else
                                    dict(allowPrivilegeEscalation=False,capabilities=dict(drop=['ALL'])),**extra)
    db = container('logs-db',PG,144,250,{},dict(WRITER_PASSWORD='password'),command=['sh','-c',BOOT],
                   volumeMounts=[dict(name='data',mountPath='/data')])
    api = container('analytics','supabase/logflare:1.14.2',384,500,
        dict(DB_DATABASE='logs',DB_HOSTNAME='127.0.0.1',DB_PORT='5432',DB_SCHEMA='_analytics',
             DB_USERNAME='log_writer',ERL_FLAGS='+S 1:1 +A 2',LOGFLARE_FEATURE_FLAG_OVERRIDE='multibackend=true',
             LOGFLARE_NODE_HOST='127.0.0.1',LOGFLARE_SINGLE_TENANT='true',LOGFLARE_SUPABASE_MODE='true',
             POSTGRES_BACKEND_SCHEMA='_analytics'),
        dict(DB_PASSWORD='password',LOGFLARE_PRIVATE_ACCESS_TOKEN='private',LOGFLARE_PUBLIC_ACCESS_TOKEN='public',
             POSTGRES_BACKEND_URL='url'),readinessProbe=dict(httpGet=dict(path='/health',port=4000),periodSeconds=8,timeoutSeconds=3))
    vector = container('vector','timberio/vector:0.28.1-alpine',64,100,dict(VECTOR_THREADS='1'),
        dict(LOGFLARE_PUBLIC_ACCESS_TOKEN='public'),command=['sh','-c',"cat >/tmp/vector.yaml <<'EOF'\n"+VECTOR+"\nEOF\nexec vector --config /tmp/vector.yaml"])
    spec = dict(automountServiceAccountToken=False,securityContext=dict(fsGroup=101),
                nodeSelector={'kubernetes.io/hostname':studio['spec']['template']['spec']['nodeName']},
                volumes=[dict(name='data',persistentVolumeClaim=dict(claimName=name))],containers=[db,api,vector])
    yield item('Deployment',dict(selector=selector,strategy=dict(type='Recreate'),replicas=0,
                                 template=dict(metadata=dict(labels=labels),spec=spec)),'apps/v1')
