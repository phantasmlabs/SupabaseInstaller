"""Provision two physical standbys on enrolled K3s servers. No promotion or fencing."""
import argparse
import base64
import hashlib
import hmac
import ipaddress
import json
from pathlib import Path
import re
import secrets
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import checkpoint
import compute
from compute import require
import elastic_host
import elastic_services
import elastic_pg as pg

INIT = """
set -eu
cd /store
if [ ! -f owner ]; then
  test -z "$(ls -A)"
  echo "$OWNER" >owner
fi
test ! -L owner
test "$(cat owner)" = "$OWNER"
chmod 700 .
chown 100:101 .
"""
BASE_BACKUP = r"""
set -eu
umask 077
cd /store
test "$(cat owner)" = "$OWNER"
cp /replica/pass /tmp/pass
chmod 600 /tmp/pass
if test -f /replica/sodium; then
  cp /replica/sodium /etc/postgresql-custom/pgsodium_root.key
  chmod 600 /etc/postgresql-custom/pgsodium_root.key
fi
if [ ! -d data ]; then
  test ! -e staging
  pg_basebackup -w -X stream -c fast -D staging -R -d "$SOURCE"
  mv staging data
fi
"""
START = BASE_BACKUP + r"""
test -f data/standby.signal
test "$(LC_ALL=C pg_controldata data | awk '/Database system identifier/ {print $NF}')" = "$SYSTEM_ID"
exec postgres -D data -k /tmp -c listen_addresses='' -c ssl=off -c hot_standby=on -c hba_file=/store/data/pg_hba.conf "$@"
"""
SYNC = "ANY 1 (sbi_b, sbi_c)"
STARTER_TIMEOUT = "5s"
LEGACY_TIMEOUT = "18s"


def sql(call, name, user, query, *, pod=None):
    target="deployment/"+name
    if pod is not None:
        require(isinstance(pod,str) and re.fullmatch(re.escape(name)+r"-[a-z0-9]+-[a-z0-9]+",pod),
                "unexpected PostgreSQL Pod name")
        target="pod/"+pod
    return call("exec", "-i", target, "-c", "postgres", "--", "psql", "-XAtq", "-h", "/tmp",
                "-U", user, "-d", "postgres", "-v", "ON_ERROR_STOP=1",
                body=("SET statement_timeout='20s';\n"+query+"\n").encode()).decode().strip()


def verifier(password, salt):
    enc = lambda b: base64.b64encode(b).decode()
    key = hashlib.pbkdf2_hmac("sha256", password, salt, 4096)
    stored = hashlib.sha256(hmac.digest(key, b"Client Key", "sha256")).digest()
    return "SCRAM-SHA-256$4096:"+enc(salt)+"$"+enc(stored)+":"+enc(hmac.digest(key, b"Server Key", "sha256"))


WARM_START = BASE_BACKUP + r"""
test -f data/standby.signal || test "$(cat active)" = "$OWNER"
test "$(LC_ALL=C pg_controldata data | awk '/Database system identifier/ {print $NF}')" = "$SYSTEM_ID"
cp /keys/server.key /tmp/server.key
chmod 600 /tmp/server.key
echo "local all postgres,supabase_admin trust" >/tmp/local
printf '%s\n' "$RULES" >/tmp/writer
if test -f data/standby.signal; then
  test ! -e active
  cp /tmp/local /tmp/hba
else
  cp /tmp/writer /tmp/hba
fi
exec postgres -D data -k /tmp -c listen_addresses='*' -c ssl=on -c ssl_cert_file=/keys/server.crt \
 -c ssl_key_file=/tmp/server.key -c synchronous_commit=on -c hot_standby=on -c hba_file=/tmp/hba "$@"
"""


