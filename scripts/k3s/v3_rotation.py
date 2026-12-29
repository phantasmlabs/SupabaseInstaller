"""Optional isolated database credential service for a verified V3 single writer.

Manager authenticates the admin. Only the local service holds the scoped
kubeconfig. No user-selected resource names, commands or passwords cross
this socket. Immutable installation keys remain available for PITR.
"""
import argparse
import base64
import fcntl
import grp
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
FIELDS = ('project', 'application', 'namespace', 'cluster')
CONSUMERS = {'realtime': {'realtime': 'DB_PASSWORD'},
             'studio': {'meta': 'PG_META_DB_PASSWORD', 'studio': 'POSTGRES_PASSWORD'}}


def require(condition):
    if not condition:
        raise ValueError('unverified database credential operation')


def validate(cfg, req):
    identity = {k:cfg[k] for k in FIELDS}
    require(req == dict(identity, action='readKey', name='databasePassword')
            or (req == dict(identity, action='changeKeys', change=dict(key='database', value='', revision=0))
                and type(req['change']['revision']) is int))


def operation(cfg, req):
    validate(cfg, req)
    path = Path(cfg['rotationSocket'])
    require(path.is_absolute() and path.resolve() == path and stat.S_ISSOCK(path.stat().st_mode))
    with socket.socket(socket.AF_UNIX) as conn:
        conn.settimeout(36)
        conn.connect(str(path))
        conn.sendall(json.dumps(req).encode()+b'\n')
        with conn.makefile('rb') as f:
            line = f.readline(1024)
        require(line.endswith(b'\n'))
        result = json.loads(line)
        require(result.pop('project', None) == req['project'])
        key = 'secret' if req['action']=='readKey' else 'operationId'
        require(set(result)=={key} and re.fullmatch('[a-f0-9]{64}' if key=='secret' else 'database-[a-f0-9]{24}',result[key]))
        return result


def references(dep, role):
    refs = {}
    containers = dep['spec']['template']['spec']['containers']
    require(len(containers)==len(CONSUMERS[role]) and {c['name'] for c in containers}==set(CONSUMERS[role]))
    for i, c in enumerate(containers):
        target = CONSUMERS[role][c['name']]
        require(sum(env['name']==target for env in c['env'])==1)
        for j, env in enumerate(c['env']):
            if env['name'] == target:
                ref = env['valueFrom']['secretKeyRef']
                require(ref['key']=='admin' and not ref.get('optional'))
                refs[f'/spec/template/spec/containers/{i}/env/{j}/valueFrom/secretKeyRef/name'] = ref['name']
    require(len(refs)==len(CONSUMERS[role]) and len(set(refs.values()))==1)
    return refs


def preserve_studio_key(existing, desired):
    """Reinstall Studio without returning to the frozen bootstrap password."""
    prefix = desired["metadata"]["name"].removesuffix("-studio")
    name = next(iter(references(existing, "studio").values()))
    require(name == prefix+"-pg-keys" or re.fullmatch(re.escape(prefix)+r"-admin-[a-f0-9]{24}",name))
    for c in desired["spec"]["template"]["spec"]["containers"]:
        for env in c["env"]:
            if env["name"] == CONSUMERS["studio"][c["name"]]:
                env["valueFrom"]["secretKeyRef"]["name"] = name
    require(set(references(desired,"studio").values())=={name})


def matches(verifier, password):
    import core_pg
    head, salt, _ = verifier.split(':')
    require(head=='SCRAM-SHA-256$4096')
    return hmac.compare_digest(core_pg.verifier(password,base64.b64decode(salt.split('$')[0],validate=True)),verifier)


