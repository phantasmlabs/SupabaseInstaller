"""Backfill missing install pins from an independently retained native V3 inventory."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import stat

import checkpoint
import compute
import release
import runtime_topology as runtime
import v3_evolve
import v3_recovery
from compute import require


def inventory(path,digest):
    fd=os.open(path,os.O_RDONLY|os.O_NOFOLLOW|os.O_NONBLOCK)
    with os.fdopen(fd,"rb") as stream:
        info=os.fstat(fd)
        require(stat.S_ISREG(info.st_mode) and stat.S_IMODE(info.st_mode)==0o600
                and info.st_nlink==1 and info.st_uid==os.geteuid(),"private installation inventory required")
        raw=stream.read(65537)
    require(len(raw)<=65536 and hashlib.sha256(raw).hexdigest()==digest,"installation inventory digest changed")
    return json.loads(raw,object_pairs_hook=compute.unique)


def bind(call,journal,cluster,expected,apply):
    root=journal.read()
    layout=root["identity"]
    require(root["installed"] and root["cluster"]==layout["cluster"]==cluster
            and not layout.get("single") and len(layout["replicas"])==2
            and not root.get("migration") and not checkpoint.unresolved(root)
            and not any(k in root for k in ("pairedController","evolution")),"stable native V3 HA required")
    s=root["database"]["failover"]
    dep=root["database"]["replication"]["identity"]["deployment"]
    v3_recovery.source(call,root)
    v3_recovery.verify_bound_writer(call,root)
    refs=v3_evolve.source_binding(call,root)
    require(refs["deployment/"+root["name"]+"-pg"]==dep,"initial database changed")
    pins=dict(singleBinding=refs)
    if not s["generation"]:
        pins["receiverUIDs"]={name:v3_evolve._get(call,root,"deployment/"+name)["metadata"]["uid"]
                              for name in s["receiverNames"]}
    if layout.get("readers"):
        keys=v3_evolve._get(call,root,"secret/"+root["name"]+"-ro-keys")
        require(keys["immutable"],"mutable reader keys")
        pins.update(readerKeysUID=keys["metadata"]["uid"],
                    readRouteUID=v3_evolve._get(call,root,"deployment/"+root["name"]+"-read")["metadata"]["uid"])
    require(expected==dict(identity=v3_recovery.bind(root),system=root["database"]["replication"]["identity"]["system"],
                           pins=pins) and all(root.get(k,v)==v for k,v in pins.items()),
            "installation receipt conflicts with live or stored identities")
    bound=dict(root,**pins)
    runtime.targets(call,bound,dep)
    if s.get("armed"):
        runtime.observe(call,bound)
    if layout.get("readers"):
        runtime.Readers(call,journal,bound).objects()
    require(journal.read()==root,"project changed during enrollment")
    missing=sorted(pins.keys()-root.keys())
    if apply and missing:
        journal.write(bound)
        require(journal.read()==bound,"runtime enrollment was not confirmed")
    return dict(fields=missing,applied=bool(apply and missing))


def main(argv):
    p=argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    p.add_argument("--state",type=Path,required=True)
    p.add_argument("--authorize-cluster",required=True)
    p.add_argument("--kubeconfig",required=True)
    p.add_argument("--inventory",required=True,type=Path)
    p.add_argument("--inventory-sha256",required=True)
    p.add_argument("--apply",action="store_true")
    args=p.parse_args(argv)
    require(args.state.is_absolute() and args.state.resolve()==args.state and args.state.is_dir(),
            "existing private journal required")
    expected=inventory(args.inventory,args.inventory_sha256)
    with checkpoint.locked(args.state,reader_journal=True,runtime=True) as journal:
        call=release.kubectl(args.kubeconfig,journal.read()["namespace"])
        print(json.dumps(bind(call,journal,args.authorize_cluster,expected,args.apply)))
