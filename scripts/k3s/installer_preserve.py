"""Quarantine explicitly selected offline Compose workspaces without admitting them."""
import os
from pathlib import Path
import re
import stat

from installer_host import decode, digest, file_sha, need, sha
from installer_source import LABEL


def slug_ok(name):
    return isinstance(name,str) and re.fullmatch("[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?",name)


def policy(target):
    if "preserveStopped" not in target:
        return ""
    held=target["preserveStopped"]
    need(isinstance(held,dict) and 0<len(held)<=64 and target["projects"] and
         not (set(held)&set(target["projects"])), "expected separate managed and preserved projects")
    ids={p["id"] for p in target["projects"].values()}
    need(len(ids)==len(target["projects"]), "duplicate managed project")
    parts=[]
    for slug,p in sorted(held.items()):
        need(slug_ok(slug) and set(p)=={"id","revision","seal"} and
             re.fullmatch("[A-Za-z0-9_-]{1,128}",p["id"]) and p["id"] not in ids and
             type(p["revision"]) is int and 0<p["revision"]<2**63 and
             re.fullmatch("[a-f0-9]{64}",p["seal"]), "invalid preserved project binding")
        ids.add(p["id"])
        parts.append(f'{slug}:{p["id"]}:{p["revision"]}:{p["seal"]}')
    return ",".join(parts)


def isolated_mounts(root,slug,services):
    """A managed tenant must not be able to write through a preserved tenant's mounts."""
    base=Path(root)/slug
    need(slug_ok(slug) and base.is_absolute() and base.resolve(strict=True)==base and base.is_dir(),
         "ambiguous local workspace")
    volumes={}
    current=base/".manager-runtime/current"
    for c in services.values():
        need(c["Config"]["Labels"][LABEL+"project.working_dir"]==str(base),
             "unexpected project working directory")
        for m in c["Mounts"]:
            if m["Type"]=="volume":
                need(m["Name"].startswith("supabase-manager-"+slug+"_") and
                     volumes.setdefault(m["Name"],m["Source"])==m["Source"],"cross-project volume")
            else:
                source=Path(m["Source"])
                need(m["Type"]=="bind" and base in source.parents and ".." not in source.parts,
                     "unrecognized or shared project mount")
                expected=source
                if source==current or current in source.parents:
                    generation=os.readlink(current)
                    need(m["RW"] is False and re.fullmatch("generations/generation-[0-9]+",generation),
                         "shared or writable runtime generation")
                    expected=current.parent/generation/source.relative_to(current)
                need(source.resolve(strict=True)==expected,"redirected project mount")
    if volumes:
        from installer_compose import docker
        details=decode(docker("volume","inspect",*sorted(volumes)))
        need(len(details)==len(volumes) and {v["Name"] for v in details}==set(volumes) and
             all(v["Driver"]=="local" and not v.get("Options") and v["Mountpoint"]==volumes[v["Name"]] and
                 v["Labels"][LABEL+"project"]=="supabase-manager-"+slug for v in details),
             "unrecognized or redirected project volume")
    return base


def inventory(base):
    # No reads of database or object contents. Original runtime generation,
    # template and user function files are never repaired or dereferenced.
    result={}
    pointer=base/".manager-runtime/current"
    generation=os.readlink(pointer)
    need(re.fullmatch("generations/generation-[0-9]+",generation),"unexpected preserved generation")
    result["current"]=generation
    for name in (".manager-runtime/"+generation,".manager-template/files","volumes/functions"):
        top=base/name
        # A pre-cache deployment may never have had a template tree.
        # Pin its absence rather than synthesizing a template for it.
        if (name==".manager-template/files" and not os.path.lexists(base/".manager-template")) or (
                name=="volumes/functions" and not os.path.lexists(top)):
            result[name]=None
            continue
        need(top.resolve(strict=True)==top and top.is_dir(),"unsafe preserved workspace")
        stack=[top]
        while stack:
            with os.scandir(stack.pop()) as entries:
                for e in entries:
                    st=e.stat(follow_symlinks=False)
                    path=Path(e.path)
                    rel=str(path.relative_to(base))
                    need(len(result)<100000,"preserved workspace too large")
                    if stat.S_ISDIR(st.st_mode):
                        stack.append(path)
                        result[rel]=[st.st_mode]
                    else:
                        need(stat.S_ISREG(st.st_mode) and st.st_nlink==1,"linked preserved file")
                        result[rel]=[st.st_mode,st.st_size,file_sha(path)]
                        end=path.lstat()
                        need(os.path.samestat(st,end) and (st.st_size,st.st_mtime_ns)==(end.st_size,end.st_mtime_ns),
                             "preserved project changed during inventory")
    need(os.readlink(pointer)==generation,"preserved generation changed")
    return digest(result)


