"""Issue short-lived, separate ServiceAccount credentials for local V3 executors."""
import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile

OWNER = 'supabase-manager.io/elastic-install'
RBAC = 'rbac.authorization.k8s.io'
SCOPES = ('rotation','auth-keys')
AUTH = ('auth','rest','realtime','storage','functions')


def require(value):
    if not value:
        raise ValueError('V3 executor identity or permissions mismatch')


def rule(group, resource, verbs, names=None):
    row = dict(apiGroups=[group],resources=[resource],verbs=verbs.split())
    if names is not None:
        require(names and all(names))
        row['resourceNames'] = names
    return row


def resources(b, scope, node, pod):
    require(scope in SCOPES)
    ns, app = b['namespace'],b['name']
    account = 'sbi-'+scope+'-'+b['operation']
    meta = dict(name=account,annotations={OWNER:b['operation']})
    local = dict(meta,namespace=ns)
    yield dict(apiVersion='v1',kind='ServiceAccount',metadata=local,automountServiceAccountToken=False)
    cluster = [rule('','namespaces','get',['kube-system'])]
    db = scope=='rotation'
    names = [app+'-'+r for r in (('realtime','studio') if db else AUTH)]
    rules = [rule('apps','deployments','get list watch patch',names),rule('','secrets','get create')]
    if db:
        cluster[0]['resourceNames'].append(ns)
        cluster.append(rule('','nodes','get',[node]))
        rules.extend([rule('apps','deployments','get',[app+'-pg']),
                      rule('','services','get',[app+'-'+r for r in ('pg',*AUTH,'db-prom')]),
                      rule('','pods','list'),rule('','pods','get',[pod]),
                      rule('','pods/exec','get create',[pod])])
    for kind,metadata,access in [('Role',local,rules),('ClusterRole',meta,cluster)]:
        obj=dict(apiVersion=RBAC+'/v1',metadata=metadata)
        yield dict(obj,kind=kind,rules=access)
        yield dict(obj,kind=kind+'Binding',roleRef=dict(apiGroup=RBAC,kind=kind,name=account),
                   subjects=[dict(kind='ServiceAccount',name=account,namespace=ns)])


def kubeconfig(b, server, ca, token):
    require(re.fullmatch(r'https://127\.0\.0\.1:[0-9]+',server) and ca and token)
    return {'apiVersion':'v1','kind':'Config','current-context':'worker',
            'contexts':[dict(name='worker',context=dict(cluster='local',user='worker',namespace=b['namespace']))],
            'clusters':[dict(name='local',cluster={'server':server,'certificate-authority-data':ca})],
            'users':[dict(name='worker',user=dict(token=token))]}


def atomic(path, data):
    path.parent.mkdir(mode=0o700,exist_ok=True)
    require(path.parent.resolve()==path.parent and path.parent.stat().st_uid==0
            and not path.parent.stat().st_mode & 0o022)
    with tempfile.NamedTemporaryFile(dir=path.parent,delete=False) as stream:
        try:
            stream.write(json.dumps(data).encode())
            stream.flush()
            os.fsync(stream.fileno())
            os.replace(stream.name,path)
        finally:
            Path(stream.name).unlink(missing_ok=True)


def controller(obj, kind):
    owners=[v for v in obj['metadata']['ownerReferences'] if v.get('controller')]
    require(len(owners)==1 and owners[0]['kind']==kind and not obj['metadata'].get('deletionTimestamp'))
    return owners[0]


def resolve(get, b):
    app,owner=b['name'],b['operation']
    require(get('namespace/kube-system')['metadata']['uid']==b['cluster'])
    dep=get('deployment/'+app+'-pg')
    require(dep['metadata']['annotations'][OWNER]==owner and dep['spec']['replicas']==1)
    node=dep['spec']['template']['spec']['nodeName']
    pods=get('pods','-l','sbi-v3-database='+owner)['items']
    require(len(pods)==1 and pods[0]['spec']['nodeName']==node)
    rs=controller(pods[0],'ReplicaSet')
    obj=get('replicaset/'+rs['name'])
    require(obj['metadata']['uid']==rs['uid'] and controller(obj,'Deployment')['uid']==dep['metadata']['uid'])
    return node,pods[0]['metadata']['name']


def sync(call, obj, install):
    ref=obj['kind'].lower()+'/'+obj['metadata']['name']
    raw=call('get',ref,'-o','json','--ignore-not-found')
    if not raw:
        require(install)
        call('create','-f','-',body=json.dumps(obj).encode())
        return
    old=json.loads(raw)
    require(not old['metadata'].get('deletionTimestamp') and
            old['metadata']['annotations'][OWNER]==obj['metadata']['annotations'][OWNER])
    if obj['kind']=='Role' and old['rules']!=obj['rules']:
        # A replaced primary pod needs a new resourceNames binding. Never extend
        # pod exec to every pod in the namespace.
        require(install or (old['rules'][:-2]==obj['rules'][:-2] and
                all(r['resources']==n['resources'] for r,n in zip(old['rules'][-2:],obj['rules'][-2:]))
                and obj['rules'][-1]['resources']==['pods/exec']))
        obj['metadata']['resourceVersion']=old['metadata']['resourceVersion']
        call('replace','-f','-',body=json.dumps(obj).encode())
        return
    require(all(old[k]==v for k,v in obj.items() if k!='metadata'))


def main():
    p=argparse.ArgumentParser(allow_abbrev=False)
    p.add_argument('project')
    p.add_argument('--install',action='store_true')
    a=p.parse_args()
    os.umask(0o077)
    b=json.loads(Path('/etc/sbi/manager/binding').read_text())
    require(b['name']==a.project and re.fullmatch('[a-z0-9][a-z0-9-]{0,50}',a.project)
            and re.fullmatch('[a-f0-9]{32}',b['operation']) and b['namespace']=='sbi-'+a.project)
    def call(*args,body=None):
        return subprocess.run(['/usr/local/bin/kubectl','--kubeconfig=/etc/rancher/k3s/k3s.yaml',
                               '-n',b['namespace'],*args],input=body or b'',check=True,timeout=20,
                              stdout=subprocess.PIPE,stderr=subprocess.DEVNULL).stdout
    node,pod=resolve(lambda *args:json.loads(call('get',*args,'-o','json')),b)
    ca=call('config','view','--raw','--minify','-o','jsonpath={.clusters[0].cluster.certificate-authority-data}').decode()
    server=call('config','view','--minify','-o','jsonpath={.clusters[0].cluster.server}').decode()
    for scope in SCOPES:
        items=list(resources(b,scope,node,pod))
        for item in items:
            sync(call,item,a.install)
        token=call('create','token',items[0]['metadata']['name'],'--duration=1h').decode().strip()
        atomic(Path('/etc/sbi')/scope/(a.project+'.kubeconfig'), kubeconfig(b,server,ca,token))
        print(scope,'refreshed')


if __name__=='__main__':
    main()
