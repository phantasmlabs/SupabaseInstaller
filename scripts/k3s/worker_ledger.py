"""Host-owned revision chain. Do not mutate the signed Installer receipt or project checkpoint."""
from contextlib import contextmanager
import fcntl
import hmac
import os
from pathlib import Path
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


def revision_matches(before,after,review,evidence):
    if review["kind"]=="topology":
        return (review["name"] in ("pair","single","election") and
                before["revision"]==after["revision"]==review["revision"]
                and before["functions"]==after["functions"] and before["projection"]==after["projection"]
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
        self.realtime = None
        self.realtime_at = None
        names = set(os.listdir(self.path))
        while True:
            while boundary and self.sequence==boundary["sequence"]:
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
            prepared = n+".prepared"
            if prepared in names:
                saved = self.read(prepared)
                need(saved["intent"]==digest(entry),"mismatched prepared source")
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
        self.pending = dict(scope=self.pin,previous=self.head,before=self.current,review=review,
                            approved=digest(proof),at=int(time.time()))
        self.append("intent",self.pending)

    def prepare(self,source,variables=None,*,tenant=None):
        need(self.pending is not None and self.saved is None,"unexpected source receipt")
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