class Database:
    def __init__(self, call, record):
        import v3_evolve
        self.call, self.record = call, record
        self.name = record['name']
        self.writer, _ = v3_evolve._guard(call,record)

    def sql(self, query):
        import core_pg
        return core_pg.sql(self.call,self.writer['primary'],'supabase_admin',query)

    def verifier(self):
        return self.sql("SELECT rolpassword FROM pg_authid WHERE rolname='supabase_admin' "
                        "AND NOT pg_is_in_recovery() AND (SELECT system_identifier FROM pg_control_system())="
                        +self.writer['system'])

    def replace(self, expected, password):
        import core_pg
        new = core_pg.verifier(password,secrets.token_bytes(16))
        # CAS under a role lock. Passwords never appear in SQL, arguments or the journal.
        require(re.fullmatch(r'SCRAM-SHA-256\$4096:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+',expected))
        self.sql("BEGIN; SET LOCAL lock_timeout='3s'; LOCK TABLE pg_authid IN SHARE ROW EXCLUSIVE MODE; "
                 "DO $$ BEGIN IF NOT EXISTS (SELECT FROM pg_authid WHERE rolname='supabase_admin' AND rolpassword='"
                 +expected+"') OR (SELECT system_identifier FROM pg_control_system())<>"+self.writer['system']+
                 " THEN RAISE EXCEPTION 'writer changed'; END IF; END $$; "
                 "ALTER ROLE supabase_admin PASSWORD '"+new+"'; COMMIT;")
        require(matches(self.verifier(),password))

    def password(self, name):
        import v3_evolve
        item = v3_evolve._get(self.call,self.record,'secret/'+name)
        raw = base64.b64decode(item['data']['admin'],validate=True)
        require(item['immutable'] and re.fullmatch(b'[a-f0-9]{64}',raw))
        return raw

    def stage(self, token):
        name = self.name+'-admin-'+token
        item = dict(apiVersion='v1',kind='Secret',immutable=True,
                    metadata=dict(name=name,namespace=self.record['namespace'],annotations={OWNER:self.record['operation']}),
                    stringData=dict(admin=secrets.token_hex(32)))
        self.call('create','-f','-',body=json.dumps(item).encode())
        return name

    def consumer(self, role):
        import v3_evolve
        ref = 'deployment/'+self.name+'-'+role
        dep = v3_evolve._get(self.call,self.record,ref)
        require(dep['spec']['replicas']==1)
        return ref,dep,references(dep,role)

    def inspect(self):
        names, ids = {}, {}
        for role in CONSUMERS:
            ref,dep,refs = self.consumer(role)
            self.call('rollout','status',ref,'--timeout=5s',timeout=8)
            names[role] = next(iter(refs.values()))
            ids[role] = dep['metadata']['uid']
        return names,ids

    def switch(self, job, reverse=False):
        for role in CONSUMERS:
            ref,dep,refs = self.consumer(role)
            m = dep['metadata']
            require(m['uid']==job['uids'][role])
            old,new = job['prior'][role],job['next']
            if reverse:
                old,new = new,old
            current = next(iter(refs.values()))
            require(current in (old,new))
            if current != new:
                patch = [dict(op='test',path='/metadata/'+k,value=m[k]) for k in ('uid','resourceVersion')]
                patch.extend(dict(op='replace',path=path,value=new) for path in refs)
                self.call('patch',ref,'--type=json','--patch-file=/dev/stdin',body=json.dumps(patch).encode())
        for role in CONSUMERS:
            ref,dep,refs = self.consumer(role)
            require(dep['metadata']['uid']==job['uids'][role] and
                    set(refs.values())=={job['prior'][role] if reverse else job['next']})
            self.call('rollout','status',ref,'--timeout=120s')


def active(db, job):
    names,ids = db.inspect()
    expected = job.get('current',dict(studio=db.name+'-pg-keys',realtime=db.name+'-realtime-keys'))
    require(names==expected)
    passwords = {db.password(name) for name in names.values()}
    require(len(passwords)==1)
    password = passwords.pop()
    verifier = db.verifier()
    require(matches(verifier,password))
    return names,ids,password,verifier


