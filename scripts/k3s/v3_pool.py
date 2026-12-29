"""Private, per-project PgBouncer. Only the co-located database uses loopback."""
import re
import secrets
from urllib.parse import urlsplit

IMAGE = "edoburu/pgbouncer:v1.24.1-p1"
POOL_SIZES = {"authenticator":16, "supabase_auth_admin":8, "supabase_storage_admin":8}
MAX_BACKENDS = sum(POOL_SIZES.values())
MAX_CLIENTS = 256
INITIAL_POOL = "supabase-manager.io/initial-rest-pool"
MANAGED_POOL = "supabase-manager.io/managed-rest-pool"
ROLES = {"authenticator":"PGRST_DB_URI", "supabase_auth_admin":"authURI",
         "supabase_storage_admin":"storageURI"}


def rest_pool_per_replica(peak, initial=8):
    """Split the transaction backend quota at the HPA ceiling, not each CPU sample."""
    if type(peak) is not int or not 1 <= peak <= POOL_SIZES["authenticator"]:
        raise ValueError("invalid REST replica ceiling")
    if initial not in (8, POOL_SIZES["authenticator"]):
        raise ValueError("invalid initial REST pool")
    return min(initial, POOL_SIZES["authenticator"] // peak)


def configure_writer(spec, record):
    """Keep the original timeouts. Only new, opted-in installs use the full writer quota."""
    if "initialRestPool" not in record:
        return
    template = spec["template"]
    if (record["initialRestPool"] != POOL_SIZES["authenticator"] or spec["replicas"] != 1
            or not record["identity"].get("readPolicy", {}).get("eventualTables")):
        raise ValueError("invalid split REST binding")
    app, = template["spec"]["containers"]
    entry, = [e for e in app["env"] if e["name"] == "PGRST_DB_POOL"]
    size = str(record["initialRestPool"])
    if app["name"] != "rest" or entry["value"] != "8":
        raise ValueError("unexpected REST template")
    entry["value"] = size
    template["metadata"].setdefault("annotations", {})[INITIAL_POOL] = size
    if not fits_rest_budget(spec, 1):
        raise ValueError("PgBouncer client budget exceeded")


def fits_rest_budget(spec, peak):
    """Count one rollout pod, one listener per pod and the other service pools."""
    containers = spec["template"]["spec"]["containers"]
    rolling = spec.get("strategy", {}).get("rollingUpdate", {})
    if len(containers) != 1 or rolling.get("maxSurge") != 1:
        return False
    values = [e.get("value") for e in containers[0].get("env", []) if e["name"] == "PGRST_DB_POOL"]
    if len(values) != 1 or not re.fullmatch(r"[1-9][0-9]{0,8}", str(values[0])):
        return False
    reserve = 2 * (MAX_BACKENDS - POOL_SIZES["authenticator"]) + 1
    return peak > 0 and (peak + 1) * (int(values[0]) + 1) + reserve < MAX_CLIENTS


def configure(data):
    """Generate configuration inside the existing immutable database Secret."""
    data.setdefault("stats.password",secrets.token_hex(32).encode())
    users = []
    for role, key in [*ROLES.items(), ("v3_stats","stats.password")]:
        if role == "v3_stats":
            password = data[key].decode()
        else:
            uri = urlsplit(data[key].decode())
            if uri.username != role or uri.path != "/postgres":
                raise ValueError("unexpected pool role or database")
            password = uri.password
        if not re.fullmatch("[0-9a-f]{64}", password or ""):
            raise ValueError("invalid generated pool password")
        users.append(f'"{role}" "{password}"')
    # Keep each server role separate. Session clients use prepared statements,
    # LISTEN and session state. PostgREST uses transaction-local JWT claims.
    limits = []
    for role, count in POOL_SIZES.items():
        mode = "transaction" if role == "authenticator" else "session"
        limits.append(f"{role} = pool_mode={mode} max_user_connections={count}")
    config = f"""[databases]
postgres = host=127.0.0.1 port=5432 dbname=postgres

[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
unix_socket_dir =
auth_type = scram-sha-256
auth_file = /pool/pool.users
stats_users = v3_stats
client_tls_sslmode = require
client_tls_cert_file = /pool/server.crt
client_tls_key_file = /pool/server.key
server_tls_sslmode = disable
pool_mode = session
default_pool_size = {max(POOL_SIZES.values())}
min_pool_size = 0
reserve_pool_size = 0
max_db_connections = {MAX_BACKENDS}
max_client_conn = {MAX_CLIENTS}
max_prepared_statements = 100
query_wait_timeout = 10
server_idle_timeout = 60
ignore_startup_parameters = extra_float_digits,search_path
log_connections = 0
log_disconnections = 0

[users]
""" + "\n".join(limits)+"\n"
    for key,value in (("pool.ini",config),("pool.users","\n".join(users)+"\n")):
        if data.setdefault(key,value.encode()) != value.encode():
            raise ValueError("database pool settings changed")


def attach(pod,name,namespace,data):
    configure(data)
    pod["volumes"].append(dict(name="pool",secret=dict(secretName=name+"-pg-keys",
        items=[dict(key=k,path=k) for k in ("pool.ini","pool.users","server.crt","server.key")])))
    pod["containers"].append(dict(name="pgbouncer",image=IMAGE,imagePullPolicy="Never",
        command=["/usr/bin/pgbouncer","/pool/pool.ini"],
        ports=[dict(name="pool",containerPort=6432)],
        securityContext=dict(runAsUser=70,runAsGroup=70,runAsNonRoot=True,readOnlyRootFilesystem=True,
                             allowPrivilegeEscalation=False,capabilities={"drop":["ALL"]}),
        resources=dict(requests=dict(cpu="50m",memory="32Mi")),
        readinessProbe=dict(tcpSocket=dict(port=6432),periodSeconds=3,timeoutSeconds=2),
        volumeMounts=[dict(name="pool",mountPath="/pool",readOnly=True)]))

def backend_budget(maximum, reserved, direct, streams):
    """Postgres backends only. Never add PgBouncer clients to its server pool."""
    if any(type(x) is not int or x < 0 for x in (maximum,reserved,direct,streams)):
        raise ValueError("invalid database budget")
    # Realtime plus replacement, two synchronous peers, five async peers
    # and one bootstrap. Keep independent slots for operations during failover.
    fixed = dict(pool=MAX_BACKENDS, replication=max(8,streams), monitoring=2,
                 administration=4, backup=3, failover=5)
    available = maximum - reserved
    limit = available - sum(fixed.values()) - 10 - 1
    peak = sum(fixed.values()) + max(10,direct) + 10
    if peak >= available:
        raise ValueError(f"Database backend budget exceeded: peak {peak}, usable {available}, direct limit {limit}")
    return dict(peak=peak, usable=available, directLimit=limit, reserves=fixed)
