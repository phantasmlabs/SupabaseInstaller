"""Reviewed V3 runtime targets and the interlock with writer elections / reader placement."""
import copy
import json
import secrets
import time

import checkpoint
import core_failover
import core_pg
import db_promote
import elastic_pg
import starter_controller
import v3_evolve
import v3_recovery
from compute import require


def active(root):
    return root["evolution"]["ha"] if root.get("evolution",{}).get("phase")=="complete" else root


def term(r):
    """Only WAL progress may advance between review and apply."""
    if r["identity"].get("single"):
        return None
    s=r["database"]["failover"]
    armed=s.get("armed")
    return {key:s[key] for key in ("primary","uid","serviceUID","selector","path","generation",
                                    "anchor","followers","receiverNames")} | {
        "armed":{k:v for k,v in armed.items() if k!="floor"} if armed else None}


def targets(call,r,initial_uid):
    db=r["database"]
    s=db["failover"]
    pin=db["replication"]["identity"]
    layout=r["identity"]
    base=r["name"]+"-pg"
    floor=elastic_pg.ROOT/r["operation"]
    v3_recovery.registered_receivers(r)
    require(db["uid"]==r["keysUID"] and db["node"]==layout["db"] and pin["deployment"]==initial_uid
            and pin["service"]==s["serviceUID"] and not db.get("shrink")
            and not s.get("failures") and not s.get("suspected") and not s.get("retiring")
            and not s.get("external") and s["phase"]=="watch" and type(s["generation"]) is int
            and s["generation"]>=0,"unstable database term")
    refs=s["receiverNames"]
    armed=s.get("armed")
    if s["generation"]==0:
        require(s["primary"]==base and s["uid"]==initial_uid and s["anchor"]==layout["db"]
                and s["selector"]=={"sbi-v3-database":r["operation"]} and s["path"]==str(floor),
                "initial writer moved")
        if "expansion" in r:
            require(r["expansion"]["refs"]==refs,"standby set changed")
            uids=r["expansion"]["uids"]
        else:
            require(refs==[base+"-b",base+"-c"],"unexpected native standby set")
            uids=r["receiverUIDs"]
    else:
        require(armed and s["primary"]==s["winner"] and s["anchor"]==s["leader"]
                and s["path"]==s["newPath"]==str(floor/s["primary"]) and s["nextReceivers"]==refs
                and s["selector"]=={"sbi-writer":s["primary"]} and s["followers"]==s["remaining"]
                and s["primary"] not in refs,"promoted writer or receiver set changed")
        uids=armed["uids"]
    require(set(uids)==set(refs) and len(set([s["uid"],*uids.values()]))==len(refs)+1,
            "incomplete receiver identities")
    if armed:
        require(armed["uids"]==uids and set(armed["started"])==set(refs) and armed["system"]==pin["system"],
                "controller sample conflicts with database")
    stream=v3_evolve._get(call,r,"secret/"+base+"-stream")
    require(stream["metadata"]["uid"]==db["replication"]["uid"] and stream["immutable"],"stream secret changed")
    result={}
    for key,ref,node in zip(("standby","standby2"),refs,s["followers"]):
        obj=v3_evolve._get(call,r,"deployment/"+ref)
        spec=obj["spec"]
        pod=spec["template"]["spec"]
        require(obj["metadata"]["uid"]==uids[ref] and pod["nodeName"]==node["name"]
                and pod["volumes"][0]["hostPath"]["path"]==str(floor/ref)
                and spec["selector"]["matchLabels"].get("sbi-standby")==ref
                and spec["selector"]["matchLabels"].get("sbi-writer")==ref,
                "standby storage or owner replaced")
        result[key]=obj
    return result


def barrier(call,r):
    """Wait for the configured one or two synchronous TLS streams in the current term."""
    s=r["database"]["failover"]
    sql=lambda query:core_pg.sql(call,s["primary"],"supabase_admin",query)
    system=r["database"]["replication"]["identity"]["system"]
    floor=sql("SELECT pg_current_wal_flush_lsn()")
    db_promote._lsn(floor)
    def ready():
        return core_pg.verify_receivers(call,sql,s["primary"],s["followers"],True,
                                        receivers=s["receiverNames"]) and all(
            core_pg.sql(call,ref,"supabase_admin",f"""SELECT pg_is_in_recovery()
                AND current_setting('fsync')='on' AND NOT pg_is_wal_replay_paused()
                AND system_identifier={system} AND pg_last_wal_replay_lsn()>='{floor}'
                FROM pg_control_system()""")=="t" for ref in s["receiverNames"])
    core_pg.wait(ready)
    v3_recovery.check_streams(call,r,sql)