def rollback(db, job, journal):
    old = db.password(job['prior']['studio'])
    current = db.verifier()
    if not matches(current,old):
        require(matches(current,db.password(job['next'])))
        db.replace(current,old)
    db.switch(job,reverse=True)
    journal.write(dict(job,status='rolled-back',current=job['prior']))


def rotate(db, job, journal):
    require(db.writer['system']==job['system'])
    if job['status']=='pending':
        rollback(db,job,journal)
        return
    try:
        names,ids,_,verifier = active(db,job)
        target = db.stage(job['operationId'][9:])
        password = db.password(target)
    except Exception:
        journal.write(dict(job,status='failed'))
        raise
    pending = dict(job,prior=names,uids=ids,next=target,status='pending')
    journal.write(pending)
    try:
        db.replace(verifier,password)
        db.switch(pending)
        require(matches(db.verifier(),password))
    except Exception:
        rollback(db,pending,journal)
        raise
    journal.write(dict(pending,status='applied',current={k:target for k in names}))


class Rotation:
    def __init__(self, binding, state, history, config):
        import release
        self.binding = dict(project='ha.k3s-'+binding['operation'],application=binding['name'],
                            cluster=binding['cluster'],namespace=binding['namespace'])
        self.state,self.history = state,history
        self.call = release.kubectl(config,binding['namespace'])
        self.lock = threading.Lock()

    def execute(self, req=None):
        import checkpoint
        with checkpoint.locked(self.state,reader_journal=True,blocking=req is None) as source, checkpoint.locked(self.history) as journal:
            r = source.read()
            require(self.binding==dict(project='ha.k3s-'+r['operation'],cluster=r['identity']['cluster'],
                                        namespace=r['namespace'],application=r['name']))
            require(not r.get('migration') and r.get('evolution',{}).get('phase') in (None,'cancelled'))
            job = journal.read() or {}
            require(not job or job['binding']==self.binding)
            db = Database(self.call,r)
            if job:
                require(db.writer['system']==job['system'])
            if req is None:
                if job.get('status') in ('queued','pending'):
                    rotate(db,job,journal)
                return
            require(job.get('status') not in ('queued','pending'))
            if req['action']=='readKey':
                return dict(secret=active(db,job)[2].decode())
            active(db,job)
            token='database-'+secrets.token_hex(12)
            journal.write(dict(job,operationId=token,status='queued',binding=self.binding,system=db.writer['system']))
            threading.Thread(target=self.complete).start()
            return dict(operationId=token)

    def complete(self):
        with self.lock:
            try:
                self.execute()
            except Exception:
                print('Database rotation incomplete. Inspect the private journal.',file=sys.stderr,flush=True)

    def handle(self,req):
        validate(self.binding,req)
        require(self.lock.acquire(blocking=False))
        try:
            return self.execute(req)
        finally:
            self.lock.release()


def main():
    parser = argparse.ArgumentParser(allow_abbrev=False)
    for key in ('binding','state','history','socket','kubeconfig'):
        parser.add_argument('--'+key,type=Path,required=True)
    parser.add_argument('--group',required=True)
    args = parser.parse_args()
    os.umask(0o077)
    root=args.socket.parent
    require(root.resolve()==root and root.stat().st_uid==os.geteuid() and not root.stat().st_mode & 0o022)
    import v3_manager_backup
    with (root/'rotation.lock').open('a') as lock:
        fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        svc=Rotation(json.loads(args.binding.read_text()),args.state,args.history,str(args.kubeconfig))
        if args.socket.exists():
            require(stat.S_ISSOCK(args.socket.lstat().st_mode))
            args.socket.unlink()
        with socketserver.UnixStreamServer(str(args.socket),v3_manager_backup.Handler) as server:
            server.backups=svc
            os.chown(args.socket,-1,grp.getgrnam(args.group).gr_gid)
            os.chmod(args.socket,0o660)
            svc.execute()
            server.serve_forever()


if __name__=='__main__':
    main()
