"""Restore a verified same-timeline V3 archive in an isolated, disposable Pod."""
from datetime import datetime
import json
import re
import sys
import time

import compute
from compute import require
import elastic_pg as pg


# pg_basebackup can carry historical primary_conninfo and synchronous settings.
# Never use those, an inherited trigger, or any network database listener.
START = r"""
set -eu
umask 077
cd /work
mkdir wal data
touch accepting
until test -f uploaded; do sleep 1; done
tar -xzf base.tar.gz -C data
test "$(cat data/PG_VERSION)" = 17
test "$(sha256sum data/backup_manifest | cut -d' ' -f1)" = "$MANIFEST"
test "$(LC_ALL=C pg_controldata data | awk '/Database system identifier/ {print $NF}')" = "$SYSTEM_ID"
pg_verifybackup --exit-on-error data >/dev/null
test ! -e data/standby.signal
test ! -e data/recovery.signal
test ! -L data/postgresql.auto.conf
: >data/postgresql.auto.conf
touch data/recovery.signal
cp /keys/sodium /etc/postgresql-custom/pgsodium_root.key
chmod 600 /etc/postgresql-custom/pgsodium_root.key
echo 'local all supabase_admin trust' > /work/hba
exec postgres -D /work/data -k /tmp -c config_file=/etc/postgresql/postgresql.conf \
  -c data_directory=/work/data -c hba_file=/work/hba -c listen_addresses='' -c ssl=off \
  -c wal_level=logical -c max_connections=100 -c hot_standby=on -c fsync=on \
  -c max_logical_replication_workers=0 -c archive_mode=off -c primary_conninfo='' \
  -c restore_command='cp /work/wal/%f %p' -c recovery_target_timeline="$TIMELINE" \
  -c recovery_target_time="$TARGET" -c recovery_target_inclusive=on -c recovery_target_action=pause \
  -c default_transaction_read_only=on
"""

CHECK = """SELECT pg_is_in_recovery() AND pg_get_wal_replay_pause_state()='paused'
  AND system_identifier::text=current_setting('sbi.expected')
  AND current_setting('transaction_read_only')='on' AND current_setting('fsync')='on'
  AND current_setting('primary_conninfo')='' AND current_setting('listen_addresses')=''
  AND current_setting('hba_file')='/work/hba'
  AND (SELECT count(*)=1 AND bool_and(error IS NULL AND type='local'
       AND database=ARRAY['all'] AND user_name=ARRAY['supabase_admin']
       AND auth_method='trust' AND options IS NULL) FROM pg_hba_file_rules)
  AND NOT EXISTS (SELECT FROM pg_stat_wal_receiver)
  AND pg_last_wal_replay_lsn() IS NOT NULL
  AND coalesce(pg_last_xact_replay_timestamp()<=current_setting('recovery_target_time')::timestamptz,true)
FROM pg_control_system()"""


def _cluster(call,record):
    layout=record["identity"]
    for ns,uid in (("kube-system",layout["cluster"]),(record["namespace"],layout["namespaceUID"])):
        require(json.loads(call("get","namespace/"+ns,"-o","json"))["metadata"]["uid"]==uid,
                "restore cluster or namespace changed")


def _pod(call,record,pod):
    require(re.fullmatch(re.escape(record["name"])+r"-pitr-[a-z0-9]+",pod),"unexpected restore pod")
    raw=call("get","pod/"+pod,"--ignore-not-found","-o","json")
    if not raw:
        return None
    obj=json.loads(raw)
    m=obj["metadata"]
    spec=obj["spec"]
    require(m["annotations"][pg.OWNER]==record["operation"] and not m.get("ownerReferences")
            and m.get("labels",{}).get("sbi-pitr")==record["operation"]
            and spec["restartPolicy"]=="Never" and len(spec["containers"])==1
            and all("hostPath" not in v and "persistentVolumeClaim" not in v for v in spec["volumes"]),
            "not a disposable restore pod")
    return obj


def cleanup(call,record,pod,*,expected_uid=None):
    _cluster(call,record)
    obj=_pod(call,record,pod)
    if obj:
        require(expected_uid is None or expected_uid==obj["metadata"]["uid"],"restore pod replaced")
        options=dict(apiVersion="v1",kind="DeleteOptions",preconditions=dict(uid=obj["metadata"]["uid"]))
        call("delete","--raw","/api/v1/namespaces/"+record["namespace"]+"/pods/"+pod,
             "-f","-",body=json.dumps(options).encode())
        call("wait","--for=delete","pod/"+pod,"--timeout=90s",timeout=100)