def prepare_writer(call,pod,db,record,peer):
    base = record["name"]+"-pg"
    cidr = ipaddress.ip_network(json.loads(call("get","node/"+peer["name"],"-o","json"))["spec"]["podCIDR"])
    rules = ["local all postgres,supabase_admin trust", "hostssl postgres authenticator all scram-sha-256",
             "host postgres supabase_admin,supabase_auth_admin,supabase_storage_admin 127.0.0.1/32 scram-sha-256",
             f"hostssl replication sbi_stream {cidr} scram-sha-256"]
    db["command"][2] = WARM_START
    db["command"].extend(["-c","shared_buffers=32MB","-c","jit=off"])
    db["env"].append(dict(name="RULES",value="\n".join(rules)))
    db["volumeMounts"].append(dict(name="keys",mountPath="/keys",readOnly=True))
    pod["volumes"].append(dict(name="keys",secret=dict(secretName=base+"-keys",
        items=[dict(key=k,path=k) for k in ("server.crt","server.key")])))
    init = pod["initContainers"]
    elastic_services.attach(pod,base+"-keys",record["name"],record["project"],record["database"]["services"],restoring=True)
    gate = dict(name="await-election",image=pg.IMAGE,imagePullPolicy="Never",
                command=["sh","-ec",'until test -f /store/active; do sleep .2; done'],
                securityContext=db["securityContext"],
                volumeMounts=[dict(name="data",mountPath="/store",readOnly=True)])
    pod["initContainers"] = init + [db,gate]
    # The database is live during recovery. Hold the app containers behind
    # a durable post-election gate, including across kubelet restarts.
    db["startupProbe"] = {"exec":{"command":["sh","-ec",
        'pg_isready -h /tmp -U postgres']},"periodSeconds":1,"failureThreshold":180}
    db["readinessProbe"] = {"exec":{"command":["pg_isready","-h","/tmp","-U","postgres"]},"periodSeconds":1}
    for app in pod["containers"]:
        app["readinessProbe"]["periodSeconds"]=1


V3_START = r"""
set -eu
# Service rules can still be converging when a partitioned host rejoins.
# Bound only connection setup; the base backup itself has no time limit.
SOURCE="$SOURCE connect_timeout=4"
cd /store
if test -f elected; then
  test -s data/PG_VERSION
  test ! -e data/standby.signal
fi
""" + BASE_BACKUP + r"""
test "$(LC_ALL=C pg_controldata data | awk '/Database system identifier/ {print $NF}')" = "$SYSTEM_ID"
cp /keys/server.key /tmp/server.key
chmod 600 /tmp/server.key
if test -e data/standby.signal; then
  test ! -e elected
  printf '%s\n' 'local all postgres,supabase_admin trust' 'hostssl postgres v3_monitor 127.0.0.1/32 scram-sha-256' > /tmp/v3-hba
else
  test "$(cat elected)" = "$OWNER"
  if test -e active && test ! -e /store/v3-frozen; then
    test "$(cat active)" = "$OWNER"
    if test -e v3-rules || test -L v3-rules; then
      test -f v3-rules && test ! -L v3-rules || exit 1
      cp v3-rules /tmp/v3-hba
    else
      printf '%s\n' "$RULES" > /tmp/v3-hba
    fi
  else
    printf '%s\n' "$RULES" | grep -E '^(local |hostssl replication )' > /tmp/v3-hba
  fi
fi
exec postgres -D data -k /tmp -c listen_addresses='*' -c ssl=on -c ssl_cert_file=/keys/server.crt \
 -c ssl_key_file=/tmp/server.key -c synchronous_commit=on -c hot_standby=on -c hba_file=/tmp/v3-hba \
 -c "synchronous_standby_names=ANY 1 (sbi_b, sbi_c)" "$@"
"""


