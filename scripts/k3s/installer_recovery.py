"""Validate recovery evidence against actual artifacts, never a nonempty marker."""
import base64
from datetime import datetime
import os
from pathlib import Path
import re
import shutil
import time

from installer_host import command, decode, digest, file_sha, need, sha, trusted


def stamp(text):
    # Docker and Go emit nanoseconds, Python 3.10 accepts 3 or 6 digits.
    need(re.fullmatch(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:[.][0-9]{1,9})?(?:Z|[+-][0-9]{2}:[0-9]{2})",text),
         "invalid evidence timestamp")
    text=re.sub(r"[.]([0-9]+)",lambda m:"."+m[1][:6].ljust(6,"0"),text)
    value = datetime.fromisoformat(text.replace("Z","+00:00"))
    need(value.utcoffset() is not None, "recovery time must include a zone")
    return value.timestamp()


def recent(at, now, fresh):
    need(0 < at <= now and (not fresh or now-at <= 86400), "missing, future or expired recovery point")


def require_file(path, limit):
    path = trusted(path,private=True)
    need(0 < path.stat().st_size <= limit,"invalid recovery file size")
    return path


def receipt(host, now, fresh):
    r = host.cfg["recovery"]
    need(r.get("targetSHA256")==digest(host.target), "recovery scope differs from reviewed deployment")
    if host.kind=="compose" and set(r)=={"targetSHA256","points"}:
        return r["points"]
    fields={"receipt","sha256","verifiedAt","targetSHA256"}
    if host.kind=="standard":
        fields.add("bundle")
        if "dockerPeerSHA256" in r:
            fields.add("dockerPeerSHA256")
    need(set(r)==fields and type(r["verifiedAt"]) is int,"expected a verified recovery receipt")
    recent(r["verifiedAt"],now,fresh)
    raw=require_file(r["receipt"],1<<20).read_bytes()
    need(sha(raw)==r["sha256"],"changed recovery receipt")
    data=decode(raw)
    if host.kind=="compose":
        need(set(data)=={"version","targetSHA256","points","verifiedAt"} and data["version"]==1 and
             data["targetSHA256"]==r["targetSHA256"] and data["verifiedAt"]==r["verifiedAt"],
             "expected full recovery point set")
        return data["points"]
    return data


def local(host, points, now, fresh, runtime=None):
    anchors=host.target["projects"]
    need(isinstance(points,dict) and points and set(points)==set(anchors),
         "all registered projects, including stopped ones, require a recovery point")
    result={}
    for slug,anchor in anchors.items():
        p=points[slug]
        need(set(p)=={"repository","keyFile","backupId","manifestSHA256"} and
             re.fullmatch("[A-Za-z0-9_-]{1,128}",p["backupId"]), "incomplete local recovery location")
        root=trusted(p["repository"],directory=True,private=True)
        key=require_file(p["keyFile"],65)
        raw=key.read_bytes().removesuffix(b"\n")
        need(root not in key.parents and re.fullmatch(b"[0-9a-fA-F]{64}",raw) and
             base64.b64encode(bytes.fromhex(raw.decode())) not in (host.master,host.recovery,base64.b64encode(bytes(32))),
             "invalid or shared database backup key")
        directory=trusted(root/p["backupId"],directory=True,private=True)
        manifest=require_file(directory/"manifest.json",8192)
        need(file_sha(manifest)==p["manifestSHA256"],"original recovery manifest changed")
        b=decode(manifest.read_bytes())["backup"]
        need(b["projectId"]==anchor["id"] and b["systemId"]==anchor["system"] and b["slug"]==slug and
             b["scope"]=="local" and b["backupId"]==p["backupId"] and type(b["revision"]) is int and
             b["revision"]>0, "wrong recovery project, scope, system identifier or revision")
        recent(stamp(b["createdAt"]),now,fresh)
        for filename,entry in (("database.tar.gz.enc",b),("local.tar.gz.enc",b["assets"])):
            path=trusted(directory/filename,private=True)
            need(path.stat().st_size==entry["bytes"]>0 and file_sha(path)==entry["sha256"],
                 "incomplete or changed database, objects or Functions archive")
        result[slug]=[p["manifestSHA256"],file_sha(key)]
        if runtime is None:
            continue
        actual=runtime["projects"][slug]
        need((b["revision"],b["imageId"],b["templateSha256"])==
             (actual["revision"],actual["image"],actual["template"]) and
             re.fullmatch("[a-f0-9]{64}",actual["assets"]), "backup does not cover current deployment")
        # No Manager key, active workspace, host credentials or project network
        # reach the disposable verifier. Its in-process archive reader checks the
        # manifest MAC, SQL identity, WAL, object catalog and current asset set.
        proof=decode(command([host.kit/"bin/provisioner","verify-backup","--id",p["backupId"],
                               "--drill","--check-identity","--installer-assets"],
                     "isolated recovery point verification for "+slug,timeout=1800,
                     data=actual["assets"].encode(),
                     env=dict(PATH=os.environ["PATH"],DOCKER_HOST="unix:///var/run/docker.sock",
                              DATABASE_BACKUP_ROOT=str(root),DATABASE_BACKUP_KEY_FILE=str(key))))
        need(proof["verified"] is True and proof["drill"] is True and proof["assetsExtracted"] is False and
             proof["backup"]==b and proof["identity"]["legacyRolesVerified"] is True and
             proof["identity"]["databaseJwtMatched"] is True,"isolated recovery identity mismatch")
    return digest(result)


