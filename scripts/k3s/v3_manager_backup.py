"""Bridge a single project's Manager backup history to the V3 recovery catalog."""
import argparse
import datetime
import fcntl
import grp
import hashlib
import json
import os
from pathlib import Path
import re
import socket
import socketserver
import stat
import sys
import threading
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
FIELDS = ('project', 'application', 'namespace', 'cluster')
ACTIONS = ('history', 'backup', 'loginReport', 'joint', 'jointRestore')


def require(ok):
    if not ok:
        raise ValueError('invalid V3 backup request or binding')


def validate(cfg,req):
    action = req.get("action")
    fields = set(FIELDS) | {"action"}
    if action=="jointRestore":
        fields.add("point")
        require(isinstance(req.get("point"),str) and re.fullmatch("[a-f0-9]{32}",req["point"]))
    require(action in ACTIONS and set(req)==fields and all(req[k]==cfg[k] for k in FIELDS))


def operation(cfg, req):
    """Unprivileged project worker entry point. No host paths come from HTTP."""
    validate(cfg,req)
    path = Path(cfg['backupSocket'])
    require(path.is_absolute() and path.resolve() == path)
    with socket.socket(socket.AF_UNIX) as conn:
        conn.settimeout(20)
        conn.connect(str(path))
        conn.sendall(json.dumps(req).encode()+b'\n')
        with conn.makefile('rb') as f:
            line = f.readline(128 << 10)
        require(line.endswith(b'\n'))
        reply = json.loads(line)
        require(reply.pop('project') == req['project'] and not reply.get('error'))
        if req["action"]=="history":
            require({"jobs","backupDisabled"}<=reply.keys()<={"jobs","backupDisabled","jointEnabled","jointRestoreEnabled","drill"})
        else:
            require(set(reply)==({"loginReport"} if req["action"]=="loginReport" else {"operationId"}))
        return reply


def now():
    return datetime.datetime.now(datetime.timezone.utc).isoformat().replace('+00:00','Z')


def latest_drill(repo,identity):
    import v3_archive
    import v3_joint_assets as assets
    import v3_recovery
    from compute import unique
    directory=repo/"drills"
    if not directory.exists():
        return None
    v3_archive._private(directory,True)
    latest=None
    for path in directory.iterdir():
        if not re.fullmatch("[0-9a-f]{32}",path.name):
            continue
        v3_archive._private(path,True)
        doc=json.loads(assets.private(path/"report.json").read_bytes(),object_pairs_hook=unique)
        require(doc["identity"]==identity and doc["operation"]==path.name
                and doc["status"] in ("VERIFIED","RUNNING","FAILED"))
        if latest is None or v3_recovery.utc(doc["startedAt"])>v3_recovery.utc(latest["startedAt"]):
            latest=doc
    if not latest:
        return None
    info=dict(status=latest["status"],startedAt=latest["startedAt"])
    if latest["status"]=="VERIFIED":
        for field in ("rpoSeconds","rtoSeconds"):
            require(type(latest[field]) in (float,int) and 0<=latest[field]<1e10)
            info[field]=round(latest[field],3)
        require(type(latest["withinObjectives"]) is bool)
        info.update(verifiedAt=latest["verifiedAt"],withinObjectives=latest["withinObjectives"])
    return info