def prepare_candidate(call,pod,db,node,record,data):
    import v3
    layout = record["identity"]
    rules = []
    for other in [layout["db"],*layout["replicas"]]:
        if other["name"] == node["name"]:
            continue
        live = json.loads(call("get","node/"+other["name"],"-o","json"))
        cidr = ipaddress.ip_network(live["spec"]["podCIDR"])
        require(live["metadata"]["uid"]==other["uid"] and cidr.version==4 and
                cidr.is_private and cidr.prefixlen>0,"invalid V3 replication peer")
        rules.append(f"hostssl replication sbi_stream {cidr} scram-sha-256")
    db["command"][2] = V3_START
    db["env"].append(dict(name="RULES",value="\n".join(rules)))
    db["volumeMounts"].append(dict(name="keys",mountPath="/keys",readOnly=True))
    pod["volumes"].append(dict(name="keys",secret=dict(secretName=record["name"]+"-pg-keys",
        items=[dict(key=k,path=k) for k in ("server.crt","server.key")])))
    db["readinessProbe"] = {"exec":{"command":["pg_isready","-h","/tmp","-U","postgres"]},"periodSeconds":1}
    v3.attach_writer(pod,record,data)


def standby(call, name, node, owner, keys, source, system, supabase, *, starter=False, warm=None, v3=False, prepared=None):
    env = [dict(name="OWNER", value=owner)]
    volume = dict(name="data", mountPath="/store")
    init = dict(name="prepare", image=pg.IMAGE, imagePullPolicy="Never", command=["sh","-ec",INIT],
                env=env, volumeMounts=[volume], securityContext=dict(runAsUser=0, allowPrivilegeEscalation=False,
                capabilities={"drop":["ALL"], "add":["CHOWN","FOWNER","DAC_OVERRIDE"]}))
    extra = ["-c","config_file=/etc/postgresql/postgresql.conf","-c","data_directory=/store/data"] if supabase else []
    if v3:
        # Match recovery requirements of every V3 writer, independent of image defaults.
        extra += ["-c","max_connections=100","-c","wal_receiver_timeout=2s","-c","wal_retrieve_retry_interval=250ms"]
    if starter:
        # Detect a silent sender without weakening synchronous commit or replay checks.
        extra += ["-c","wal_receiver_timeout="+(STARTER_TIMEOUT if warm else LEGACY_TIMEOUT)]
    db = dict(name="postgres", image=pg.IMAGE, imagePullPolicy="Never",
              command=["sh","-ec",START,"standby",*extra],
              env=env+[dict(name="SOURCE",value=source),dict(name="SYSTEM_ID",value=system)],
              securityContext=dict(runAsUser=100, runAsGroup=101, allowPrivilegeEscalation=False, capabilities={"drop":["ALL"]}),
              resources=dict(requests=dict(cpu="500m", memory="512Mi")),
              volumeMounts=[volume,dict(name="replica", mountPath="/replica", readOnly=True)],
              readinessProbe={"exec":{"command":["sh","-ec",
                 'test "$(psql -XAtq -h /tmp -U postgres -c "SELECT pg_is_in_recovery()")" = t']}, "periodSeconds":3})
    labels = {"sbi-standby":name}
    pod = dict(nodeName=node["name"], automountServiceAccountToken=False, initContainers=[init], containers=[db],
               volumes=[dict(name="data", hostPath=dict(path=str(pg.ROOT/owner/name), type="DirectoryOrCreate")),
                        dict(name="replica",secret=dict(secretName=keys))])
    if prepared:
        require(v3 and not warm,"invalid standby mode")
        init["image"] = db["image"] = pg.reviewed_image(prepared[0])
        prepare_candidate(call,pod,db,node,*prepared)
        labels["sbi-writer"]=name
    if warm:
        record,peer,name = warm
        pod["volumes"][0]["hostPath"]["path"]=str(pg.ROOT/owner/name)
        prepare_writer(call,pod,db,record,peer)
        labels["sbi-writer"]=name
    elastic_host.create(call, "Deployment", name, owner, spec=dict(replicas=1, strategy=dict(type="Recreate"),
        selector=dict(matchLabels=labels), template=dict(metadata=dict(labels=labels), spec=pod)))
    if warm:
        def streaming():
            try:
                return sql(call,name,"supabase_admin","SELECT pg_is_in_recovery() AND EXISTS(SELECT FROM pg_stat_wal_receiver WHERE status='streaming')")=="t"
            except (ValueError,RuntimeError):
                return False
        wait(streaming)
    else:
        call("rollout","status","deployment/"+name,"--timeout=180s")