def joint(host, report, now, fresh, runtime=None):
    import checkpoint
    t=host.target
    r=host.cfg["recovery"]
    if "backend" in report or "docker" in report or "dockerPeerSHA256" in r:
        import v3_docker_drill
        try:
            v3_docker_drill.verify_report(report,t["system"],r["dockerPeerSHA256"])
        except Exception:
            need(False,"invalid, unsigned or mismatched Docker drill evidence")
    need("repository" in t and report["identity"]==t["identity"] and
         report["status"]=="VERIFIED" and report["withinObjectives"] is True and
         re.fullmatch("[a-f0-9]{32}",report["point"]) and re.fullmatch("[a-f0-9]{32}",report["operation"]) and
         re.fullmatch("[a-f0-9]{64}",report["functionsSHA256"]) and
         int(stamp(report["verifiedAt"]))==r["verifiedAt"], "missing or unrelated joint recovery drill")
    if runtime is not None:
        need(report["functionsSHA256"]==runtime["functionsSHA256"] and t["system"]==runtime["system"],
             "joint point predates active functions or belongs to another database")
    repo=trusted(t["repository"],directory=True)
    need(str(repo/"drills"/report["operation"]/"report.json")==r["receipt"] and
         checkpoint.snapshot(trusted(repo/"database-identity",directory=True))==
            dict(identity=t["identity"],system=t["system"],version=1),"wrong joint recovery repository")
    point=checkpoint.snapshot(trusted(repo/"joint-points"/report["point"],directory=True))
    need(point and point["phase"]=="sealed" and point["identity"]==t["identity"] and
         all(report[k]==point[k] for k in ("point","sha256","target","objects")) and
         stamp(point["target"])<=stamp(report["verifiedAt"]), "unsealed or foreign joint recovery point")
    if "docker" in report:
        need(point.get("runtimePostgres")==report["docker"]["evidence"].get("runtimePostgres"),
             "signed rehearsal does not match the sealed PostgreSQL build")
    recent(stamp(point["target"]),now,fresh)
    bundle=trusted(r["bundle"],private=True)
    need(bundle.name==point["point"]+".enc" and bundle.stat().st_size>0 and file_sha(bundle)==point["sha256"],
         "missing or altered encrypted joint point")
    return digest([point,report])


def check(host, now, fresh, runtime=None):
    data=receipt(host,now,fresh)
    if host.kind=="compose":
        return local(host,data,now,fresh,runtime)
    return joint(host,data,now,fresh,runtime)