class Backups:
    def __init__(self, binding, state, repo, kubeconfig=None, joint_profile=None):
        self.binding = dict(project='ha.k3s-'+binding['operation'], cluster=binding['cluster'],
                            namespace=binding['namespace'], application=binding['name'])
        self.state, self.repo, self.kubeconfig = state, repo, kubeconfig
        require(state.resolve()==state and repo.resolve()==repo and repo!=state
                and state not in repo.parents and repo not in state.parents)
        self.lock = threading.Lock()
        self.journal = repo / 'manager-history'
        self.thread = None
        import checkpoint
        import v3_recovery as recovery
        self.identity = recovery.bind(self.record())
        self.joint = None
        if joint_profile:
            from v3_manager_joint import Policy
            self.joint = Policy(self,joint_profile)
        history = checkpoint.snapshot(self.journal) if self.journal.exists() else None
        if history:
            require(history['identity']==self.identity)
        self.jobs = history['jobs'] if history else []
        # A crash cannot imply success. A committed archive remains visible via the catalog.
        for item in self.jobs:
            if item['status']=='RUNNING':
                item.update(status='FAILED',finishedAt=now())
        if kubeconfig and history:
            self.persist()

    def record(self):
        import v3_recovery as recovery
        import v3_archive
        v3_archive._private(self.repo,True)
        r = recovery.snapshot(self.state)
        require(self.binding == dict(project='ha.k3s-'+r['operation'], cluster=r['identity']['cluster'],
                                     namespace=r['namespace'], application=r['name']))
        if hasattr(self,'identity'):
            require(recovery.bind(r)==self.identity)
        return r

    def persist(self):
        import checkpoint
        with checkpoint.locked(self.journal) as journal:
            journal.write(dict(identity=self.identity,jobs=self.jobs))

    def history(self, r):
        import v3_recovery as recovery
        known = {j['backupId']:j for j in self.jobs if 'backupId' in j}
        rows = [dict(j) for j in self.jobs if 'backupId' not in j]
        included = set()
        if self.joint:
            for row in rows:
                if row.get("scope")=="joint" and row["status"]=="SUCCEEDED":
                    try:
                        proof = self.joint.point(row["point"])
                        require(row["point"]==row["operationId"] and row["verified"] is True
                                and all(proof[k]==row[k] for k in ("target","objects")))
                        included.add(proof["ref"])
                    except (OSError,ValueError,KeyError):
                        row.update(status="FAILED",verified=False,failure="Joint receipt or archive unavailable.")
        for folder in self.repo.glob('set-*'):
            if not (folder/'catalog'/'checkpoint.json').exists():
                continue
            item = recovery.catalog(self.repo,r,folder.name)
            ref = item['ref']
            start,end = item['start'],item['end']
            recovery.utc(start)
            if end:
                require(recovery.utc(end)>recovery.utc(start))
            prior = known.pop(ref,None)
            if not prior and ref in included:
                # The base is a component of the joint job, not another request.
                continue
            # A saved, sealed set is not proof of a completed verification.
            sealed = bool(end and item.get('archive',{}).get('segments',0)>0)
            if prior:
                row = dict(prior)
                if not sealed or not (folder/'base.tar.gz').is_file() or not (folder/'archive.json').is_file():
                    row.update(verified=False,status='FAILED')
                rows.append(row)
            else:
                rows.append(dict(operationId=hashlib.sha256(ref.encode()).hexdigest()[:32],backupId=ref,
                                 createdAt=start,finishedAt=end or start,verified=False,
                                 status='SUCCEEDED' if sealed else 'FAILED'))
        rows.extend(dict(j,status='FAILED',verified=False) for j in known.values())
        rows.sort(key=lambda j: (j['status']=='RUNNING', recovery.utc(j['createdAt'])),reverse=True)
        report = dict(backupDisabled=not self.kubeconfig,jobs=rows[:50])
        if self.joint:
            report.update(jointEnabled=True,jointRestoreEnabled=bool(self.joint.target))
            drill=latest_drill(self.repo,self.identity)
            if drill:
                report["drill"]=drill
        return report

    def complete_joint(self,job):
        import checkpoint
        import release
        result = dict(status="FAILED",verified=False)
        try:
            with checkpoint.runtime_reader(self.state):
                r = self.record()
                call = release.kubectl(self.kubeconfig,r["namespace"])
                import v3_joint
                observation = v3_joint.SourceGuard(call,self.state,r)
                details = self.joint.run(call,r,job,observation=observation)
                observation.check()
                result.update(details,status="SUCCEEDED",verified=True)
        except Exception:
            # Never include subprocess output, keys or archive contents in HTTP history.
            phase = getattr(self.joint,"phase","identity validation")
            result["failure"] = "Joint operation stopped during "+phase+". Keep any partial output isolated."
        with self.lock:
            job.update(result,finishedAt=now())
            self.persist()

    def complete(self, job):
        import checkpoint
        import v3_recovery as recovery
        import v3_archive
        import release
        result = dict(status='FAILED',verified=False)
        try:
            with checkpoint.runtime_reader(self.state), recovery.lock(self.repo):
                r = self.record()
                call = release.kubectl(self.kubeconfig,r['namespace'])
                import v3_joint
                observation = v3_joint.SourceGuard(call,self.state,r)
                observation.check()
                item = recovery.create(call,r,self.repo)
                ref = item['ref']
                require(recovery.catalog(self.repo,r,ref)==item and item['end'])
                proof = v3_archive.verify(self.repo/ref,item['meta'])
                require(proof==item['archive'] and proof['segments']>0)
                self.record()
                observation.check()
                result.update(backupId=ref,status='SUCCEEDED',verified=True)
        except Exception:
            # Never expose credentials, command output, filesystem paths or PostgreSQL diagnostics.
            pass
        with self.lock:
            job.update(result,finishedAt=now())
            self.persist()

    def login_report(self, r):
        """Only aggregate counts from the verified writer. No caller-provided SQL."""
        import core_pg
        import release
        import v3_recovery as recovery
        require(self.kubeconfig)
        path = Path(__file__).resolve().with_name('social-audit.sql')
        if not path.exists():
            path = path.parents[2]/'internal/contracts/social-audit.sql'
        sql = path.read_bytes()
        require(hashlib.sha256(sql).hexdigest() == 'f8c2c636b94cac391dc12663b0a45a08e163a61e88d9aee2fc7758003d83f530')
        call = release.kubectl(self.kubeconfig,r['namespace'])
        writer = recovery.source(call,r)['database']['failover']['primary']
        query = ("BEGIN READ ONLY; SET LOCAL statement_timeout='5s'; "
                 "SELECT coalesce(json_agg(report),'[]'::json) FROM (" +
                 sql.decode().strip().removesuffix(';') + ") report HAVING NOT pg_is_in_recovery(); COMMIT;")
        rows = json.loads(core_pg.sql(call,writer,'supabase_admin',query))
        require(isinstance(rows,list) and len(rows)<=31*6)
        for row in rows:
            require(set(row)=={'day_utc','provider','logins','unique_users','recorded_links','recorded_unlinks'})
            require(re.fullmatch('custom:(wechat|weibo|alipay|taobao|douyin|tiktok)',row['provider']))
            datetime.date.fromisoformat(row['day_utc'])
            require(all(type(row[k]) is int and row[k]>=0 for k in row.keys()-{'day_utc','provider'}))
        return dict(loginReport=dict(days=rows))

    def handle(self, req):
        validate(self.binding,req)
        with self.lock:
            r = self.record()
            if req['action']=='loginReport':
                return self.login_report(r)
            if req['action']=='history':
                return self.history(r)
            require(self.kubeconfig and not any(j['status']=='RUNNING' for j in self.jobs))
            job = dict(operationId=uuid.uuid4().hex,status='RUNNING',createdAt=now(),verified=False)
            target = self.complete
            if req["action"] in ("joint","jointRestore"):
                require(self.joint)
                if req["action"]=="jointRestore":
                    require(self.joint.target)
                    self.joint.point(req["point"])
                job.update(scope=req["action"],point=req.get("point",job["operationId"]))
                target = self.complete_joint
            self.jobs = [job]+self.jobs[:49]
            self.persist()
            self.thread = threading.Thread(target=target,args=(job,))
            self.thread.start()
            return dict(operationId=job['operationId'])


