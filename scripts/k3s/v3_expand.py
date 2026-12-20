"""Build the first synchronous term from a running single V3 writer."""
import base64
import ipaddress
import json
import secrets

import core_pg as pg
import db_promote
import elastic_host
import elastic_pg
import v3_sync
from compute import require


def _owned(call, record, ref, optional=False):
    raw = call("get", ref, "--ignore-not-found", "-o", "json")
    if not raw and optional:
        return None
    obj = json.loads(raw)
    meta = obj["metadata"]
    require(meta["annotations"][elastic_pg.OWNER] == record["operation"] and
            not meta.get("deletionTimestamp"), "expansion object replaced")
    return obj


def _guard(call, record):
    layout = record["identity"]
    name = record["name"]+"-pg"
    require(not record.get("installed") and layout["cluster"] == record["cluster"],
            "only uncommitted HA expansion can be modified")
    state = record.get("database", {}).get("failover", {})
    require(not state or (state["generation"] == 0 and state["primary"] == name
            and state["phase"] == "watch" and not state.get("armed")), "active HA term")
    for ns, uid in [("kube-system",record["cluster"]), (record["namespace"],layout["namespaceUID"])]:
        require(json.loads(call("get","namespace/"+ns,"-o","json"))["metadata"]["uid"] == uid,
                "wrong cluster or namespace")
    obj = _owned(call,record,"deployment/"+name)
    pod = obj["spec"]["template"]["spec"]
    svc = _owned(call,record,"service/"+name)
    require(svc["spec"]["selector"] == {"sbi-v3-database":record["operation"]} and
            pod["nodeName"] == layout["db"]["name"] and obj["spec"]["replicas"] == 1 and
            _owned(call,record,"secret/"+name+"-keys")["metadata"]["uid"] == record["keysUID"],
            "unexpected writer binding")
    system = pg.sql(call,name,"supabase_admin","""SELECT system_identifier FROM pg_control_system()
      WHERE NOT pg_is_in_recovery() AND current_setting('fsync')='on'
      AND current_setting('full_page_writes')='on'
      AND current_setting('synchronous_commit') IN ('on','remote_apply')""")
    require(system.isdigit(),"unsafe single primary")
    identity = dict(system=system, cores=layout["replicas"], deployment=obj["metadata"]["uid"],
                    service=svc["metadata"]["uid"])
    if layout.get("starterRole"):
        identity["starter"] = True
    if "expansion" in record:
        require(record["database"]["replication"]["identity"] == identity,"expansion writer replaced")
    return name,identity,str(ipaddress.ip_address(svc["spec"]["clusterIP"]))


def _candidate(call, record, ref, node, optional=False):
    obj = _owned(call,record,"deployment/"+ref,optional)
    if not obj:
        return None
    expected = record["expansion"]["uids"].get(ref)
    pod = obj["spec"]["template"]["spec"]
    require((not expected or expected == obj["metadata"]["uid"]) and
            pod["nodeName"] == node["name"] and
            pod["volumes"][0]["hostPath"]["path"] == str(elastic_pg.ROOT/record["operation"]/ref)
            and obj["spec"]["selector"]["matchLabels"].get("sbi-standby") == ref,
            "expansion candidate replaced")
    return obj


def _primary(call, name, query):
    return pg.sql(call,name,"supabase_admin",query)


def _barrier(call, record, quorum):
    name = record["name"]+"-pg"
    refs = record["expansion"]["refs"]
    peers = record["identity"]["replicas"]
    system = record["database"]["replication"]["identity"]["system"]
    for ref,node in zip(refs,peers):
        obj = _candidate(call,record,ref,node)
        require(obj["metadata"]["uid"] == record["expansion"]["uids"][ref],"candidate changed")
    primary = lambda query:_primary(call,name,query)
    floor = primary("SELECT pg_current_wal_flush_lsn()")
    db_promote._lsn(floor)
    def ready():
        return pg.verify_receivers(call,primary,name,peers,quorum,receivers=refs) and all(
            pg.sql(call,ref,"supabase_admin",f"""SELECT pg_is_in_recovery()
            AND current_setting('fsync')='on' AND NOT pg_is_wal_replay_paused()
            AND system_identifier={system} AND pg_last_wal_replay_lsn()>='{floor}'
            FROM pg_control_system()""")=="t" for ref in refs)
    pg.wait(ready)
    return floor