class Sample:
    """A failed observation must never replace an armed production sample."""
    def write(self,record):
        self.record=record


def observe(call,r,*,restarted=()):
    before=r["database"]["failover"]
    old=before["armed"]
    probe=Sample()
    ctl=core_failover.Controller(call,copy.deepcopy(r),probe,transport=True if old.get("container") else None)
    ctl.guard()
    require(not ctl.offline,"writer unavailable")
    ctl.observe()
    live=probe.record["database"]["failover"]
    new=live.get("armed")
    require(new and live["phase"]=="watch" and not live.get("failures") and not live.get("suspected")
            and all(new[k]==old[k] for k in ("system","timeline","uids"))
            and set(new["started"])==set(old["started"])
            and bool(new["container"])==bool(old.get("container"))
            and db_promote._lsn(new["floor"])>=db_promote._lsn(old["floor"]),
            "changed writer, timeline or synchronous sample")
    require(all(name in restarted or new["started"][name]==at for name,at in old["started"].items())
            and (before["primary"] in restarted or new["container"]==old.get("container")),
            "database restarted outside the approved rollout")
    return new


class Lease:
    """The caller owns the directory lease, never a transferable cluster credential."""
    def __init__(self,call,journal,root):
        self.call,self.journal=call,journal
        self.epoch=journal.controller_pin()
        self.pair=None
        self.intent=None
        self.restarted=set()
        r=active(root)
        self.term=term(r)
        self.armed=self.term and self.term["armed"]
        self.pin=dict(epoch=self.epoch,term=self.term)
        if self.epoch or root.get("pairedController") or r["identity"].get("witness") or r["identity"].get("readers"):
            require(self.epoch and self.armed,"live, armed controller required")
        if self.armed:
            if not self.epoch:
                require(not self.armed.get("container") and r.get("lastMove",{}).get("phase")=="complete",
                        "automatic controller is not running")
            observe(call,r)
        if "pairedController" in root:
            pair=self.pair=starter_controller.Member(call,root["pairedController"],r["identity"]["db"]["name"])
            pair._load()
            state=pair.state
            heartbeat=int(pair.obj["metadata"]["annotations"][starter_controller.KEY+"-observed"])
            require(state["record"]==r and state["holder"] and state["term"]>0 and not state["busy"]
                    and "maintenance" not in state and -5<=time.time()-heartbeat<=60,
                    "controller changed or unavailable")
            self.pin.update(controller=root["pairedController"],holder=state["holder"],election=state["term"])

    def begin(self,root):
        require(not self.intent and not checkpoint.unresolved(root) and self.journal.read()==root,
                "concurrent runtime change")
        self.check()
        if not self.armed:
            return
        self.intent=dict(nonce=secrets.token_hex(16),binding=self.pin)
        root["runtimeMaintenance"]=self.intent
        self.journal.write(root)
        if self.pair:
            self.pair.reserve_runtime(self.intent["nonce"])
        self.check()

    def check(self):
        require(self.journal.controller_pin()==self.epoch,"controller changed")
        current=self.journal.read()
        require(term(active(current))==self.term and current.get("runtimeMaintenance")==self.intent,
                "writer term or maintenance receipt changed")
        if self.pair:
            member=self.pair
            old,rv=member.state,member.rv
            member._load()
            require(member.rv==rv and old==member.state,"controller CAS conflict")

    def finish(self):
        if not self.intent:
            return
        self.check()
        root=self.journal.read()
        require(root.get("runtimeRelease",{}).get("phase") in (None,"complete","reverted"),
                "unresolved service release")
        require(not root.get("runtimeScaling"),"unresolved autoscaler transition")
        r=active(root)
        v3_recovery.source(self.call,r)
        v3_recovery.verify_bound_writer(self.call,r)
        sample=observe(self.call,r,restarted=self.restarted)
        self.check()
        require(root==self.journal.read(),"journal changed during final verification")
        r["database"]["failover"]["armed"]=sample
        if self.pair:
            self.pair.resume_runtime(self.intent["nonce"],r)
        del root["runtimeMaintenance"]
        self.journal.write(root)
        self.intent=None


