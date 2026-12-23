"""Optional private wakeups for a BGSGS system deployment. No SQL or tenant endpoint arguments."""
import argparse
import base64
import ipaddress
import json
import re
import subprocess
import sys

from standard_entry import OWNER
from system_edge import REV, check
import workloads


def manifests(ns, base, owner, addr, secret):
    ip = ipaddress.IPv4Address(addr)
    check(ip.is_private and not ip.is_loopback and not ip.is_unspecified and not ip.is_link_local)
    name = base+'-clock'
    labels = {'sbi-clock':base}
    meta = dict(name=name,namespace=ns,labels=labels,annotations={OWNER:owner})
    policy = dict(apiVersion='networking.k8s.io/v1',kind='NetworkPolicy',metadata=meta,spec=dict(
        podSelector={'matchLabels':{'sbi-system':base}},policyTypes=['Ingress'],
        ingress=[{'from':[{'podSelector':{'matchLabels':labels}}],
                  'ports':[dict(protocol='TCP',port=9000)]}]))
    # No admin credentials, personal data, request bodies or response content in logs.
    script = '''while true; do
 if wget -q -T 12 --header="X-BGSGS-Clock: $CLOCK" --post-data='{}' -O /dev/null http://%s:9000/bgsgs/v1/internal/poll; then
   touch /tmp/success
 else echo "BGSGS clock wakeup failed" >&2; fi
 sleep 1
done''' % ip
    c = dict(name='clock',image='busybox:1.37.0',imagePullPolicy='Never',
        command=['sh','-ec',script],env=[workloads._secret_env(secret,'BGSGS_CLOCK_TOKEN','CLOCK')],
        securityContext=dict(readOnlyRootFilesystem=True,allowPrivilegeEscalation=False,capabilities={'drop':['ALL']}),
        resources=dict(requests={'cpu':'5m','memory':'4Mi'},limits={'cpu':'100m','memory':'32Mi'}),
        readinessProbe={'exec':{'command':['sh','-c','test -f /tmp/success && test $(($(date +%s)-$(stat -c %Y /tmp/success))) -lt 25']},
                        'periodSeconds':5,'failureThreshold':2},
        volumeMounts=[dict(name='tmp',mountPath='/tmp')])
    pod = dict(containers=[c],automountServiceAccountToken=False,enableServiceLinks=False,
        securityContext=dict(runAsUser=10001,runAsNonRoot=True,runAsGroup=10001,seccompProfile={'type':'RuntimeDefault'}),
        volumes=[dict(name='tmp',emptyDir={'sizeLimit':'1Mi'})],
        topologySpreadConstraints=[dict(maxSkew=1,topologyKey='kubernetes.io/hostname',
            whenUnsatisfiable='ScheduleAnyway',labelSelector={'matchLabels':labels})])
    dep = dict(apiVersion='apps/v1',kind='Deployment',metadata=meta,spec=dict(
        replicas=2,selector={'matchLabels':labels},revisionHistoryLimit=2,
        template=dict(metadata={'labels':labels},spec=pod)))
    return policy, dep


def sync(k, namespace, project, operation, expected):
    check(re.fullmatch(workloads.LABEL, namespace) and re.fullmatch(workloads.LABEL, project)
          and re.fullmatch('[0-9a-f]{32}',operation) and re.fullmatch('[0-9a-f]{24}',expected))
    base = project+'-sys-bgsgs'
    def owned(kind, name, optional=False):
        raw = k('get',kind+'/'+name,'--ignore-not-found','-o','json')
        if not raw and optional:
            return None
        obj = json.loads(raw)
        meta = obj['metadata']
        check(meta['name']==name and meta['namespace']==namespace and
              meta['annotations'][OWNER]==operation and not meta.get('deletionTimestamp'))
        return obj
    svc = owned('service',base)
    check(svc['metadata']['annotations'][REV]==expected and svc['spec']['type']=='ClusterIP'
          and svc['spec']['selector']=={'sbi-release':expected,'sbi-system':base})
    dep = owned('deployment','sys-bgsgs-'+expected)
    env = dep['spec']['template']['spec']['containers'][0]['env']
    ref, = [v['valueFrom']['secretKeyRef'] for v in env if v['name']=='BGSGS_CLOCK_TOKEN']
    check(ref['key']=='BGSGS_CLOCK_TOKEN' and ref['name'].startswith(base+'-key-'))
    secret = owned('secret',ref['name'])
    check(secret['immutable'] and re.fullmatch(rb'[A-Za-z0-9_-]{43,128}',
          base64.b64decode(secret['data'][ref['key']],validate=True)))
    for obj in manifests(namespace,base,operation,svc['spec']['clusterIP'],ref['name']):
        name = obj['metadata']['name']
        old = owned(obj['kind'].lower(),name,True)
        if old:
            check(old['metadata']['labels']==obj['metadata']['labels'])
            obj['metadata']['resourceVersion']=old['metadata']['resourceVersion']
        k('replace' if old else 'create','-f','-',body=obj)
    k('rollout','status','deployment/'+base+'-clock','--timeout=90s')


if __name__=='__main__':
    parser=argparse.ArgumentParser(description=__doc__)
    for arg in ('context','namespace','project','operation','expected'):
        parser.add_argument('--'+arg,required=True)
    a=parser.parse_args()
    def k(*cmd,body=None):
        return subprocess.run(['kubectl','--context',a.context,'-n',a.namespace,*cmd],
            input=json.dumps(body).encode() if body else None, stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,timeout=110,check=True).stdout
    try:
        sync(k,a.namespace,a.project,a.operation,a.expected)
        print('BGSGS clock ready')
    except (KeyError,ValueError,subprocess.SubprocessError):
        sys.exit('clock reconciliation failed, verify active revision and dedicated token')