def catalog(services,configuration,revision):
    # SQLite can return the original UTF-8 as either BLOB or TEXT. Pin
    # the same original bytes as the Go scan, without reserializing them.
    services=services.decode() if isinstance(services,bytes) else services
    configuration=configuration.decode() if isinstance(configuration,bytes) else configuration
    deployed=decode(services)
    desired=decode(configuration)
    need(desired["revision"]==revision and type(desired["revision"]) is int and
         deployed["database"] is True and desired["services"]["database"] is True,
         "wrong stopped configuration identity")
    flags=desired["services"]
    need(all(type(value) is bool for value in (*deployed.values(),*flags.values())),
         "invalid stopped service setting")
    delta=sorted(k for k in set(deployed)|set(flags) if deployed.get(k,False)!=flags.get(k,False))
    need(not delta or delta==["storage"], "unexpected stopped project service difference")
    return sha((services+"\x00"+configuration).encode()),delta


def seal(root,req,services):
    from installer_compose import mount, ordered_mounts
    slug=req["slug"]
    need(req["status"]==req["health"]=="STOPPED" and req["services"]["database"] is True and
         "db" in services and type(req["revision"]) is int and req["revision"]>0 and "proof" not in req and
         re.fullmatch("[a-f0-9]{64}",req.get("preservedCatalog","")),
         "only a fully stopped local project can be preserved")
    base=isolated_mounts(root,slug,services)
    meta=base/"project.json"
    need(meta.is_file() and not meta.is_symlink() and meta.stat().st_nlink==1 and
         meta.stat().st_size<=16<<20,"unsafe preserved metadata")
    raw=meta.read_bytes()
    m=decode(raw)
    need(m["slug"]==slug and m["projectId"]==req["id"] and m.get("rotation") is None,
         "preserved project identity or rotation conflict")
    db=services["db"]
    data=mount(db,"/var/lib/postgresql/data")
    config=mount(db,"/etc/postgresql-custom")
    need(data["Type"]=="bind" and data["Source"]==str(base/"volumes/db/data") and
         (base/"volumes/db/data").is_dir() and config["Type"]=="volume" and
         config["Name"]=="supabase-manager-"+slug+"_db-config","wrong preserved database ownership")
    recorded={}
    for name,c in services.items():
        st=c["State"]
        need(st["Status"]=="exited" and not st["Running"] and st["Pid"]==0 and
             not any(st.get(k) for k in ("Paused","Restarting","Dead","Error","OOMKilled")) and
             (name!="db" or st["ExitCode"]==0), "preserved service is not safely stopped")
        recorded[name]=[c["Id"],c["Image"],ordered_mounts(c),c["RestartCount"],st["StartedAt"],
                        st["FinishedAt"],st["ExitCode"],c["Config"]["Labels"][LABEL+"config-hash"]]
    files=inventory(base)
    need(meta.read_bytes()==raw,"preserved metadata changed")
    enabled=sorted(k for k,v in req["services"].items() if v)
    return digest(["preserve-stopped-v2",slug,req["id"],req["revision"],req["preservedCatalog"],enabled,sha(raw),files,recorded])
