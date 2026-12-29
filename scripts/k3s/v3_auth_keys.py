"""Private, opt-in single-project V3 signing key and opaque key executor."""
import argparse
import base64
import fcntl
import grp
import hashlib
import hmac
import json
import os
from pathlib import Path
import re
import secrets
import socket
import socketserver
import stat
import sys
import threading

sys.path.insert(0, str(Path(__file__).resolve().parent))

OWNER = 'supabase-manager.io/elastic-install'
FIELDS = ('project','application','namespace','cluster')
OPAQUE = {'publishable-api-key':'supabasePublishableKey','secret-api-key':'supabaseSecretKey'}
TOKENS = {'anonKeyAsymmetric':'anon', 'serviceRoleKeyAsymmetric':'service_role'}
KINDS = ('migrate','rotate-api','rotate-signing')
VERIFIERS = {'rest':{'PGRST_JWT_SECRET':'jwtJwks'},'storage':{'JWT_JWKS':'jwtJwks'},
             'realtime':{'API_JWT_JWKS':'jwtJwks'},
             'functions':{'HA_EDGE_EC_PUBLIC':'public','HA_EDGE_EC_PREVIOUS':'previous'}}
CONSUMERS = dict(VERIFIERS,auth={'GOTRUE_JWT_KEYS':'jwtKeys'})
LEGACY = {'auth':'GOTRUE_JWT_SECRET','realtime':'API_JWT_SECRET','storage':'AUTH_JWT_SECRET',
          'functions':'HA_EDGE_JWT_SECRET'}


def require(ok):
    if not ok:
        raise ValueError('unverified auth key operation')


def validate(cfg, req):
    identity={key:cfg[key] for key in FIELDS}
    if req.get('action')=='readKey':
        require(req['name'] in OPAQUE and req==dict(identity,action='readKey',name=req['name']))
    else:
        c=req['change']
        require(c['key'] in KINDS and type(c['revision']) is int and isinstance(c['value'],str)
                and 0<len(c['value'])<=16384 and req==dict(identity,action='changeKeys',
                change=dict(revision=0,key=c['key'],value=c['value'])))


def operation(cfg,req):
    validate(cfg,req)
    path=Path(cfg['authKeysSocket'])
    require(path.is_absolute() and path.resolve()==path and stat.S_ISSOCK(path.stat().st_mode))
    with socket.socket(socket.AF_UNIX) as client:
        client.settimeout(36)
        client.connect(str(path))
        client.sendall(json.dumps(req).encode()+b'\n')
        with client.makefile('rb') as f:
            line=f.readline(1024)
        require(line.endswith(b'\n'))
        result=json.loads(line)
        require(result.pop('project',None)==cfg['project'])
        if req['action']=='readKey':
            require(set(result)=={'secret'})
            opaque(req['name'],result['secret'])
        else:
            require(set(result)=={'operationId'} and re.fullmatch('keys-[a-f0-9]{24}',result['operationId']))
        return result


def encode(raw):
    return base64.urlsafe_b64encode(raw).decode().rstrip('=')


def decode(s):
    raw=base64.urlsafe_b64decode(s+'===')
    require(encode(raw)==s)
    return raw


def opaque(name,value):
    prefix='sb_publishable_' if name=='publishable-api-key' else 'sb_secret_'
    require(re.fullmatch(prefix+'[a-zA-Z0-9_-]{22}_[a-zA-Z0-9_-]{8}',value))
    checksum=encode(hashlib.sha256(('supabase-self-hosted|'+value[:-9]).encode()).digest())[:8]
    require(hmac.compare_digest(checksum,value[-8:]))


def check(bundle,legacy):
    # Go validates the actual signature on generation. Recheck the wire format,
    # role, public/private fields and HS binding before crossing into Kubernetes.
    require(set(bundle)==set(OPAQUE.values())|set(TOKENS)|{'jwtKeys','jwtJwks'})
    for name,key in OPAQUE.items():
        opaque(name,bundle[key])
    private,hs=json.loads(bundle['jwtKeys'])
    require(len(legacy)>=32 and hs==dict(kty='oct',k=encode(legacy),alg='HS256'))
    require(len(decode(private['d']))==32 and len(decode(private['kid']))==16
            and len(decode(private['x']))==len(decode(private['y']))==32)
    public=dict(kty='EC',kid=private['kid'],use='sig',key_ops=['verify'],alg='ES256',
                ext=True,crv='P-256',x=private['x'],y=private['y'])
    require(private==dict(public,key_ops=['sign','verify'],d=private['d']))
    require(json.loads(bundle['jwtJwks'])==dict(keys=[public,hs]))
    for field,role in TOKENS.items():
        head,payload,sig=bundle[field].split('.')
        require(json.loads(decode(head))==dict(alg='ES256',typ='JWT',kid=public['kid']) and len(decode(sig))==64)
        claims=json.loads(decode(payload))
        require(type(claims['iat']) is int and claims==dict(role=role,iss='supabase',iat=claims['iat'],
                                                           exp=claims['iat']+5*365*24*3600))
    return public