def capture_r2(host,service,approval):
    """Single-use backup approval only. No SQL writes or changes to pg_hba.conf."""
    from installer_host import absent, encode, publish, secret, sync_dir, verify_kit
    from installer_upgrade import safe_db, token
    from installer_compose import SOCKET, docker
    request=host.cfg["recovery"]
    need(host.kind=="compose" and not host.journal and absent(host.state) and set(request)=={"captureR2"} and
         request["captureR2"] in host.target["projects"],"expected one approved managed R2 project")
    slug=request["captureR2"]
    safe_db(service.db)
    service.check(False,False)
    initial=service.describe()

    def inspect():
        report=host.inspect(service.db,service.env,64)
        capture=dict(slug=slug)
        runtime=service.runtime(report,capture=capture)
        need("input" in capture and initial==service.describe(),"capture target changed")
        return digest([report,runtime]),capture["input"]

    identity,data=inspect()
    db=data["binding"]["container"]
    query="""BEGIN READ ONLY;
        SET LOCAL search_path=pg_catalog;
        SET LOCAL statement_timeout='30s';
        SELECT system_identifier, (SELECT sum(pg_database_size(datname)) FROM pg_database),
            (SELECT count(*) FROM storage.objects),
            (SELECT coalesce(sum((metadata->>'size')::bigint),0) FROM storage.objects),
            (SELECT count(*) FROM pg_hba_file_rules WHERE type='local' AND 'replication'=ANY(database)),
            (SELECT count(*) FROM pg_hba_file_rules WHERE type='local' AND database=ARRAY['replication']::text[]
                AND user_name=ARRAY['postgres']::text[] AND auth_method='peer' AND coalesce(cardinality(options),0)=0),
            (SELECT encode(sha256(convert_to(coalesce(string_agg(
                encode(sha256(convert_to(jsonb_build_array(o.bucket_id,o.name,o.version,o.metadata)::text,'UTF8')),'hex'),
                '' ORDER BY o.bucket_id COLLATE "C",o.name COLLATE "C"),''),'UTF8')),'hex') FROM storage.objects o)
        FROM pg_control_system() WHERE NOT pg_is_in_recovery()
            AND NOT EXISTS (SELECT 1 FROM storage.s3_multipart_uploads)
            AND NOT EXISTS (SELECT 1 FROM pg_hba_file_rules WHERE error IS NOT NULL);
        ROLLBACK;"""
    def inventory():
        fields=docker("exec","--user","postgres",db,"psql","-XAtqw","-v","ON_ERROR_STOP=1","-U","supabase_admin",
                      "-d","postgres","-c",query).decode().strip().split("|")
        need(len(fields)==7 and fields[0]==data["request"]["system"] and all(n.isdecimal() for n in fields[:-1])
             and re.fullmatch("[0-9a-f]{64}",fields[-1]),"unexpected database, pending uploads or incomplete R2 evidence")
        return fields
    fields=inventory()
    size,count,total,rules,peer=map(int,fields[1:-1])
    need(size>0 and rules==peer and peer in (0,1),"unexpected local replication policy")
    if peer==0 and approval is None:
        return dict(authorized=False,action="prepare-local-replication",slug=slug,identity=identity,
                    objects=count,objectBytes=total,databaseBytes=size,serviceSwitch=False)
    need(peer==1,"missing local peer replication for postgres")
    scope=dict(action="capture-point",binding=host.binding,identity=identity,services=initial,slug=slug,
               objects=count,objectBytes=total,catalog=fields[-1])
    stamp=int(time.time())
    approved=token(scope,stamp,approval)
    pin=digest([scope,approved])
    root=trusted("/var/backups",directory=True)/("sbi-point-"+pin)
    key=trusted("/var/lib",directory=True)/("sbi-point-"+pin+".key")
    need(absent(root) and absent(key),"point destination exists, inspect before retrying")
    engine=Path(docker("info","--format","{{.DockerRootDir}}").decode().strip())
    need(engine.is_absolute() and engine.resolve(strict=True)==engine and engine.is_dir() and
         all(shutil.disk_usage(d).free>=3*size+2*total+(512<<20) for d in (engine,root.parent)),
         "insufficient room for encrypted files and isolated database")
    if approval is None:
        return dict(action="capture-point",approval=approved,expires=stamp+600,slug=slug,objects=count,
                    objectBytes=total,databaseBytes=size,serviceSwitch=False,identity=identity)
    verify_kit(host.kit,host.manifest)
    need(decode(trusted(host.profile,private=True).read_bytes())==host.cfg and
         secret(host.cfg["masterFile"])==host.master and secret(host.cfg["recoveryKeyFile"])==host.recovery and
         initial==service.describe(),"reviewed capture configuration changed")
    token(scope,int(time.time()),approved)
    root.mkdir(mode=0o700)
    sync_dir(root.parent)
    publish(key,os.urandom(32).hex().encode())
    data["backup"]=pin
    env=dict(PATH=os.environ["PATH"],PROJECT_ROOT=service.root,DOCKER_HOST=SOCKET,
             DATABASE_BACKUP_ROOT=str(root),DATABASE_BACKUP_KEY_FILE=str(key))
    result=decode(command([host.kit/"bin/provisioner","capture-installer-r2"],"authenticated R2 recovery point",
                          env=env,data=encode(data),timeout=1830))
    manifest=require_file(root/pin/"manifest.json",8192)
    need(result==decode(manifest.read_bytes())["backup"] and result["backupId"]==pin and
         result["assets"]["objects"]==count and result["assets"]["objectBytes"]==total and
         inspect()[0]==identity and inventory()[2:]==fields[2:],"project or object set changed during capture")
    entry=dict(repository=str(root),keyFile=str(key),backupId=pin,manifestSHA256=file_sha(manifest))
    receipt=dict(targetSHA256=digest(host.target),points={slug:entry})
    publish(root/"verified.json",encode(receipt))
    return dict(action="captured",recovery=receipt,objects=count,objectBytes=total,
                functions=result["assets"]["functions"],serviceSwitch=False)