def verify_receivers(call, primary, name, cores, quorum, *, warm=None, receivers=None):
    expected = {}
    for node, suffix in zip(cores, ("b","c")):
        ref = receivers[len(expected)] if receivers else name+"-"+suffix
        rows = json.loads(call("get", "pods", "-l", "sbi-standby="+ref, "-o", "json"))["items"]
        active = [p for p in rows if not p["metadata"].get("deletionTimestamp")]
        if len(active) != 1:
            return False
        if warm:
            require(active[0]["metadata"]["labels"]["sbi-writer"]==warm,"wrong prepared writer")
            if not any(c["name"]=="postgres" and c.get("ready") and "running" in c["state"]
                       for c in active[0]["status"].get("initContainerStatuses",[])):
                return False
        elif not compute.nodes.topology._ready(active[0]):
            return False
        pod = active[0]
        require(pod["spec"]["nodeName"] == node["name"], "standby on unexpected node")
        expected["sbi_"+suffix] = pod["status"]["podIP"]
    rows = primary("""SELECT application_name,host(client_addr),usename,ssl,state,sync_state
        FROM pg_stat_replication JOIN pg_stat_ssl USING(pid)
        WHERE application_name IN ('sbi_b','sbi_c') OR usename='sbi_stream'""").splitlines()
    if len(cores) not in (1,2) or len(rows) != len(cores):
        return False
    for row in rows:
        app, ip, role, ssl, status, mode = row.split("|")
        if (expected.pop(app, None) != ip or role != "sbi_stream" or ssl != "t"
                or status != "streaming" or (quorum and mode != "quorum")):
            return False
    return not expected


def wait_replay(call,primary,name,peers,refs,system,quorum):
    """Use the same receiver identities and flush boundary for expansion and release."""
    import db_promote
    require(len(refs)==len(peers)==len(set(refs)) in (1,2) and all(refs)
            and re.fullmatch("[1-9][0-9]{0,19}",str(system)), "invalid replay target")
    floor=primary("SELECT pg_current_wal_flush_lsn()")
    db_promote._lsn(floor)
    def ready():
        return verify_receivers(call,primary,name,peers,quorum,receivers=refs) and all(
            sql(call,ref,"supabase_admin",f"""SELECT pg_is_in_recovery()
            AND current_setting('fsync')='on' AND NOT pg_is_wal_replay_paused()
            AND system_identifier={system} AND pg_last_wal_replay_lsn()>='{floor}'
            FROM pg_control_system()""")=="t" for ref in refs)
    wait(ready)
    return floor