def authenticate(bundle,legacy):
    # The worker connection is a separate trust boundary. Verify both role
    # tokens and the private/public pairing independently of the Manager.
    from cryptography.hazmat.primitives import hashes
    from cryptography.hazmat.primitives.asymmetric import ec, utils
    pub=check(bundle,legacy)
    private=json.loads(bundle['jwtKeys'])[0]
    key=ec.derive_private_key(int.from_bytes(decode(private['d']),'big'),ec.SECP256R1()).public_key()
    numbers=key.public_numbers()
    require(numbers.x==int.from_bytes(decode(pub['x']),'big') and numbers.y==int.from_bytes(decode(pub['y']),'big'))
    for field in TOKENS:
        msg,sig=bundle[field].rsplit('.',1)
        raw=decode(sig)
        der=utils.encode_dss_signature(int.from_bytes(raw[:32],'big'),int.from_bytes(raw[32:],'big'))
        key.verify(der,msg.encode(),ec.ECDSA(hashes.SHA256()))


def candidate(kind,current,new,legacy):
    require((kind=='migrate')==(current is None) and kind in KINDS)
    public=check(new,legacy)
    if current:
        previous=check(current,legacy)
        if kind=='rotate-api':
            return dict(current,**{k:new[k] for k in OPAQUE.values()})
        require(previous['kid']!=public['kid'])
        return dict(new,**{k:current[k] for k in OPAQUE.values()})
    return new


def secret_data(bundle,current,legacy):
    pub=check(bundle,legacy)
    data=dict(bundle,public=json.dumps(pub),previous='{}')
    if current:
        old=check(current,legacy)
        keys=json.loads(bundle['jwtJwks'])['keys']
        data.update(bridge=json.dumps(dict(keys=keys+[old])),old=json.dumps(old))
    return data


def targets(app,role,name,bridge=False):
    if not name:
        return {'PGRST_JWT_SECRET':(app+'-api','PGRST_JWT_SECRET')} if role=='rest' else {}
    keys={'jwtJwks':'bridge','previous':'old'} if bridge else {}
    return {k:(name,keys.get(v,v)) for k,v in CONSUMERS[role].items()}


def refs(container,role,app):
    result={}
    seen=set()
    for var in container['env']:
        name=var['name']
        require(name not in seen)
        seen.add(name)
        if name not in CONSUMERS[role] and name!=LEGACY.get(role):
            continue
        item=var['valueFrom']['secretKeyRef']
        require(not item.get('optional'))
        if name==LEGACY.get(role):
            require(item['key']=='PGRST_JWT_SECRET' and item['name']==app+('-api' if role=='functions' else '-'+role+'-keys'))
        else:
            result[name]=(item['name'],item['key'])
    require(role not in LEGACY or LEGACY[role] in seen)
    return result


