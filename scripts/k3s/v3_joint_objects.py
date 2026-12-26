"""Bind immutable Storage versions to an actual V3 PostgreSQL recovery point."""
import base64
import hashlib
import json
from pathlib import Path
import re

from compute import require, unique
import core_pg
import storage_export

BLOCK = 6 << 20
# An explicit application reference query may be supplied by a trusted operator.
# The built-in catalog never interpolates names or caller data into SQL.
CATALOG = """json_build_object('system',(SELECT system_identifier::text FROM pg_control_system()),
 'buckets',(SELECT coalesce(json_agg(to_jsonb(b) ORDER BY id),'[]') FROM storage.buckets b),
 'objects',(SELECT coalesce(json_agg(json_build_object(
 'bucket',bucket_id,'name',name,'version',version,'bytes',metadata->'size','etag',metadata->>'eTag',
 'row',to_jsonb(o)) ORDER BY bucket_id,name),'[]') FROM storage.objects o))"""


def validate(catalog, system):
    rows = catalog["objects"]
    require(catalog["system"] == system and isinstance(rows,list), "wrong catalog system")
    buckets = {b["id"] for b in catalog["buckets"]}
    seen = set()
    for row in rows:
        key = row["bucket"],row["name"]
        require(key not in seen and key[0] in buckets and "/" not in key[0] and key[0] not in ("",".","..")
                and all(p not in ("",".","..") for p in key[1].split("/"))
                and not any(c in "".join(key) for c in ("\0","\\","\r","\n"))
                and re.fullmatch("[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}",row["version"])
                and type(row["bytes"]) is int and 0 <= row["bytes"] <= BLOCK*10000
                and re.fullmatch(r'"?[0-9a-fA-F]{32}(?:-[0-9]+)?"?',row["etag"]),
                "invalid or ambiguous Storage object")
        seen.add(key)
    return catalog


def inventory(call,r,meta,query,pod=None,target=None,node=None,approved=None,uid=None):
    if pod:
        require(uid,"missing restore pod identity")
        ref = pod.rsplit("-",1)[1]
        raw = storage_export.export(call,r,meta,target,node,ref,uid,query,approved)
    else:
        writer = r["database"]["failover"]["primary"]
        raw = core_pg.sql(call,writer,"supabase_admin","BEGIN READ ONLY; SELECT "+query+"; ROLLBACK;")
    result = json.loads(raw)
    validate(result["catalog"],meta["system"])
    return result


def store(call,r,source):
    script = Path(__file__).with_name("v3_joint_storage.cjs").read_text()
    def request(action, **args):
        data = json.dumps(dict(source=source,action="inspectSource" if action=="source" else action,**args)).encode()
        raw = call("exec","-i","deployment/"+r["name"]+"-storage","-c","storage","--","node","-e",script,
                   body=data,timeout=180)
        return json.loads(raw,object_pairs_hook=unique)
    return request


class VersionAccessDenied(ValueError):
    pass


class VersioningInactive(ValueError):
    pass


def pin(request,rows,*,probe=False):
    result = request("source")
    if result=={"issue":"versioning-denied"}:
        raise VersionAccessDenied("Storage GetBucketVersioning denied")
    if result=={"issue":"versioning-inactive"}:
        raise VersioningInactive("Storage versioning is not enabled")
    require(isinstance(result,dict) and set(result)=={"versioned"} and result["versioned"] is True,
            "missing source bucket version proof")
    versions = []
    for row in rows:
        item = {k:row[k] for k in ("bucket","name","version","bytes","etag")}
        info = request("head",item=item)
        require(isinstance(info["id"],str) and info["id"] not in ("","null"),"unversioned Storage object")
        if probe:
            require(request("probeVersion",item=item,id=info["id"])=={"id":info["id"]},
                    "unreadable Storage version")
        versions.append(info)
    return versions


def download(request,rows,root,versions):
    objects = []
    for i,entry in enumerate(rows):
        item = {k:entry[k] for k in ("bucket","name","version","bytes","etag")}
        info = versions[i]
        parts = []
        checksum = hashlib.sha256()
        for index in range(max(1,(item["bytes"]+BLOCK-1)//BLOCK)):
            data = base64.b64decode(request("read",item=item,index=index,id=info["id"])["data"],validate=True)
            require(len(data)==min(BLOCK,item["bytes"]-index*BLOCK),"short Storage read")
            checksum.update(data)
            part = f"object-{i}-{index}"
            with (root/part).open("xb") as f:
                f.write(data)
            parts.append(dict(file=part,sha=hashlib.sha256(data).hexdigest()))
        require(request("head",item=item)==info, "Storage version changed")
        objects.append(dict(item,storage=info,parts=parts,sha=checksum.hexdigest()))
    return objects


def stage(request,objects,root,target,*,read_part=None):
    require(request("empty",target=target)=={"empty":True},"destination bucket occupied")
    versions = []
    for entry in objects:
        item = {k:v for k,v in entry.items() if k!="parts"}
        args = dict(target=target,item=item)
        upload = None
        try:
            parts = []
            if len(entry["parts"])>1:
                upload = request("start",**args)["upload"]
            for index,part in enumerate(entry["parts"]):
                data = read_part(part) if read_part is not None else (root/part["file"]).read_bytes()
                require(hashlib.sha256(data).hexdigest()==part["sha"],"object block changed")
                result = request("write",**args,index=index,upload=upload,sha=part["sha"],
                                 data=base64.b64encode(data).decode())
                parts.append(result)
            if upload:
                result = request("finish",**args,upload=upload,parts=parts)
                upload = None
            for index,part in enumerate(entry["parts"]):
                require(request("read",**args,index=index,id=result["id"])["sha"]==part["sha"],
                        "staged Storage bytes differ")
            versions.append(result["id"])
        finally:
            if upload:
                request("abort",**args,upload=upload)
    pairs = [[item["bucket"],item["name"],item["version"],v] for item,v in zip(objects,versions)]
    require(request("complete",target=target,pairs=pairs)=={"verified":len(objects)},"destination changed")
    return versions