def install(pool, record, journal, sync):
    call, data = pool.call, pool.data
    db, owner = record["database"], record["operation"]
    require(not db.get("shrink") and not data.get("shrinking"), "core retirement incomplete")
    require(not db.get("failover") or (db["failover"]["generation"]==db.get("single",{}).get("generation",0) and db["failover"]["phase"]=="watch"),
            "original replication configuration retired by failover")
    cores = data.get("cores", [])
    starter = pool.cfg.get("starter") is True
    require(not starter or sync, "starter requires synchronous replication")
    require(data.get("paused") and not data["pending"] and len(cores)==(1 if starter else 2) and db["phase"]=="bound"
            and record["name"] == pool.app and record["namespace"] == pool.ns
            and record["cluster"] == pool.cfg["cluster"] and compute.pin(db["node"]) == compute.pin(pool.cfg["anchor"])
            and re.fullmatch("[0-9a-f]{32}", owner), "invalid database or compute binding")
    pool.check_cores({n["name"]:n for n in compute.nodes.discover(call)}, cores)
    name = pool.app+"-pg"
    user = "supabase_admin" if db.get("supabase") else "postgres"
    def primary(q):
        return sql(call,name,user,q)
    def get(ref):
        return json.loads(call("get",ref,"-o","json"))
    keys = get("secret/"+name+"-keys")
    dep = get("deployment/"+name)
    svc = get("service/"+name)
    require(keys["metadata"]["uid"]==db["uid"] and all(obj["metadata"]["annotations"][pg.OWNER]==owner
            for obj in (dep,svc,keys)) and dep["spec"]["template"]["spec"]["nodeName"]==db["node"]["name"]
            and svc["spec"]["selector"]=={"sbi-elastic-pg":owner}, "database deployment changed")
    address = ipaddress.ip_address(svc["spec"]["clusterIP"])
    system = primary("SELECT system_identifier FROM pg_control_system() WHERE NOT pg_is_in_recovery()")
    current = primary("SHOW synchronous_standby_names")
    require(system.isdigit() and current in ("", SYNC), "unexpected primary")
    if sync or current:
        require(primary("SHOW synchronous_commit") in ("on", "remote_apply"), "unsafe synchronous_commit")
    identity = dict(system=system, cores=cores, deployment=dep["metadata"]["uid"], pool=data["operation"])
    if starter:
        identity["starter"] = True
    prior = db.get("single",{})
    require(not prior or prior["system"]==system, "single database identity changed")
    if starter and db.get("supabase") and record.get("project") and "replication" not in db:
        identity["warm"]=True
    elif starter and db.get("replication",{}).get("identity",{}).get("warm"):
        identity["warm"]=True
    warm = name+"-g"+str(prior.get("generation",0)+1) if identity.get("warm") else None
    state = db.setdefault("replication",dict(identity=identity,**prior.get("credentials",{})))
    require(state["identity"]==identity, "replication identity changed")
    journal.write(record)
    secret = name+"-stream"
    raw = call("get","secret/"+secret,"--ignore-not-found","-o","json")
    if not raw:
        require("uid" not in state, "restore replication secret")
        content = {"pass":base64.b64encode(("*:*:*:sbi_stream:"+secrets.token_hex(32)+"\n").encode()).decode(),
                   "ca":keys["data"]["server.crt"]}
        if db.get("supabase"):
            content["sodium"]=keys["data"]["sodium"]
        elastic_host.create(call,"Secret",secret,owner,immutable=True,data=content)
    obj = get("secret/"+secret)
    uid = obj["metadata"]["uid"]
    require(obj["immutable"] and obj["metadata"]["annotations"][pg.OWNER]==owner
            and state.get("uid",uid)==uid, "replication secret changed")
    state.update(uid=uid)
    journal.write(record)
    password = base64.b64decode(obj["data"]["pass"]).strip().split(b":")[-1]
    if "salt" not in state:
        require(not primary("SELECT 1 FROM pg_roles WHERE rolname='sbi_stream'"), "replication role already exists")
        state["salt"] = secrets.token_hex(16)
        journal.write(record)
    expected = verifier(password, bytes.fromhex(state["salt"]))
    if not primary("SELECT 1 FROM pg_roles WHERE rolname='sbi_stream'"):
        primary("CREATE ROLE sbi_stream LOGIN REPLICATION PASSWORD '"+expected+"'")
    require(primary("SELECT rolpassword FROM pg_authid WHERE rolname='sbi_stream'")==expected,
            "replication credentials changed")
    if prior and primary("SELECT NOT rolcanlogin AND rolreplication AND NOT rolsuper FROM pg_roles WHERE rolname='sbi_stream'")=="t":
        primary("ALTER ROLE sbi_stream LOGIN")
    require(primary("SELECT rolcanlogin AND rolreplication AND NOT rolsuper FROM pg_roles WHERE rolname='sbi_stream'")=="t",
            "invalid replication role")
    for core in cores:
        cidr = str(ipaddress.ip_network(get("node/"+core["name"])["spec"]["podCIDR"]))
        rule = "hostssl replication sbi_stream "+cidr+" scram-sha-256"
        call("exec","deployment/"+name,"-c","postgres","--","sh","-ec",
             'f=/store/data/pg_hba.conf; grep -Fxq "$1" "$f" || echo "$1" >>"$f"', "hba",rule)
    if starter:
        # A PostgreSQL fast shutdown waits for a silent walsender. The setting
        # is copied into each physical backup for the next term as well.
        sender_timeout = STARTER_TIMEOUT if warm else LEGACY_TIMEOUT
        primary("ALTER SYSTEM SET wal_sender_timeout = '"+sender_timeout+"'")
    require(primary("SELECT pg_reload_conf()")=="t","reload failed")
    if starter:
        wait(lambda: primary("SHOW wal_sender_timeout")==sender_timeout)
    for core, suffix in zip(cores, ("b","c")):
        source = (f"host={name}.{pool.ns}.svc.cluster.local hostaddr={address} port=5432 user=sbi_stream "
                  f"application_name=sbi_{suffix} sslmode=verify-full sslrootcert=/replica/ca passfile=/tmp/pass")
        standby(call,name+"-"+suffix,core,owner,secret,source,system,db.get("supabase"),starter=starter,
                warm=(record,db["node"],warm) if warm else None)
        print("standby",suffix,"ready",flush=True)
    barrier = primary("SELECT pg_current_wal_flush_lsn()")
    require(re.fullmatch("[0-9A-F]+/[0-9A-F]+",barrier),"invalid WAL position")
    def check():
        for suffix in ("b","c")[:len(cores)]:
            if sql(call,warm or name+"-"+suffix,user,"SELECT pg_is_in_recovery() AND pg_last_wal_replay_lsn()>='"+barrier+"'")!="t":
                return False
        return verify_receivers(call, primary, name, cores, False,warm=warm)
    wait(check)
    if sync and not current:
        pool.check_cores({n["name"]:n for n in compute.nodes.discover(call)}, cores)
        primary("ALTER SYSTEM SET synchronous_standby_names = '"+SYNC+"'")
        primary("SELECT pg_reload_conf()")
    if sync or current:
        wait(lambda: primary("SHOW synchronous_standby_names")==SYNC and
             verify_receivers(call, primary, name, cores, True,warm=warm))
    state["synchronous"] = bool(sync or current)
    state["verifiedLSN"]=barrier
    journal.write(record)


