"""Host-owned revision chain. Do not mutate the signed Installer receipt or project checkpoint."""
from contextlib import contextmanager
import fcntl
import hmac
import os
from pathlib import Path
import re
import secrets
import time

from installer_host import decode, digest, encode, need, publish, sync_dir, trusted

PINS = ("projection","assets","revision","functions")


def initialize(files):
    path = files.home/"changes"
    path.mkdir(mode=0o700)
    sync_dir(files.home)
    publish(files.home/"issuer",secrets.token_bytes(32))


def key(files):
    secret = trusted(files.home/"issuer",private=True).read_bytes()
    need(len(secret)==32,"invalid change issuer")
    return secret


def pins(scope):
    return {k:scope[k] for k in PINS}


def signature(secret,domain,data):
    return hmac.digest(secret,domain+b"\0"+encode(data),"sha256").hex()


def approval(secret,review,provided=None):
    now = int(time.time())
    issued = now if provided is None else int(provided[:10])
    proof = str(issued)+"."+signature(secret,b"worker-review-v1",[issued,review])
    need(provided is None or 0<=now-issued<=300 and hmac.compare_digest(proof,provided),
         "expired or changed Worker plan")
    return proof,issued+300


@contextmanager
def project_lock(path,*,protected=False):
    # Same inode as checkpoint.locked/runtime_reader or v3_recovery.lock.
    # Never create the target, clean interrupted files or change its record.
    path = trusted(Path(path),directory=True,private=True)
    fd = os.open(path,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
    try:
        fcntl.flock(fd,(fcntl.LOCK_SH if protected else fcntl.LOCK_EX)|fcntl.LOCK_NB)
        need(os.path.samestat(os.fstat(fd),path.lstat()) and not os.path.lexists(path/".checkpoint.tmp"),
             "unfinished or replaced project journal")
        # An idle watch now releases the directory between ticks. This Worker
        # has no authority over its controller term or maintenance interlock.
        need(os.path.lexists(path/"controller.lock")==protected,"unexpected project controller ownership")
        yield
    finally:
        os.close(fd)


def candidate_upgrade(review):
    return review["kind"]=="topology" and review.get("name")=="candidate-upgrade"


# BGS's approved 5 -> 3 pool transition, witnessed before the maintenance
# handoff. Bind the signed intent, both complete states and all evidence.
# This is a receipt reader only. It cannot authorize a new topology plan.
_BGS_PAIR_SEAL = "a42af57885e12fafa42c736cde90ebeaf5c616fd4346082cfad825924f8075ad"


def _paired_projection(before,after,review,evidence):
    return (review["name"]=="pair" and digest([review,before,after,evidence])==_BGS_PAIR_SEAL
            and review["references"][review["source"]]==evidence["source"])


def revision_matches(before,after,review,evidence):
    if review["kind"]=="topology":
        if candidate_upgrade(review):
            return candidate_matches(before,after,review,evidence)
        return (review["name"] in ("pair","single","election") and
                before["revision"]==after["revision"]==review["revision"]
                and before["functions"]==after["functions"]
                and (before["projection"]==after["projection"] or
                     _paired_projection(before,after,review,evidence))
                and before["assets"]!=after["assets"] and review["grant"]==evidence["grant"]
                and review["origin"]!=evidence["journal"] and evidence["target"]==digest(after))
    if review["kind"]!="placement":
        return after["revision"]==before["revision"]+1
    # A placement is an independently signed, host-only change. The business
    # configuration and function content revisions cannot change with it.
    return (review["name"] in ("rest","functions","auth","storage")
            and before["revision"]==after["revision"]==review["revision"]
            and before["functions"]==after["functions"] and before["assets"]!=after["assets"]
            and review["original"]!=review["target"]==evidence["target"]
            and review["grant"]==evidence["grant"] and len(review["seats"])==2
            and all(len({s[k] for s in review["seats"]})==2 for k in ("name","uid","ip")))


# Only the independently reviewed BGS predecessor and its original assets.
# The seal covers the pre-upgrade writer, volume, units, grant, recovery
# point, controller, source references and both reviewed candidate specs.
_BGS_RETURN = "154272abf6faa197017a14db8f043b0f31ca6ef36f9cf0685ef90672db7b9afa"


def _return_bound(review):
    fields = ("predecessor","origin","state","grant","recovery","controller","writer",
              "invariant","candidate","legacy","previousStart","source","references","rollback")
    return digest({k:review.get(k) for k in fields})==_BGS_RETURN


def _original_candidate(review,evidence):
    from db_promote import _lsn
    old,new=review["controller"],evidence["controller"]
    if not (_return_bound(review) and evidence["rollback"]==review["rollback"]
            and evidence["configUID"]==review["rollback"]["sourceUID"]
            and evidence["candidate"]==review["legacy"]
            and evidence["started"]>=review["previousStart"]):
        return False
    if new==old:
        return ("intermediate" not in evidence and evidence["journal"]==review["origin"]
                and evidence["started"]==review["previousStart"])
    if evidence["journal"]==review["origin"]:
        return False
    chain=[old,new]
    if "intermediate" in evidence:
        # A second term requires an independently signed observation before
        # returning to the original unit. Never infer it from the final term.
        mid=evidence["intermediate"]["record"]
        if not (mid["invariant"]==review["invariant"] and mid["writer"]==review["writer"]
                and mid["candidate"] in (review["legacy"],review["candidate"])
                and _lsn(review["floor"])<=_lsn(mid["floor"])<=_lsn(evidence["floor"])):
            return False
        chain.insert(1,mid["controller"])
    return (len({c["epoch"] for c in chain})==len({c["holder"] for c in chain})==len(chain)
            and all(c["uid"]==old["uid"] and type(c["term"]) is int and c["term"]==old["term"]+i
                    and re.fullmatch("[a-f0-9]{64}",c["epoch"])
                    and re.fullmatch(re.escape(review["writer"])+"/[a-f0-9]{32}",c["holder"])
                    for i,c in enumerate(chain)))


def _return_proof(secret,entry,saved,evidence):
    if "intermediate" in evidence:
        step=evidence["intermediate"]
        expected=signature(secret,b"worker-bgs-return-v1",[digest(entry),digest(saved),step["record"]])
        need("rollback" in evidence and hmac.compare_digest(expected,step["mac"]),
             "unverified intermediate controller")


def candidate_matches(before,after,review,evidence):
    """Read an offline, pre-approved V3 maintenance receipt. Never a deployment or election."""
    from db_promote import _lsn
    old,new=review["controller"],evidence["controller"]
    return (before==after and review["revision"]==after["revision"]
            and all(re.fullmatch("[0-9a-f]{64}",v) for v in
                    (review["origin"],evidence["journal"],review["invariant"],review["recovery"],
                     review["candidate"],review["legacy"],review["grant"],old["epoch"],new["epoch"]))
            and review["state"]==evidence["target"]==digest(after)
            and review["grant"]==evidence["grant"] and review["writer"]==evidence["writer"]
            and review["invariant"]==evidence["invariant"] and review["candidate"]!=review["legacy"]
            and isinstance(review["writer"],str) and review["writer"]
            and type(review["previousStart"]) is type(evidence["started"]) is int
            and 0<review["previousStart"]
            and _lsn(evidence["floor"])>=_lsn(review["floor"]) and review["recovery"]==evidence["recovery"]
            and old["uid"] and old["uid"]==new["uid"] and type(old["term"]) is type(new["term"]) is int
            and old["term"]>0
            and all(re.fullmatch(re.escape(review["writer"])+"/[a-f0-9]{32}",c["holder"]) for c in (old,new))
            and evidence["source"]==review["references"][review["source"]]
            and evidence["realtime"]=={}
            and (_original_candidate(review,evidence) if "rollback" in evidence else
                 ("intermediate" not in evidence and review["origin"]!=evidence["journal"]
                  and review["candidate"]==evidence["candidate"]
                  and review["previousStart"]<evidence["started"] and new["term"]==old["term"]+1
                  and old["epoch"]!=new["epoch"] and old["holder"]!=new["holder"])))


def check_candidate(secret,entry,owner,head,prior,journal,realtime,predecessor=None):
    review=entry["review"]
    if "rollback" in review:
        need(_return_bound(review) and review["predecessor"]==predecessor and owner==head
             and review["revision"]==2,"unapproved candidate return path")
    # Both the original approval and the pre-change intent survive a restart.
    issued=review["issued"]
    token=str(issued)+"."+signature(secret,b"worker-review-v1",[issued,review])
    need(prior is None and realtime is None and review["origin"]==journal
         and review["scope"]==owner and review["head"]==head and "role" not in review
         and review["revision"]==entry["before"]["revision"] and review["source"] in review["references"]
         and review["state"]==digest(entry["before"]) and type(issued) is int
         and 0<=entry["at"]-issued<=300 and hmac.compare_digest(entry["approved"],digest(token)),
         "missing or stale candidate maintenance authorization")


class Ledger:
    def __init__(self,files,scope,*,inspect_pending=False):
        self.path = trusted(files.home/"changes",directory=True,private=True)
        self.secret = key(files)
        self.pin = digest(scope)
        self.journal=scope.get("journal")
        self.topology=None
        self.current = pins(scope)
        handoffs = iter(scope.get("handoffs",[]))
        boundary = next(handoffs,None)
        owner = boundary["scope"] if boundary else self.pin
        self.head = owner
        self.sequence = 0
        self.pending = None
        self.saved = None
        self.last = None
        self.sources = {}
        self.tenant = None
        self.predecessor = None
        self.realtime = None
        self.realtime_at = None
        names = set(os.listdir(self.path))
        while True:
            while boundary and self.sequence==boundary["sequence"]:
                self.predecessor = boundary["scope"]
                need(self.head==boundary["head"] and self.current==boundary["state"],
                     "runtime chain changed at Worker handoff")
                boundary = next(handoffs,None)
                owner = boundary["scope"] if boundary else self.pin
                if self.topology is None:
                    self.journal=scope.get("journal")
                # Invalidate outstanding approvals without changing any release.
                self.head = owner
            if not names:
                break
            n = str(self.sequence+1)
            start = n+".intent"
            end = n+".verified"
            need(start in names,"broken runtime receipt sequence")
            entry = self.read(start)
            names.remove(start)
            need(entry["previous"]==self.head and entry["before"]==self.current and
                 entry["scope"]==owner,"mismatched change receipt")
            candidate=candidate_upgrade(entry["review"])
            if candidate:
                check_candidate(self.secret,entry,owner,self.head,self.topology,self.journal,self.realtime,self.predecessor)
            prepared = n+".prepared"
            if prepared in names:
                saved = self.read(prepared)
                need(saved["intent"]==digest(entry),"mismatched prepared source")
                if candidate:
                    review=entry["review"]
                    need(set(saved)=={"intent","source","uid"} and saved["uid"] and
                         saved["source"]==review["references"][review["source"]],"unexpected migration source")
                names.remove(prepared)
            else:
                saved = None
            if end not in names:
                need(inspect_pending and not names,"unverified change requires reconciliation")
                self.pending = entry
                self.saved = saved
                break
            record = self.read(end)
            names.remove(end)
            need(saved and record["prepared"]==digest(saved) and set(record["after"])==set(PINS) and
                 revision_matches(self.current,record["after"],entry["review"],record["evidence"]),
                 "invalid runtime revision")
            review = entry["review"]
            if review["kind"]=="topology":
                evidence=record["evidence"]
                if candidate:
                    _return_proof(self.secret,entry,saved,evidence)
                    need(evidence["configUID"]==saved["uid"],"changed migration source UID")
                need(review["origin"]==self.journal,"forked topology receipt")
                self.journal=evidence["journal"]
                self.topology=dict(origin=scope["journal"],journal=self.journal,writer=evidence["writer"])
                if self.realtime:
                    self.realtime=dict(self.realtime,**evidence["realtime"])
            elif review["kind"]!="placement":
                self.last = review
            if review.get("role")=="realtime":
                need(record["evidence"]["tenant"]==saved["tenant"],"unconfirmed tenant revision")
                self.tenant = saved["tenant"]
                self.realtime = self.last
                self.realtime_at = record["at"]
            for k,v in [*review["references"].items(),(review["source"],saved["source"])]:
                need(self.sources.setdefault(k,v)==v,"immutable source identity changed")
            self.current,self.head = record["after"],digest(record)
            self.sequence += 1
        need(boundary is None,"missing signed changes before Worker handoff")

    def read(self,name):
        doc = decode(trusted(self.path/name,private=True).read_bytes())
        need(hmac.compare_digest(signature(self.secret,name.encode(),doc["record"]),doc["mac"]),
             "invalid Worker change signature")
        return doc["record"]

    def append(self,kind,value):
        name = str(self.sequence+1)+"."+kind
        publish(self.path/name,encode(dict(record=value,mac=signature(self.secret,name.encode(),value))))
        need(self.read(name)==value,"change receipt not durable")

    def begin(self,review,proof):
        need(self.pending is None and review["head"]==self.head,"concurrent Worker change")
        pending = dict(scope=self.pin,previous=self.head,before=self.current,review=review,
                       approved=digest(proof),at=int(time.time()))
        if candidate_upgrade(review):
            check_candidate(self.secret,pending,self.pin,self.head,self.topology,self.journal,self.realtime,self.predecessor)
        self.append("intent",pending)
        self.pending = pending

    def prepare(self,source,variables=None,*,tenant=None):
        need(self.pending is not None and self.saved is None,"unexpected source receipt")
        review=self.pending["review"]
        if candidate_upgrade(review):
            need(variables is None and tenant is None and source["metadata"]["uid"] and
                 digest(source)==review["references"][review["source"]],"unexpected migration source")
        self.saved = dict(intent=digest(self.pending),source=digest(source),uid=source["metadata"]["uid"])
        if tenant:
            self.saved["tenant"] = tenant
        if variables:
            self.saved["variables"] = variables
        self.append("prepared",self.saved)

    def finish(self,after,evidence):
        need(self.pending and self.saved and revision_matches(self.current,after,self.pending["review"],evidence) and
             evidence["configUID"]==self.saved["uid"] and evidence["source"]==self.saved["source"],
             "unexpected Worker commit")
        if candidate_upgrade(self.pending["review"]):
            _return_proof(self.secret,self.pending,self.saved,evidence)
        self.append("verified",dict(prepared=digest(self.saved),after=after,evidence=evidence,
                                    at=int(time.time())))

    def effective(self,scope):
        if not self.journal or self.journal==scope.get("journal"):
            return scope
        return dict(scope,journal=self.journal)

    def first_deploy(self):
        if self.last and self.last["kind"]=="deploy" and self.last["before"]=="absent":
            return self.last
        return None


def active(files,scope):
    if scope.get("protocol")!=2:
        return scope
    ledger = Ledger(files,scope)
    current=ledger.effective(scope)
    if ledger.topology:
        current=dict(current,topologyReceipt=ledger.topology)
    return dict(current,**ledger.current,head=ledger.head,first=ledger.first_deploy(),tenant=ledger.tenant)