def _manifest(record,meta,target,node,ref):
    name=record["name"]+"-pitr-"+ref
    require(re.fullmatch("[a-z0-9]+",ref) and len(name)<=63,"invalid restore reference")
    require(re.fullmatch(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,6})?Z",target),
            "expected UTC ISO timestamp")
    timestamp=datetime.strptime(target,"%Y-%m-%dT%H:%M:%S.%fZ" if "." in target else "%Y-%m-%dT%H:%M:%SZ").isoformat(sep=" ")+"+00"
    require(re.fullmatch("[0-9a-f]{64}",meta["sha256"]) and re.fullmatch("[1-9][0-9]{0,19}",meta["system"])
            and type(meta["timeline"]) is int and 0<meta["timeline"]<2**32,"invalid backup evidence")
    owner=record["operation"]
    env=dict(SYSTEM_ID=meta["system"],TIMELINE=str(meta["timeline"]),TARGET=timestamp,MANIFEST=meta["sha256"])
    db=dict(name="postgres",image=pg.reviewed_image(meta),imagePullPolicy="Never",command=["sh","-ec",START],
            env=[dict(name=k,value=v) for k,v in env.items()],
            securityContext=dict(runAsUser=100,runAsGroup=101,allowPrivilegeEscalation=False,
                                 capabilities={"drop":["ALL"]}),
            resources=dict(requests=dict(cpu="250m",memory="512Mi")),
            volumeMounts=[dict(name="restore",mountPath="/work"),dict(name="keys",mountPath="/keys",readOnly=True)])
    spec=dict(nodeName=node,automountServiceAccountToken=False,enableServiceLinks=False,restartPolicy="Never",
              securityContext=dict(fsGroup=101),containers=[db],
              volumes=[dict(name="restore",emptyDir={}),dict(name="keys",secret=dict(
                  secretName=record["name"]+"-pg-keys",items=[dict(key="sodium",path="sodium")]))])
    return dict(apiVersion="v1",kind="Pod",metadata=dict(name=name,annotations={pg.OWNER:owner},
                labels={"sbi-pitr":owner}),spec=spec)


def restore(call,record,repo,meta,target,node,ref,*,with_uid=False,drill=None):
    import v3_archive,v3_recovery
    manifest=_manifest(record,meta,target,node,ref)
    _cluster(call,record)
    require(any(n["name"]==node and n["ready"] and n["schedulable"] for n in compute.nodes.discover(call)),
            "restore node unavailable")
    secret=json.loads(call("get","secret/"+record["name"]+"-pg-keys","-o","json"))
    require(secret["metadata"]["uid"]==record["keysUID"] and secret["immutable"]
            and secret["metadata"]["annotations"][pg.OWNER]==record["operation"] and "sodium" in secret["data"],
            "original project secret required")
    require("jwtBinding" not in meta or (type(meta["jwtBinding"]) is int and meta["jwtBinding"]==1),"unknown database binding version")
    v3_recovery.identity_sql(record,secret,meta["system"],restoring=True)
    pod=manifest["metadata"]["name"]
    evidence=v3_archive.verify(repo,meta)
    files=[(repo/"base.tar.gz","/work/base.tar.gz")]
    for path in sorted((repo/"wal").iterdir()):
        require(re.fullmatch(r"[A-F0-9]{24}",path.name),"unexpected WAL entry")
        files.append((path,"/work/wal/"+path.name))
    require(len(files)==1+evidence["segments"] and len(files)>1 and all(p.is_file() and not p.is_symlink() for p,_ in files),"restore input missing")
    source = call
    if drill is not None:
        call = drill.prepare(call, record, secret, manifest)
    created=json.loads(call("create","-f","-","-o","json",body=json.dumps(manifest).encode()))
    uid=created["metadata"]["uid"]
    if drill is not None:
        drill.created(pod, uid)
    print("isolated restore pod",pod,file=sys.stderr,flush=True)
    def guard():
        obj=_pod(call,record,pod)
        require(obj and obj["metadata"]["uid"]==uid and not obj["metadata"].get("deletionTimestamp")
                and obj["status"]["phase"]=="Running","restore failed or replaced")
    _load(call,pod,files,guard,meta)
    _cluster(source,record)
    current=json.loads(source("get","secret/"+record["name"]+"-pg-keys","-o","json"))
    proof=v3_recovery.identity_sql(record,current,meta["system"],restoring=True,legacy="jwtBinding" not in meta)
    require(current["data"]==secret["data"],
            "project credentials changed during recovery")
    match=call("exec","-i",pod,"--","psql","-XAtq","-h","/tmp","-U","supabase_admin",
               "-d","postgres","-v","ON_ERROR_STOP=1",body=proof.encode(),timeout=10)
    require(match.strip()==b"t","restored database signing identity mismatch")
    guard()
    return (pod,uid) if with_uid else pod


def _load(call,pod,files,guard,meta):
    """Stage verified inputs and wait for isolated, paused recovery."""
    import v3_archive
    call("wait","--for=condition=Ready","pod/"+pod,"--timeout=120s",timeout=130)
    guard()
    call("exec",pod,"--","sh","-ec","until test -f /work/accepting; do sleep 1; done",timeout=15)
    for path,dest in files:
        v3_archive.upload(call,pod,path,dest)
    guard()
    call("exec",pod,"--","touch","/work/uploaded")
    deadline=time.monotonic()+600
    while time.monotonic()<deadline:
        guard()
        try:
            result=call("exec",pod,"--","psql","-XAtq","-h","/tmp","-U","supabase_admin","-d","postgres",
                        "-v","ON_ERROR_STOP=1","-c","SET sbi.expected='"+meta["system"]+"'; "+CHECK,timeout=10)
            if result.strip()==b"t":
                break
        except (ValueError,RuntimeError,TimeoutError):
            pass
        time.sleep(1)
    else:
        raise ValueError("timed out awaiting paused read-only recovery")
    guard()
