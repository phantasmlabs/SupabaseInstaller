"""Private V3 bridge policy. The browser selects only a recorded point."""
import hashlib
import json
import os
from pathlib import Path
import re
import tempfile
from types import SimpleNamespace

import checkpoint
import compute_nodes
from compute import require, unique
import v3_archive
import v3_joint as joint
import v3_joint_assets as assets
import v3_recovery as recovery


def identifier(value):
    require(isinstance(value,str) and re.fullmatch("[0-9a-f]{32}",value),"invalid joint point")
    return value


class Policy:
    def __init__(self,bridge,path):
        require(bridge.kubeconfig,"read-only bridge")
        self.phase = "policy validation"
        self.path = path
        self.raw = assets.private(path).read_bytes()
        cfg = json.loads(self.raw,object_pairs_hook=unique)
        paths = {"manager","binding","database","key","master_key","control_key","directory"}
        required = paths | {"identity","bucket","tenant"}
        require(required<=cfg.keys()<=required|{"references","references_sha256","restore","docker_platform"}
                and cfg.pop("identity")==bridge.identity,"unexpected joint policy or project")
        self.target = cfg.pop("restore",None)
        if "docker_platform" in cfg:
            require(self.target is None and cfg["docker_platform"] in ("linux/amd64","linux/arm64"),
                    "invalid or ambiguous Docker profile")
        if self.target is not None:
            require(set(self.target)=={"node","uid","destination"} and self.target["uid"]
                    and self.target["node"] and re.fullmatch("sbi-restore-[0-9a-f]{16,40}",self.target["destination"])
                    and self.target["destination"]!=cfg["bucket"],"invalid isolated destination")
        cfg.setdefault("references",None)
        cfg.setdefault("references_sha256",None)
        for field in paths|{"references"}:
            if cfg[field] is not None:
                cfg[field] = Path(cfg[field])
        self.root = cfg.pop("directory")
        v3_archive._private(self.root,True)
        require(self.root.resolve()==self.root and all(self.root!=p and self.root not in p.parents
                and p not in self.root.parents for p in (bridge.state,bridge.repo)),"invalid joint volume")
        binary = cfg["manager"]
        require(binary.is_absolute() and binary.resolve()==binary and binary.is_file()
                and binary.stat().st_uid in (0,os.geteuid()) and not binary.stat().st_mode & 0o022
                and os.access(binary,os.X_OK),"unsafe Manager binary")
        self.pins = self.inputs(cfg)
        joint.query(SimpleNamespace(**cfg))
        self.cfg = dict(cfg,state=bridge.state,repo=bridge.repo,authorize_cluster=bridge.binding["cluster"])
        self.identity = bridge.identity
        self.catalog = bridge.repo/"joint-points"

    @staticmethod
    def inputs(cfg):
        keys = assets.keys([cfg["key"],cfg["control_key"],cfg["master_key"]])
        database = assets.database_pin(cfg["database"],cfg["binding"],keys[2])
        return (database,*(hashlib.sha256(data).digest() for data in
                [*keys,assets.private(cfg["binding"]).read_bytes(),cfg["manager"].read_bytes()]))

    def unchanged(self,r,observation=None):
        if observation is None:
            require(recovery.snapshot(self.cfg["state"])==r,"joint ledger changed")
        else:
            require(observation.record is r and observation.state==self.cfg["state"],"wrong joint observation")
            observation.check()
        require(assets.private(self.path).read_bytes()==self.raw and recovery.bind(r)==self.identity
                and self.inputs(self.cfg)==self.pins,
                "joint policy, credentials or identity changed")

    def bundle(self,point):
        return self.root/(identifier(point)+".enc")

    def point(self,point):
        v3_archive._private(self.catalog,True)
        path = self.catalog/identifier(point)
        proof = checkpoint.snapshot(path)
        require(proof and proof["identity"]==self.identity and proof["point"]==point
                and proof["phase"]=="sealed" and re.fullmatch("[a-f0-9]{64}",proof["sha256"]),"missing or foreign point")
        assets.private(self.bundle(point))
        return proof

    def register(self,point,seal):
        identifier(point)
        self.catalog.mkdir(mode=0o700,exist_ok=True)
        v3_archive._private(self.catalog,True)
        with checkpoint.locked(self.catalog/point) as j:
            require(j.read() is None,"duplicate point")
            j.write(dict(identity=self.identity,point=point,**seal))

    def import_receipt(self,call,r,path):
        # Offline only. An operator stages a private copy using the ORIGINAL
        # receipt, never a digest derived from the transferred file.
        self.unchanged(r)
        seal = json.loads(assets.private(path).read_bytes(),object_pairs_hook=unique)
        require(set(seal)-{"runtimePostgres"}=={"sha256","phase","target","objects","ref"} and seal["phase"]=="sealed"
                and re.fullmatch("[a-f0-9]{64}",seal["sha256"]),"invalid original receipt")
        point = seal["sha256"][:32]
        a = SimpleNamespace(**self.cfg,bundle=self.bundle(point),sha256=seal["sha256"])
        keys = assets.keys([a.key,a.control_key,a.master_key])
        with recovery.lock(a.repo),tempfile.TemporaryDirectory(dir=self.root) as tmp:
            live = recovery.source(call,r)
            recovery.verify_writer(call,live,a.repo,live["database"]["replication"]["identity"]["system"])
            doc = joint.preflight(call,a,r,Path(tmp),keys)
            require(doc["target"]==seal["target"] and doc["item"]["ref"]==seal["ref"]
                    and recovery.elastic_pg.reviewed_image(doc["item"]["meta"])==recovery.elastic_pg.reviewed_image(seal)
                    and len(doc["objects"])==seal["objects"],"original receipt conflict")
            recovery.utc(seal["target"])
            self.unchanged(r)
            self.register(point,seal)
        return dict(operationId=point,scope="joint",point=point,target=seal["target"],
                    objects=seal["objects"],status="SUCCEEDED",verified=True,createdAt=seal["target"])

    def check_node(self,call,r):
        layout = r["identity"]
        members = [layout["db"],*layout.get("replicas",[]),layout.get("witness")]
        name = self.target["node"]
        nodes = [n for n in compute_nodes.discover(call) if n["name"]==name]
        require(all(not n or n["name"]!=name for n in members) and len(nodes)==1 and
                nodes[0]["uid"]==self.target["uid"] and not nodes[0]["control"] and nodes[0]["ready"] and nodes[0]["schedulable"],
                "recovery node unavailable or not isolated")

    def run(self,call,r,job,*,drill=None,observation=None):
        self.phase = "policy validation"
        observation = observation or joint.SourceGuard(call,self.cfg["state"],r)
        self.unchanged(r,observation)
        op = identifier(job["operationId"])
        point = identifier(job["point"])
        a = SimpleNamespace(**self.cfg,bundle=self.bundle(point),observation=observation,guard=lambda:self.unchanged(r,observation))
        if drill:
            a.drill = drill
        try:
            return self.execute(call,r,job,a,point,op)
        finally:
            # Only fixed phase labels from the orchestrator can reach history.
            self.phase = getattr(a,"phase","identity validation")

    def execute(self,call,r,job,a,point,op):
        observation = a.observation
        if job["scope"]=="joint":
            require(op==point,"wrong capture operation")
            a.action,a.coordinate,a.writers_drained = "pack",True,False
            seal = joint.execute(call,a)
            a.phase = "archive readback"
            require(seal["phase"]=="sealed" and v3_archive._digest(a.bundle)==seal["sha256"],
                    "joint archive readback failed")
            self.unchanged(r,observation)
            self.register(point,seal)
            return dict(target=seal["target"],objects=seal["objects"])
        require(job["scope"]=="jointRestore" and self.target,"isolated recovery disabled")
        a.phase = "original receipt"
        proof = self.point(point)
        a.action,a.sha256 = "restore",proof["sha256"]
        a.node,a.destination = self.target["node"],self.target["destination"]
        a.output = self.root/("restore-"+op)
        with recovery.lock(a.repo):
            # Reject damage before contacting the cluster. decode() also checks
            # the pin on both sides of decryption to catch a later substitution.
            a.phase = "bundle authentication"
            require(v3_archive._digest(a.bundle)==a.sha256,"joint archive changed")
            a.phase = "live writer identity"
            live = recovery.source(call,r)
            recovery.verify_writer(call,live,a.repo,live["database"]["replication"]["identity"]["system"])
            a.phase = "recovery node and project binding"
            self.check_node(call,r)
            if hasattr(a,"drill"):
                a.phase = "business and transaction evidence"
                a.drill.observe(call,live,a,proof)
            snapshot = assets.collect(call,r,a.binding,a.tenant,a.bucket)
            def guard():
                self.unchanged(r,observation)
                self.check_node(call,r)
                require(self.point(point)==proof and recovery.source(call,r)==live,"joint receipt or source changed")
                recovery.verify_writer(call,live,a.repo,live["database"]["replication"]["identity"]["system"])
                with assets.live_database(a,assets.keys([a.key,a.control_key,a.master_key])[2]) as (db,_):
                    assets.dbcheck(db,snapshot)
            a.guard = guard
            a.proof = proof
            receipt = joint.execute(call,a)
            complete = json.loads(assets.private(a.output/"COMPLETE").read_bytes(),object_pairs_hook=unique)
            directory = complete.pop("directory")
            require(complete==receipt and receipt["phase"]=="isolated" and receipt["podUID"]
                    and all(receipt[k]==proof[k] for k in ("ref","target","sha256"))
                    and len(receipt["versions"])==proof["objects"] and Path(directory).name==directory,
                    "incomplete isolated recovery")
            return dict(target=receipt["target"],objects=proof["objects"])