class Handler(socketserver.StreamRequestHandler):
    timeout=5

    def handle(self):
        try:
            line = self.rfile.readline(4097)
            require(len(line)<=4096 and line.endswith(b'\n'))
            svc = self.server.backups
            from compute import unique
            reply = dict(project=svc.binding['project'], **svc.handle(json.loads(line,object_pairs_hook=unique)))
        except Exception:
            reply = dict(error='unavailable')
        self.wfile.write(json.dumps(reply).encode()+b'\n')


def main():
    p = argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    for k in ('binding','state','repo','socket'):
        p.add_argument('--'+k,type=Path,required=True)
    p.add_argument('--group',required=True)
    p.add_argument('--allow-backup',action='store_true')
    p.add_argument('--kubeconfig')
    p.add_argument('--joint-profile',type=Path)
    p.add_argument('--register-joint-receipt',type=Path)
    a = p.parse_args()
    require(a.allow_backup == bool(a.kubeconfig) and (not a.kubeconfig or Path(a.kubeconfig).is_absolute()))
    os.umask(0o077)
    parent = a.socket.parent
    require(parent.resolve()==parent and parent.stat().st_uid==os.geteuid() and not parent.stat().st_mode & 0o022)
    with (parent/'backup.lock').open('a') as lock:
        fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        svc = Backups(json.loads(a.binding.read_text()),a.state,a.repo,a.kubeconfig,a.joint_profile)
        if a.register_joint_receipt:
            import release
            require(svc.joint)
            r = svc.record()
            try:
                job = svc.joint.import_receipt(release.kubectl(a.kubeconfig,r["namespace"]),r,a.register_joint_receipt)
                job.update(createdAt=now(),finishedAt=now())
                svc.jobs = [job]+svc.jobs[:49]
                svc.persist()
            except Exception:
                raise SystemExit("Joint receipt registration failed. Verify the original archive and binding.") from None
            return
        if a.socket.exists():
            require(stat.S_ISSOCK(a.socket.lstat().st_mode))
            a.socket.unlink()
        with socketserver.UnixStreamServer(str(a.socket),Handler) as server:
            server.backups = svc
            os.chown(a.socket,-1,grp.getgrnam(a.group).gr_gid)
            a.socket.chmod(0o660)
            server.serve_forever()


if __name__=='__main__':
    main()