def wait(check):
    for _ in range(45):
        if check():
            return
        time.sleep(2)
    raise ValueError("replication convergence timed out")


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    for key in ("policy", "state", "host-state"):
        parser.add_argument("--"+key, required=True, type=Path)
    parser.add_argument("--kubeconfig", required=True)
    parser.add_argument("--synchronous", action="store_true")
    args = parser.parse_args()
    cfg = json.loads(args.policy.read_text(), object_pairs_hook=compute.unique)
    compute.validate(cfg)
    require("anchor" in cfg, "requires anchored pool")
    with checkpoint.locked(args.host_state) as journal, checkpoint.locked(args.state, blocking=True) as state:
        record = journal.read()
        require(record and record.get("database") and state.read(), "missing initialized database or pool")
        compute.workloads.render(record["namespace"],record["name"],"unused")
        call = compute.release.kubectl(args.kubeconfig,record["namespace"])
        require(json.loads(call("get","namespace/kube-system","-o","json"))["metadata"]["uid"] == cfg["cluster"],
                "cluster mismatch")
        pool = compute.Pool(call,state,cfg,record["namespace"],record["name"])
        install(pool,record,journal,args.synchronous)
        print("Physical replication verified at",record["database"]["replication"]["verifiedLSN"])


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, TypeError, OSError) as err:
        sys.exit("replication stopped: "+str(err))