def prepare(call,ha_record,journal,data):
    record = ha_record
    name,identity,address = _guard(call,record)
    peers = identity["cores"]
    require(v3_sync.hba(call,record["identity"]) == record["identity"]["replicationHBA"],
            "candidate ranges changed")
    require(not record.get("expansion",{}).get("activating") and
            _primary(call,name,"SHOW synchronous_standby_names") == "", "writer already synchronous")
    if "expansion" not in record:
        require("database" not in record,"unexpected database state")
        # Never attach an old timeline, even when reusing the same nodes after cancel.
        prefix = name+"-x"+secrets.token_hex(5)
        require(len(prefix)<=61,"project name too long")
        record["expansion"] = dict(refs=[prefix+"-"+suffix for suffix in ("b","c")[:len(peers)]],uids={})
        record["database"] = dict(node=record["identity"]["db"],uid=record["keysUID"],
            supabase=True,phase="bound",replication=dict(identity=identity))
        journal.write(record)
    exp = record["expansion"]
    replication = record["database"]["replication"]
    secret = name+"-stream"
    creds = {"pass":data["stream.pass"],"ca":data["ca.crt"],"sodium":data["sodium"]}
    if "uid" in replication:
        require(_owned(call,record,"secret/"+secret)["metadata"]["uid"]==replication["uid"],
                "replication secret replaced")
    elastic_host.create(call,"Secret",secret,record["operation"],immutable=True,
                        data={k:base64.b64encode(v).decode() for k,v in creds.items()})
    replication["uid"] = _owned(call,record,"secret/"+secret)["metadata"]["uid"]
    journal.write(record)
    for ref,node,suffix in zip(exp["refs"],peers,("b","c")):
        if ref in exp["uids"]:
            _candidate(call,record,ref,node)
        source = (f"host={name}.{record['namespace']}.svc.cluster.local hostaddr={address} port=5432 "
                  f"user=sbi_stream application_name=sbi_{suffix} sslmode=verify-full "
                  "sslrootcert=/replica/ca passfile=/tmp/pass")
        pg.standby(call,ref,node,record["operation"],secret,source,identity["system"],True,
                   v3=True,prepared=(record,data))
        exp["uids"][ref] = _candidate(call,record,ref,node)["metadata"]["uid"]
        journal.write(record)
    exp["preparedLSN"] = _barrier(call,record,False)
    journal.write(record)


def _sync(call,name,enabled):
    query = "ALTER SYSTEM "+("SET synchronous_standby_names = '"+pg.SYNC+"'" if enabled
                             else "RESET synchronous_standby_names")
    _primary(call,name,query)
    require(_primary(call,name,"SELECT pg_reload_conf()")=="t","reload rejected")
    pg.wait(lambda:_primary(call,name,"SHOW synchronous_standby_names")==(pg.SYNC if enabled else ""))


def activate(call,ha_record,journal,data):
    record = ha_record
    name,identity,_ = _guard(call,record)
    db,exp = record["database"],record["expansion"]
    require(exp.get("preparedLSN") and _owned(call,record,"secret/"+name+"-stream")["metadata"]["uid"]
            == db["replication"]["uid"],"replication not prepared")
    call("exec","deployment/"+name,"-c","postgres","--","sh","-ec","test -f /store/v3-frozen")
    require(_primary(call,name,"""SELECT NOT EXISTS(SELECT FROM pg_stat_activity
            WHERE backend_type='client backend' AND pid<>pg_backend_pid())
            AND NOT EXISTS(SELECT FROM pg_prepared_xacts)""")=="t","writer not drained")
    _barrier(call,record,False)
    exp["activating"]=True
    journal.write(record)
    _sync(call,name,True)
    floor = _barrier(call,record,True)
    require(db_promote._lsn(floor)>=db_promote._lsn(exp["preparedLSN"]),"writer WAL regressed")
    db["replication"].update(synchronous=True,verifiedLSN=floor)
    db["failover"] = dict(generation=0,primary=name,receiverNames=exp["refs"],anchor=db["node"],
        followers=identity["cores"],path=str(elastic_pg.ROOT/record["operation"]),
        selector={"sbi-v3-database":record["operation"]},uid=identity["deployment"],
        serviceUID=identity["service"],phase="watch")
    journal.write(record)


def undo(call,ha_record,journal):
    record = ha_record
    if "expansion" not in record:
        return
    name,identity,_ = _guard(call,record)
    exp = record["expansion"]
    if exp.get("activating"):
        _sync(call,name,False)
    require(_primary(call,name,"SHOW synchronous_standby_names")=="","synchronous writer protected")
    for ref,node in zip(exp["refs"],identity["cores"]):
        obj = _candidate(call,record,ref,node,True)
        if not obj:
            require(ref not in exp["uids"],"missing candidate")
            continue
        if obj["spec"]["replicas"]:
            call("scale","deployment/"+ref,"--replicas=0",
                 "--resource-version="+obj["metadata"]["resourceVersion"])
        pg.wait(lambda:not json.loads(call("get","pods","-l","sbi-standby="+ref,"-o","json"))["items"])
    del record["database"],record["expansion"]
    journal.write(record)