class Cluster:
    def __init__(self,binding,call,gateway):
        self.binding,self.call,self.gateway=binding,call,gateway
        self.app=binding['application']
        require(json.loads(call('get','namespace/kube-system','-o','json'))['metadata']['uid']==binding['cluster'])
        self.legacy=base64.b64decode(self.secret(self.app+'-api')['PGRST_JWT_SECRET'],validate=True)

    def owned(self,kind,name):
        obj=json.loads(self.call('get',kind+'/'+name,'-o','json'))
        m=obj['metadata']
        require(m['namespace']==self.binding['namespace'] and m['name']==name and not m.get('deletionTimestamp')
                and m['annotations'][OWNER]==self.binding['project'][7:])
        return obj

    def secret(self,name,uid=None):
        obj=self.owned('secret',name)
        require(obj['immutable'] is True and (not uid or obj['metadata']['uid']==uid))
        return obj['data']

    def load(self,version):
        if version is None:
            return None
        data=self.secret(version['name'],version['uid'])
        bundle={k:base64.b64decode(data[k],validate=True).decode() for k in (*OPAQUE.values(),*TOKENS,'jwtKeys','jwtJwks')}
        check(bundle,self.legacy)
        return bundle

    def stage(self,token,data):
        name=self.app+'-jwt-'+token
        obj=dict(apiVersion='v1',kind='Secret',immutable=True,stringData=data,
                 metadata=dict(namespace=self.binding['namespace'],name=name,
                               annotations={OWNER:self.binding['project'][7:]}))
        created=json.loads(self.call('create','-f','-','-o','json',body=json.dumps(obj).encode()))
        require(created['metadata']['name']==name and created['immutable'] is True)
        require(created['data']=={k:base64.b64encode(v.encode()).decode() for k,v in data.items()})
        return dict(name=name,uid=created['metadata']['uid'])

    def deployment(self,role):
        obj=self.owned('deployment',self.app+'-'+role)
        require(obj['spec']['replicas']>0 and not obj['spec'].get('paused'))
        c,=obj['spec']['template']['spec']['containers']
        require(c['name']==role)
        return obj,c,refs(c,role,self.app)

    def inspect(self,version):
        ids={}
        for role in CONSUMERS:
            obj,_,live=self.deployment(role)
            ids[role]=obj['metadata']['uid']
            require(live==targets(self.app,role,version and version['name']))
        return ids

    def switch(self,job,roles,mode):
        old=job['prior'] and job['prior']['name']
        new=job['next']['name']
        for role in roles:
            obj,c,live=self.deployment(role)
            m=obj['metadata']
            require(m['uid']==job['uids'][role])
            plans={'prior':targets(self.app,role,old),'next':targets(self.app,role,new)}
            if old and role!='auth':
                plans['bridge']=targets(self.app,role,new,True)
            require(live in plans.values())
            ref='deployment/'+m['name']
            if live!=plans[mode]:
                env=[e for e in c['env'] if e['name'] not in CONSUMERS[role]]
                env.extend(dict(name=k,valueFrom=dict(secretKeyRef=dict(name=s,key=f)))
                           for k,(s,f) in plans[mode].items())
                ops=[dict(op='test',path='/metadata/'+k,value=m[k]) for k in ('uid','resourceVersion')]
                ops.append(dict(op='replace',path='/spec/template/spec/containers/0/env',value=env))
                self.call('patch',ref,'--type=json','--patch-file=/dev/stdin',body=json.dumps(ops).encode())
            self.call('rollout','status',ref,'--timeout=150s',timeout=155)
            actual,_,after=self.deployment(role)
            require(actual['metadata']['uid']==m['uid'] and after==plans[mode])


def reconcile(cluster,job,journal):
    # API-only rotations intentionally leave the pods pointing at an earlier
    # signing Secret. Restore the gateway from its own latest opaque pair.
    old=cluster.load(job['current'])
    new=cluster.load(job['next'])
    signing=job['kind']!='rotate-api'
    if job['status']=='queued':
        journal.write(dict(job,status='pending'))
        try:
            if signing:
                cluster.switch(job,VERIFIERS,'bridge' if old else 'next')
                cluster.switch(job,['auth'],'next')
            cluster.gateway(job['binding'],new)
            if signing and old:
                cluster.switch(job,VERIFIERS,'next')
            journal.write(dict(job,status='applied',current=job['next'],active=job['next'] if signing else job['active']))
            return
        except Exception:
            pass
    # Includes interrupted rollouts. Re-establish overlap before reversing
    # a cutover that may already have removed the predecessor's verification key.
    if signing and old:
        cluster.switch(job,VERIFIERS,'bridge')
    cluster.gateway(job['binding'],old)
    if signing:
        cluster.switch(job,['auth'],'prior')
        cluster.switch(job,VERIFIERS,'prior')
    journal.write(dict(job,status='rolled-back'))


