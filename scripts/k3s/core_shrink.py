"""Explicit maintenance-window migration from three managed K3s servers back to A."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import stat
import subprocess
import sys
import time

sys.path.insert(0,str(Path(__file__).resolve().parent))
import compute
from compute import require, pin
import core_failover
import core_fence
import core_members as members
import core_pg as ha
import cores
import elastic_pg as pg


def trusted(path):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_uid==os.geteuid() and not info.st_mode & 0o022,
            "expected trusted local file")
    return path


def probe(path, request):
    """Site-specific backup restore and public entrypoint probes run without a shell."""
    request = dict(request,nonce=secrets.token_hex(16))
    try:
        result = subprocess.run([str(trusted(path).absolute())],input=json.dumps(request).encode(),
            stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,check=True,timeout=300)
        answer = json.loads(result.stdout,object_pairs_hook=compute.unique)
    except (OSError,ValueError,subprocess.SubprocessError):
        raise ValueError("restore or application probe failed") from None
    require(answer.get("nonce")==request["nonce"] and
            all(answer.get(k) is True for k in request["checks"]), "incomplete recovery checks")


def social_gate(record,path,call):
    if not record["database"].get("services",{}).get("site"):
        return
    require(path, "third-party login requires the completed social-resize single ledger")
    state = compute.checkpoint.snapshot(path)
    require(state and state.get("completed")=="single" and state.get("pending") is None and
            state["cluster"]==record["cluster"] and state["operation"]==record["operation"] and
            state["anchor"]==list(pin(record["database"]["node"])), "login layer is not bound to A")
    expected = {"deployment/oauth-gateway":1,"deployment/oauth-gateway-b":0,"deployment/social-manager":1}
    require(expected.keys()<=state["ids"].keys(), "missing login binding")
    for ref,identity in state["ids"].items():
        obj = json.loads(call("get",ref,"-o","json"))
        current = obj["metadata"]["uid"]
        if ref.startswith("secret/"):
            current += ":"+hashlib.sha256(json.dumps(obj["data"],sort_keys=True).encode()).hexdigest()
        require(current==identity and not obj["metadata"].get("deletionTimestamp"), "login resource replaced")
        if ref in expected:
            require(obj["spec"]["replicas"]==expected[ref], "unexpected login replica count")


def fingerprint(path):
    digest = hashlib.sha256()
    with trusted(path).open("rb") as f:
        for chunk in iter(lambda:f.read(1024*1024),b""):
            digest.update(chunk)
        require(f.tell()>0, "empty recovery artifact")
    return digest.hexdigest()


class Shrink:
    def __init__(self,pool,journal,plan,clouds,run,check,backup):
        self.pool,self.journal,self.clouds,self.run,self.check = pool,journal,clouds,run,check
        self.call,self.data,self.anchor = pool.call,pool.data,pool.cfg["anchor"]
        self.record = journal.read()
        self.db = self.record["database"]
        self.s = self.db.get("shrink")
        self.backup = backup
        self.build = self.data.get("coreBuild",{})
        if self.s and self.s["phase"]=="commit" and not self.build:
            require(self.data.get("lastShrink")==self.s["id"],"incomplete retirement records")
            return
        require(self.data["paused"] and not self.data["pending"] and not self.data["workers"] and
                not pool.cfg["workers"] and self.build.get("complete") and len(clouds)==2 and
                self.build["digest"]==hashlib.sha256(json.dumps(plan,sort_keys=True).encode()).hexdigest(),
                "requires original core plan and empty paused compute pool")
        self.targets = self.build["members"]
        identity = self.db["replication"]["identity"]
        require(self.record["cluster"]==pool.cfg["cluster"] and pin(self.db["node"])==pin(self.anchor)
                and identity["pool"]==self.data["operation"] and self.record["name"]==pool.app
                and self.record["namespace"]==pool.ns and len(self.targets)==2 and
                sorted(map(pin,self.targets))==sorted(map(pin,self.data["cores"]))==sorted(map(pin,identity["cores"]))
                and len({m["id"] for m in self.targets})==2
                and all(len({n[k] for n in [self.anchor,*self.targets]})==3 for k in ("name","uid","ip")),
                "core identity mismatch or attempted anchor retirement")
        require(not self.db.get("supabase") or (self.record.get("project") and self.db["services"].get("shared")),
                "requires a bound Supabase project and shared storage")
        self.ctl = core_failover.Controller(self.call,self.record,journal,shrinking=True)
        if self.s:
            require(self.s["backup"]==backup and self.s["targets"]==self.targets and
                    self.data.get("shrinking",self.s["id"])==self.s["id"], "retirement binding changed")

    def save(self,phase,**updates):
        self.s.update(phase=phase,**updates)
        self.journal.write(self.record)
        return phase

    def verify(self,stage):
        checks = ["restore","capacity","maintenance","entrypoint","data","manager"]
        if self.db.get("supabase"):
            checks += ["refresh","identities","objects","realtime"]
            if self.ctl.apps.get("site"):
                checks += ["oauth","gateway"]
        self.check(dict(stage=stage,cluster=self.record["cluster"],project=self.pool.app,
                        system=self.ctl.system,backup=self.backup,checks=checks))

    def api(self):
        require(self.call("get","--raw=/readyz").strip()==b"ok" and
                self.ctl.get("namespace/kube-system")["metadata"]["uid"]==self.record["cluster"],
                "control plane unavailable or replaced")

    def start(self):
        c = self.ctl
        require(not self.data.get("shrinking") and c.s["phase"]=="watch", "failover or retirement in progress")
        self.pool.check_cores({n["name"]:n for n in compute.nodes.discover(self.call)},self.targets)
        c.guard()
        c.observe()
        require(c.s.get("armed") and not c.s["failures"], "unverified synchronous state")
        for cloud,node in zip(self.clouds,self.targets):
            cloud.confirm(node)
        etcd = members.membership(self.run,self.anchor)
        members.validate_members(etcd,[self.anchor,*self.targets],etcd)
        self.verify("prepare")
        self.s = self.db["shrink"] = dict(id=secrets.token_hex(16),targets=self.targets,backup=self.backup,
                                          etcd=etcd,remaining=2)
        return self.save("freeze")

    def tick(self):
        if self.s and self.s["phase"]=="commit":
            return self.commit()
        self.api()
        if not self.s:
            return self.start()
        phase = self.s["phase"]
        if phase=="freeze":
            self.data["shrinking"]=self.s["id"]
            self.pool.event("core-shrink-start",self.anchor,time.time())
            return self.save("home")
        require(self.data.get("shrinking")==self.s["id"],"pool changed while retiring")
        return dict(home=self.home,local=self.local,route=self.route,cordon=self.cordon,
                    remove=self.remove,stop=self.stop,release=self.release)[phase]()

    def home(self):
        c = self.ctl
        c.guard()
        if c.s["phase"]=="watch":
            if not self.s.get("moving") or pin(c.s["anchor"])==pin(self.anchor):
                c.observe()
                require(c.s["armed"] and not c.s["failures"],"synchronous primary unavailable")
            if pin(c.s["anchor"])==pin(self.anchor):
                self.verify("home")
                return self.save("local",path=c.s["path"],generation=c.s["generation"])
            if not self.s.get("moving"):
                self.save("home",moving=True)
            # Journal intent before the first stop. On retry avoid sampling a stopped writer.
            c.stop(c.old,c.s["uid"])
            c.save(phase="fence")
        elif c.s["phase"]=="elect":
            index, = [i for i,n in enumerate(c.s["followers"]) if pin(n)==pin(self.anchor)]
            c.elect(c.old+("-b","-c")[index])
        else:
            require(c.s["phase"] in ("fence","promote","rebuild","replicate","route"),"unexpected failover")
            c.tick()
        return "home"

    def local(self):
        c = self.ctl
        c.guard()
        require(pin(c.s["anchor"])==pin(self.anchor) and self.s["path"]==c.s["path"],"writer not home")
        # The original Deployment on A has no command-line synchronous override.
        # Persist local durability before restarting it against the promoted data directory.
        if not self.s.get("configured"):
            sql = lambda q:c.sql(c.old,q)
            require(sql("SELECT system_identifier FROM pg_control_system() WHERE NOT pg_is_in_recovery()")==c.system
                    and sql("SHOW fsync")=="on" and sql("SHOW synchronous_commit") in ("on","remote_apply"),
                    "unsafe primary")
            sql("ALTER SYSTEM SET synchronous_standby_names = ''")
            sql("SELECT pg_reload_conf()")
            sql("ALTER ROLE sbi_stream NOLOGIN")
            self.save("local",configured=True)
        for name,uid in c.s["armed"]["uids"].items():
            c.stop(name,uid)
        if c.old!=c.base:
            c.stop(c.old,c.s["uid"])
            obj = c.owned("deployment/"+c.base)
            pod = obj["spec"]["template"]["spec"]
            require(obj["metadata"]["uid"]==self.db["replication"]["identity"]["deployment"] and
                    pod["nodeName"]==self.anchor["name"] and pod["volumes"][0]["name"]=="data" and
                    (obj["spec"]["replicas"]==0 or pod["volumes"][0]["hostPath"]["path"]==self.s["path"]),
                    "original writer deployment changed")
            if obj["spec"]["replicas"]==0:
                self.patch("deployment/"+c.base,obj,[("/spec/template/spec/volumes/0/hostPath/path",self.s["path"]),
                                                       ("/spec/replicas",1)])
        return self.save("route")

    def patch(self,ref,obj,changes):
        ops=[dict(op="test",path="/metadata/resourceVersion",value=obj["metadata"]["resourceVersion"])]
        ops += [dict(op="replace",path=path,value=value) for path,value in changes]
        self.call("patch",ref,"--type=json","-p",json.dumps(ops))

    def healthy(self):
        c = self.ctl
        node = compute.nodes._node(c.get("node/"+self.anchor["name"]))
        require(node["schedulable"] and node["control"] and pin(node)==pin(self.anchor),"A unavailable")
        obj = c.owned("deployment/"+c.base)
        require(obj["metadata"]["uid"]==self.db["replication"]["identity"]["deployment"] and
                obj["spec"]["template"]["spec"]["volumes"][0]["hostPath"]["path"]==self.s["path"] and
                c.owned("secret/"+c.base+"-keys")["metadata"]["uid"]==self.db["uid"],"anchor identity changed")
        if c.apps.get("shared"):
            require(c.owned("secret/"+self.pool.app+"-s3")["metadata"]["uid"]==self.db["s3UID"],"S3 binding changed")
        sql = c.sql(c.base,"""SELECT system_identifier FROM pg_control_system() WHERE NOT pg_is_in_recovery()
            AND current_setting('fsync')='on' AND current_setting('synchronous_commit') IN ('on','remote_apply')
            AND current_setting('synchronous_standby_names')='' AND NOT EXISTS (SELECT FROM pg_stat_replication)
            AND NOT EXISTS (SELECT FROM pg_roles WHERE rolname='sbi_stream' AND rolcanlogin)""")
        require(sql==c.system,"local durability not established")
        pods = json.loads(self.call("get","pods","-l","sbi-elastic-pg="+c.owner,"-o","json"))["items"]
        require(len(pods)==1 and pods[0]["spec"]["nodeName"]==self.anchor["name"] and
                compute.nodes.topology._ready(pods[0]),"single writer not ready")
        for name in [c.base,*[self.pool.app+"-"+r for r in c.roles]]:
            endpoints = c.get("endpoints/"+name)
            require([a["targetRef"]["uid"] for subset in endpoints.get("subsets",[]) for a in subset.get("addresses",[])]
                    ==[pods[0]["metadata"]["uid"]],"entrypoint not on A")

    def route(self):
        c = self.ctl
        self.call("rollout","status","deployment/"+c.base,"--timeout=180s")
        desired = {"sbi-elastic-pg":c.owner}
        for name in [c.base,*[self.pool.app+"-"+r for r in c.roles]]:
            ref = "service/"+name
            obj = c.owned(ref)
            if obj["spec"]["selector"]!=desired:
                require(obj["spec"]["selector"]==c.s["selector"],"unexpected service selector")
                self.patch(ref,obj,[("/spec/selector",desired)])
        def ready():
            try:
                self.healthy()
                return True
            except ValueError:
                return False
        ha.wait(ready)
        self.verify("local")
        # Retire only the two original scaled-down receiver definitions. No data is removed.
        for name in (c.base+"-b",c.base+"-c"):
            ref = "deployment/"+name
            if self.call("get",ref,"--ignore-not-found","-o","name").strip():
                dep = c.owned(ref)
                require(dep["spec"]["replicas"]==0 and
                        dep["spec"]["selector"]["matchLabels"]=={"sbi-standby":name},"standby still running")
                members.remove_object(self.call,dep,"/apis/apps/v1/namespaces/"+self.pool.ns+"/deployments/"+name)
        return self.save("cordon")

    def voters(self,count):
        active = [self.anchor,*self.targets[:count]]
        members.validate_members(self.s["etcd"],active,members.membership(self.run,self.anchor))
        inventory = {n["name"]:n for n in compute.nodes.discover(self.call)}
        for n in active:
            node = inventory[n["name"]]
            require(node["control"] and node["ready"] and pin(node)==pin(n),"missing voter")
        return inventory

    def target(self):
        index = self.s["remaining"]-1
        require(index in (0,1),"no active retirement slot")
        return self.targets[index], self.clouds[index]

    def cordon(self):
        node,cloud = self.target()
        self.healthy()
        self.voters(self.s["remaining"])
        cloud.confirm(node)
        obj = self.ctl.get("node/"+node["name"])
        require(pin(compute.nodes._node(obj))==pin(node),"wrong target")
        if not compute.nodes._marked(obj,self.s["id"]):
            compute.nodes._set(self.call,obj,self.s["id"],True)
        return self.save("remove")

    def remove(self):
        n = self.s["remaining"]
        node,cloud = self.target()
        self.healthy()
        live = members.membership(self.run,self.anchor)
        if node["ip"] in live["peers"]:
            self.voters(n)
            cloud.confirm(node)
            obj = self.ctl.get("node/"+node["name"])
            require(pin(compute.nodes._node(obj))==pin(node) and compute.nodes._marked(obj,self.s["id"]),
                    "unverified cordon")
            members.drained(self.call,obj,self.ctl.owner,self.pool.ns)
            self.verify("remove")
            self.save("remove",retiring=node["uid"])
            self.run(self.anchor,["member","remove",self.s["etcd"]["peers"][node["ip"]]],members.ETCD)
        require(self.s.get("retiring")==node["uid"],"membership changed before removal was authorized")
        self.voters(n-1)
        return self.save("stop")

    def stop(self):
        node,cloud = self.target()
        self.voters(self.s["remaining"]-1)
        cloud.confirm(node)
        obj = self.call("get","node/"+node["name"],"--ignore-not-found","-o","json")
        if obj:
            obj = json.loads(obj)
            require(pin(compute.nodes._node(obj))==pin(node) and compute.nodes._marked(obj,self.s["id"]),
                    "node replaced before stop")
            members.drained(self.call,obj,self.ctl.owner,self.pool.ns)
        require(self.run(node,[node["ip"]],members.STOP).strip()==b"stopped","K3s not stopped")
        ref = "node/"+node["name"]
        if self.call("get",ref,"--ignore-not-found","-o","name").strip():
            obj = self.ctl.get(ref)
            require(pin(compute.nodes._node(obj))==pin(node) and compute.nodes._marked(obj,self.s["id"]),
                    "node replaced after retirement")
            members.remove_object(self.call,obj,"/api/v1/nodes/"+node["name"])
        return self.save("release")

    def release(self):
        n = self.s["remaining"]
        node,cloud = self.target()
        self.healthy()
        inventory = self.voters(n-1)
        require(len(inventory)==n and all(not any(node[k]==other[k] for k in ("name","ip","uid"))
                                         for other in inventory.values()), "retiring core still present")
        self.verify("release")
        if not cloud.retire(node):
            return "release"
        self.pool.event("core-retired",node,time.time())
        return self.save("cordon" if n==2 else "commit",remaining=n-1)

    def commit(self):
        if self.build:
            self.api()
            self.healthy()
            require(len(self.voters(0))==1,"expected single anchor")
            self.verify("single")
            self.data.pop("cores")
            self.data.pop("coreBuild")
            self.data.pop("shrinking")
            self.data.update(lastShrink=self.s["id"],revision=self.data.get("revision",0)+1)
            self.pool.event("single-anchor-verified",self.anchor,time.time())
        rep = self.db.pop("replication")
        self.db["single"] = dict(generation=self.s["generation"],path=self.s["path"],system=rep["identity"]["system"],
                                 credentials={k:rep[k] for k in ("uid","salt")},backup=self.s["backup"])
        self.db.pop("failover")
        self.db.pop("shrink")
        self.journal.write(self.record)
        return "complete"


def main():
    p = argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    for field in ("policy","plan","state","host-state","management","probe","backup"):
        p.add_argument("--"+field,required=True,type=Path)
    for field in ("kubeconfig","authorize-single","authorize-release"):
        p.add_argument("--"+field,required=True)
    p.add_argument("--social-state",type=Path)
    a = p.parse_args()
    cfg,plan = [json.loads(trusted(x).read_text(),object_pairs_hook=compute.unique) for x in (a.policy,a.plan)]
    compute.validate(cfg)
    require(a.authorize_single==cfg["cluster"],"explicit loss of HA acknowledgement required")
    cores.prepare(cfg,plan)
    clouds = [members.Retirement(spec,cfg["cluster"],i) for i,spec in enumerate(plan["servers"])]
    run = core_fence.management(a.management)
    backup = fingerprint(a.backup)
    with compute.checkpoint.locked(a.host_state) as journal, compute.checkpoint.locked(a.state) as state:
        record = journal.read()
        require(record["cluster"]==cfg["cluster"] and state.read(),"cluster mismatch")
        call = compute.release.kubectl(a.kubeconfig,record["namespace"])
        pool = compute.Pool(call,state,cfg,record["namespace"],record["name"])
        pool.claim(compute.release.kubectl(a.kubeconfig,"kube-system"))
        def verify(req):
            social_gate(record,a.social_state,call)
            probe(a.probe,req)
        for _ in range(200):
            targets = pool.data.get("coreBuild",{}).get("members") or journal.read()["database"]["shrink"]["targets"]
            require(a.authorize_release==",".join(m["id"] for m in targets),"explicit managed instance IDs required")
            phase = Shrink(pool,journal,plan,clouds,run,verify,backup).tick()
            print(phase,flush=True)
            if phase=="complete":
                return
            if phase=="release":
                time.sleep(5)
        raise ValueError("timed out; resume with the same inputs")


if __name__=="__main__":
    os.umask(0o077)
    try:
        main()
    except (ValueError,KeyError,IndexError,TypeError,OSError) as exc:
        sys.exit("core shrink stopped: "+str(exc))
