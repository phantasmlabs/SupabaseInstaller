"""Translate a versioned V3 profile to the same arguments as a manual install."""
import json
import os
from pathlib import Path
import re
import stat
from urllib.parse import urlsplit

from compute import require
import workloads


def _unique(pairs):
    obj = dict(pairs)
    require(len(obj) == len(pairs), "duplicate profile key")
    return obj


def _read(path):
    require(Path(path).is_absolute(), "absolute --profile path required")
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as source:
        require(stat.S_ISREG(os.fstat(source.fileno()).st_mode), "regular profile file required")
        data = source.read(65537)
    require(len(data) <= 65536, "profile too large")
    try:
        return json.loads(data.decode("utf-8"), object_pairs_hook=_unique)
    except (UnicodeError, json.JSONDecodeError, RecursionError):
        raise ValueError("invalid profile JSON") from None


def _node(name):
    return isinstance(name, str) and len(name) <= 253 and all(
        re.fullmatch(workloads.LABEL, label) for label in name.split("."))


def _flags(obj):
    common = {"version","mode","name","namespace","databaseNode","projectOrigin","s3Files"}
    optional = {"functionsDir","socialSiteOrigin","manualLinking","allowSignup"}
    require(isinstance(obj, dict) and common <= obj.keys() and
            type(obj["version"]) is int and obj["version"] == 1, "incomplete or unsupported V3 profile")
    mode = obj["mode"]
    require(mode in ("single","ha","elastic"), "unknown V3 profile mode")
    if mode != "single":
        common.update(("applicationNode","replicaNodes"))
    if mode == "elastic":
        common.add("readerNodes")
        optional.add("readPolicy")
    require(common <= obj.keys() <= common | optional, "unexpected or missing profile fields")
    args = []
    for key in ("name","namespace"):
        require(isinstance(obj[key], str) and re.fullmatch(workloads.LABEL,obj[key]), "invalid project or namespace")
        args.extend(["--"+key,obj[key]])
    for key,flag in (("projectOrigin","--project-origin"),("socialSiteOrigin","--social-site-origin"),
                     ("s3Files","--s3-files"),("functionsDir","--functions-dir")):
        if key not in obj:
            continue
        value = obj[key]
        require(isinstance(value,str) and value.isprintable(), "invalid profile value")
        if key.endswith("Origin"):
            require(re.fullmatch(r"https://[a-zA-Z0-9.-]+(:[0-9]+)?",value)
                    and _node(urlsplit(value).hostname) and urlsplit(value).port != 0, "invalid HTTPS origin")
        else:
            require(Path(value).is_absolute(), "absolute input directory required")
        args.extend([flag,value])
    for key,flag in (("manualLinking","--manual-linking"),("allowSignup","--allow-signup")):
        require(type(obj.get(key,False)) is bool, "boolean social option required")
        if obj.get(key):
            require("socialSiteOrigin" in obj, "missing social site origin")
            args.append(flag)
    db = obj["databaseNode"]
    app = obj.get("applicationNode",db)
    replicas = obj.get("replicaNodes",[])
    readers = obj.get("readerNodes",[])
    require(isinstance(replicas,list) and len(replicas)==(0 if mode=="single" else 2)
            and isinstance(readers,list) and (mode!="elastic" or 1<=len(readers)<=5), "invalid node count")
    nodes = [db,*replicas,*readers] + ([] if mode=="single" else [app])
    require(all(map(_node,nodes)) and len(set(nodes))==len(nodes), "invalid or duplicate node")
    if mode=="single":
        args.append("--single")
    args.extend(["--database-node",db,"--application-node",app])
    for node in replicas:
        args.extend(["--replica-node",node])
    for node in readers:
        args.extend(["--reader-node",node])
    if "readPolicy" in obj:
        import v3_reads
        require(isinstance(obj["readPolicy"],dict), "expected read policy object")
        args.extend(["--read-policy",json.dumps(v3_reads.policy(obj["readPolicy"]),sort_keys=True)])
    return args


def expand(argv):
    if not any(a=="--profile" or a.startswith("--profile=") for a in argv):
        return argv
    require(argv[0] in ("plan","install","evolve","preview"), "unexpected profile action")
    options = {}
    it = iter(argv[1:])
    for token in it:
        flag,sep,value = token.partition("=")
        require(flag in ("--profile","--kubeconfig","--authorize-cluster","--state") and flag not in options,
                "profile flags cannot be repeated or overridden")
        if not sep:
            value = next(it,None)
        require(value and not value.startswith("-"), "missing profile option value")
        options[flag] = value
    obj = _read(options.pop("--profile"))
    return [argv[0], *(v for pair in options.items() for v in pair), *_flags(obj)]
