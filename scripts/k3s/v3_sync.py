"""V3 first-term provisioning. One writer plus two TLS physical receivers."""
import base64
import ipaddress
import json
import re
import secrets

from compute import require
import core_pg as ha
import elastic_host
import elastic_pg as pg


def hba(call, identity):
    peers = identity["replicas"]
    require(len(peers) == (1 if identity.get("starterRole") else 2), "unexpected synchronous candidates")
    nodes = [identity["db"], *peers]
    for field in ("name", "uid", "ip"):
        require(len({node[field] for node in nodes}) == len(nodes), "distinct database nodes required")
    networks = []
    for peer in peers:
        node = json.loads(call("get", "node/"+peer["name"], "-o", "json"))
        require(node["metadata"]["uid"] == peer["uid"], "replica node replaced")
        network = ipaddress.ip_network(node["spec"]["podCIDR"])
        require(network.version == 4 and network.is_private and network.prefixlen > 0 and
                not any(network.overlaps(n) for n in networks), "invalid replica Pod CIDR")
        networks.append(network)
    return [f"hostssl replication sbi_stream {n} scram-sha-256" for n in networks]


def bootstrap(data):
    # Install the role inside the initial local-only database bootstrap.
    # Creating it afterwards could wait forever on the first synchronous commit.
    require("stream.pass" not in data, "streaming credentials already initialized")
    password = secrets.token_hex(32).encode()
    verifier = ha.verifier(password, secrets.token_bytes(16))
    data["stream.pass"] = b"*:*:*:sbi_stream:" + password + b"\n"
    data["roles.sql"] += (
        f"\nCREATE ROLE sbi_stream LOGIN REPLICATION NOSUPERUSER PASSWORD '{verifier}';\n"
    ).encode()


def setup(call, record, journal, data):
    layout, owner = record["identity"], record["operation"]
    name, ns = record["name"]+"-pg", record["namespace"]
    peers = layout["replicas"]
    require(record["cluster"] == layout["cluster"] and len(peers) == 2, "unexpected V3 topology")

    def owned(ref):
        obj = json.loads(call("get",ref,"-o","json"))
        meta = obj["metadata"]
        require(meta["annotations"][pg.OWNER] == owner and not meta.get("deletionTimestamp"),
                "database resource replaced")
        return obj

    def primary(query):
        return ha.sql(call, name, "supabase_admin", query)

    service = owned("service/"+name)
    deployment = owned("deployment/"+name)
    labels = {"sbi-v3-database":owner}
    require(service["spec"]["selector"] == labels and
            deployment["spec"]["template"]["spec"]["nodeName"] == layout["db"]["name"],
            "unexpected writer binding")
    address = ipaddress.ip_address(service["spec"]["clusterIP"])
    system = primary("""SELECT system_identifier FROM pg_control_system()
        WHERE NOT pg_is_in_recovery() AND current_setting('fsync')='on'
        AND current_setting('full_page_writes')='on'
        AND current_setting('synchronous_commit') IN ('on','remote_apply')
        AND EXISTS(SELECT FROM pg_roles WHERE rolname='sbi_stream' AND rolcanlogin
            AND rolreplication AND NOT rolsuper)""")
    require(system.isdigit() and primary("SHOW synchronous_standby_names") == ha.SYNC,
            "unsafe synchronous writer")
    uid = deployment["metadata"]["uid"]
    service_uid = service["metadata"]["uid"]
    identity = dict(system=system, cores=peers, deployment=uid, service=service_uid)
    db = record.setdefault("database", dict(node=layout["db"], uid=record["keysUID"], supabase=True,
        phase="bound", replication=dict(identity=identity)))
    state = db["replication"]
    require(db["node"] == layout["db"] and db["uid"] == record["keysUID"] and
            state["identity"] == identity and db.get("failover",{}).get("generation",0) == 0 and
            db.get("failover",{}).get("phase","watch") == "watch", "replication binding changed")
    journal.write(record)
    secret = name+"-stream"
    credentials = {"pass":data["stream.pass"], "ca":data["ca.crt"], "sodium":data["sodium"]}
    if "uid" in state:
        require(owned("secret/"+secret)["metadata"]["uid"] == state["uid"], "stream secret replaced")
    elastic_host.create(call, "Secret", secret, owner, immutable=True,
                        data={k:base64.b64encode(v).decode() for k,v in credentials.items()})
    stream_uid = owned("secret/"+secret)["metadata"]["uid"]
    require(state.setdefault("uid",stream_uid) == stream_uid, "stream secret replaced")
    journal.write(record)

    for peer, suffix in zip(peers, ("b","c")):
        source = (f"host={name}.{ns}.svc.cluster.local hostaddr={address} port=5432 user=sbi_stream "
                  f"application_name=sbi_{suffix} sslmode=verify-full sslrootcert=/replica/ca passfile=/tmp/pass")
        ha.standby(call, name+"-"+suffix, peer, owner, secret, source, system, True, v3=True, prepared=(record,data))

    barrier = primary("SELECT pg_current_wal_flush_lsn()")
    require(re.fullmatch("[0-9A-F]+/[0-9A-F]+",barrier), "invalid writer WAL position")

    def ready():
        for suffix in ("b","c"):
            result = ha.sql(call, name+"-"+suffix, "supabase_admin",
                "SELECT pg_is_in_recovery() AND current_setting('fsync')='on' "
                f"AND system_identifier={system} AND pg_last_wal_replay_lsn()>='{barrier}' FROM pg_control_system()")
            if result != "t":
                return False
        return ha.verify_receivers(call, primary, name, peers, True)

    ha.wait(ready)
    state.update(synchronous=True, verifiedLSN=barrier)
    db.setdefault("failover", dict(generation=0, primary=name, receiverNames=[name+"-b",name+"-c"], anchor=layout["db"], followers=peers,
        path=str(pg.ROOT/owner), selector=labels, uid=uid, serviceUID=service_uid, phase="watch"))
    journal.write(record)