class Readers:
    """Pin both live and already scaled-down slots. Never create, retire or elect a read node."""
    def __init__(self,call,journal,r):
        import v3_reads
        self.path=journal.path/"readers"
        self.call=call
        self.r=r
        self.settings=v3_reads.policy(r["identity"]["readPolicy"])
        v3_reads.hba(r["identity"])
        self.pin=self.inventory()
        self.expected=self.pin["members"]
        self.address=self.pin["address"]
        self.withdrawn=False

    def inventory(self):
        import compute
        import elastic_host
        import v3_route
        r,call=self.r,self.call
        layout=r["identity"]
        state=checkpoint.snapshot(self.path)
        require(state and state["operation"]==r["operation"],"missing reader journal")
        nodes={n["name"]:n for n in compute.nodes.discover(call)}
        mapping={r["name"]+"-ro-"+str(i):n for i,n in enumerate(layout["readers"],1)}
        for node in mapping.values():
            live=nodes[node["name"]]
            require(live["ready"] and compute.pin(live)==compute.pin(node),"reader node identity changed")
        members={m["name"]:m for m in state["members"]}
        slots=state["slots"]
        require(len(members)==len(state["members"]) and set(members)<=set(slots)<=set(mapping)
                and len(set(slots.values()))==len(slots) and set(state["healthy"])==set(members)
                and all(m["node"]==mapping[name] and m["uid"]==slots[name] and m["phase"]=="active"
                        and m["generation"]==r["database"]["failover"]["generation"] for name,m in members.items()),
                "reader membership is changing")
        keys=v3_evolve._get(call,r,"secret/"+r["name"]+"-ro-keys")
        require(keys["immutable"] and keys["metadata"]["uid"]==r["readerKeysUID"],"reader credentials replaced")
        proxy=v3_evolve._get(call,r,"deployment/"+r["name"]+"-read")
        rest=v3_evolve._get(call,r,"service/"+r["name"]+"-rest")
        require(proxy["metadata"]["uid"]==r["readRouteUID"] and
                elastic_host.matches(proxy["spec"],v3_route.manifest(r,rest["spec"]["clusterIP"])),
                "read router changed")
        svc=v3_evolve._get(call,r,"service/"+r["name"]+"-pg")
        require(svc["metadata"]["uid"]==r["database"]["failover"]["serviceUID"]
                and svc["spec"]["selector"]==r["database"]["failover"]["selector"],"read source changed")
        return dict(members=members,slots=slots,nodes=mapping,address=svc["spec"]["clusterIP"],
                    route=proxy["metadata"]["generation"],keys=keys["metadata"]["uid"])

    def objects(self,*,admit=True):
        import elastic_host
        import v3_reads
        import v3_route
        require(self.inventory()==self.pin,"reader scope changed")
        call,r=self.call,self.r
        admitted={}
        result={}
        for index,(name,node) in enumerate(self.pin["nodes"].items(),1):
            if name not in self.pin["slots"]:
                require(not call("get","deployment/"+name,"--ignore-not-found","-o","name").strip(),
                        "unregistered reader")
                continue
            m=dict(name=name,node=node,uid=self.pin["slots"][name])
            obj=v3_evolve._get(call,r,"deployment/"+name)
            count=int(name in self.expected)
            source=dict(r,runtimePostgres=obj["spec"]["template"]["spec"]["containers"][0]["image"])
            spec=v3_reads.manifest(source,m,self.address)
            require(m["uid"]==obj["metadata"]["uid"] and
                    elastic_host.matches(obj["spec"],dict(spec,replicas=count)),"reader template changed")
            if count:
                uid=v3_reads._admit(call,source,m,self.address)
                require(uid,"reader pod identity not confirmed")
                admitted[name]=uid
            else:
                require(not json.loads(call("get","pods","-l","sbi-read="+name,"-o","json"))["items"],
                        "stopped reader still has a pod")
            result["reader"+str(index)]=obj
        if admitted and admit:
            check=v3_route.sample(call,r,admitted,self.settings["maxLagBytes"],publish=False)
            require(set(check["healthy"])==set(admitted),"reader is not caught up")
        self.admitted=admitted
        return result

    def drain(self):
        import v3_route
        self.objects()
        reply=v3_route.sample(self.call,self.r,{})
        require(reply["healthy"]==[],"failed to drain read routes")
        self.withdrawn=True

    def resume(self):
        import v3_route
        self.objects()
        reply=v3_route.sample(self.call,self.r,self.admitted,self.settings["maxLagBytes"])
        require(set(reply["healthy"])==set(self.expected),"failed to restore verified read routes")
        self.withdrawn=False