def preflight(binding,state,config):
    import checkpoint
    import release
    identity=dict(project='ha.k3s-'+binding['operation'],application=binding['name'],
                  cluster=binding['cluster'],namespace=binding['namespace'])
    require(Path(state).is_dir())
    r=checkpoint.snapshot(state)
    require(identity==dict(project='ha.k3s-'+r['operation'],cluster=r['identity']['cluster'],
                           namespace=r['namespace'],application=r['name']))
    require(not r.get('migration') and r.get('evolution',{}).get('phase') in (None,'cancelled'))
    cluster=Cluster(identity,release.kubectl(str(config),binding['namespace']),None)
    require(len(cluster.legacy)>=32)
    return dict(ready=True,consumers=sorted(cluster.inspect(None)))


class Executor:
    def __init__(self,binding,state,history,config,gateway):
        import release
        self.binding=dict(project='ha.k3s-'+binding['operation'],application=binding['name'],
                          cluster=binding['cluster'],namespace=binding['namespace'])
        self.state,self.history=state,history
        self.call=release.kubectl(config,binding['namespace'])
        self.gateway=gateway
        self.lock=threading.Lock()

    def execute(self,req=None):
        import checkpoint
        with checkpoint.locked(self.state,reader_journal=True,blocking=req is None) as source, checkpoint.locked(self.history) as journal:
            r=source.read()
            require(self.binding==dict(project='ha.k3s-'+r['operation'],cluster=r['identity']['cluster'],
                                        namespace=r['namespace'],application=r['name']))
            require(not r.get('migration') and r.get('evolution',{}).get('phase') in (None,'cancelled'))
            job=journal.read() or dict(binding=self.binding,current=None,active=None)
            require(job['binding']==self.binding)
            cluster=Cluster(self.binding,self.call,self.gateway)
            if req is None:
                if job.get('status') in ('queued','pending'):
                    reconcile(cluster,job,journal)
                return
            require(job.get('status') not in ('queued','pending'))
            current=cluster.load(job['current'])
            ids=cluster.inspect(job['active'])
            if req['action']=='readKey':
                require(current)
                return dict(secret=current[OPAQUE[req['name']]])
            change=req['change']
            kind=change['key']
            issued=json.loads(change['value'])
            authenticate(issued,cluster.legacy)
            new=candidate(kind,current,issued,cluster.legacy)
            token=secrets.token_hex(12)
            version=cluster.stage(token,secret_data(new,current if kind=='rotate-signing' else None,cluster.legacy))
            journal.write(dict(binding=self.binding,operationId='keys-'+token,kind=kind,uids=ids,
                               status='queued',current=job['current'],active=job['active'],prior=job['active'],next=version))
            threading.Thread(target=self.complete).start()
            return dict(operationId='keys-'+token)

    def complete(self):
        with self.lock:
            try:
                self.execute()
            except Exception:
                print('Auth key transition incomplete. Inspect the private journal.',file=sys.stderr,flush=True)

    def handle(self,req):
        validate(self.binding,req)
        require(self.lock.acquire(blocking=False))
        try:
            return self.execute(req)
        finally:
            self.lock.release()


class Handler(socketserver.StreamRequestHandler):
    timeout=5
    def handle(self):
        try:
            line=self.rfile.readline(32769)
            require(len(line)<=32768 and line.endswith(b'\n'))
            svc=self.server.executor
            reply=dict(project=svc.binding['project'],**svc.handle(json.loads(line)))
        except Exception:
            reply=dict(error='unavailable')
        self.wfile.write(json.dumps(reply).encode()+b'\n')


def main():
    import v3_auth_gateway
    parser=argparse.ArgumentParser(allow_abbrev=False)
    for key in ('binding','state','history','socket','kubeconfig'):
        parser.add_argument('--'+key,type=Path,required=True)
    parser.add_argument('--group',required=True)
    args=parser.parse_args()
    os.umask(0o077)
    root=args.socket.parent
    require(root.resolve()==root and root.stat().st_uid==os.geteuid() and not root.stat().st_mode & 0o022)
    with (root/'auth-keys.lock').open('a') as lock:
        fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        svc=Executor(json.loads(args.binding.read_text()),args.state,args.history,str(args.kubeconfig),v3_auth_gateway.apply)
        if args.socket.exists():
            require(stat.S_ISSOCK(args.socket.lstat().st_mode))
            args.socket.unlink()
        with socketserver.UnixStreamServer(str(args.socket),Handler) as server:
            server.executor=svc
            os.chown(args.socket,-1,grp.getgrnam(args.group).gr_gid)
            os.chmod(args.socket,0o660)
            svc.execute()
            server.serve_forever()


if __name__=='__main__':
    main()
