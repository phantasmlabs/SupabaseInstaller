"""Managed Realtime peers. Never enroll an unreviewed Pod during an election.

The normal installer always creates the writer-bound singleton. A reviewed
pair uses its own closed-service bootstrap, per-Pod TLS and a journaled,
reversible maintenance transition. No backup ever restores a live cookie.
"""
import argparse
import base64
from copy import deepcopy
import hashlib
import ipaddress
import json
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tempfile
import time

if __name__=="__main__":
    sys.path.insert(0,str(Path(__file__).resolve().parent))

import runtime_catalog
import runtime_image
import business_signals
import capacity
import checkpoint
import compute_nodes
from compute import require
import core_pg
import mixed_capacity
import mixed_topology
import realtime_events
import realtime_member
import topology
import v3
import v3_apps
import v3_dual
import v3_recovery

def issue(ips,days=30):
    with tempfile.TemporaryDirectory() as tmp:
        root=Path(tmp)
        def ssl(*args):
            subprocess.run(["openssl",*args],cwd=root,check=True,stderr=subprocess.DEVNULL)
        ssl("req","-x509","-newkey","rsa:2048","-nodes","-days",str(days),"-subj","/CN=sbi-realtime",
            "-addext","basicConstraints=critical,CA:TRUE","-keyout","ca.key","-out","ca.crt")
        for ip in ips:
            ssl("req","-new","-newkey","rsa:2048","-nodes","-subj","/CN="+ip,"-keyout","node.key","-out","req")
            (root/"ext").write_text("basicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth,clientAuth\nsubjectAltName=IP:"+ip+",DNS:"+ip+"\n")
            ssl("x509","-req","-in","req","-CA","ca.crt","-CAkey","ca.key","-CAcreateserial",
                "-days",str(days),"-extfile","ext","-out","node.crt")
            yield {f:(root/f).read_bytes() for f in ("ca.crt","node.crt","node.key")}


TLS = """[
{server,[{certfile,"/tmp/rt/node.crt"},{keyfile,"/tmp/rt/node.key"},{cacertfile,"/tmp/rt/ca.crt"},
         {verify,verify_peer},{fail_if_no_peer_cert,true}]},
{client,[{certfile,"/tmp/rt/node.crt"},{keyfile,"/tmp/rt/node.key"},{cacertfile,"/tmp/rt/ca.crt"},
         {verify,verify_peer}]}].
"""


DRAIN="supabase-manager.io/realtime-drained"
PAIR="supabase-manager.io/realtime-pair"
LEGACY_BOOT="""umask 077
mkdir -m 700 /tmp/rt
while [ ! -f /tmp/rt/go ]; do sleep 1; done
export RELEASE_COOKIE=$(cat /tmp/rt/cookie)
exec /usr/bin/tini -s -g -- /app/bin/server"""
SLOTS={"supabase_realtime_messages_replication_slot_":"pgoutput","supabase_realtime_replication_slot_":"wal2json"}
SLOT_QUERY="""SELECT coalesce(json_agg(json_build_object('name',s.slot_name,'plugin',s.plugin,
 'temporary',s.temporary,'active',s.active,'database',s.database,'owner',host(a.client_addr),
 'tls',x.ssl,'retained',pg_wal_lsn_diff(pg_current_wal_lsn(),s.restart_lsn),
 'lag',pg_wal_lsn_diff(pg_current_wal_lsn(),CASE
   -- Realtime.Tenants.ReplicationConnection acknowledges keepalives with
   -- wal_end + 1. Only the reviewed driver's exact, three-way acknowledged
   -- offset can represent the end of the WAL actually sent. Never clamp lag.
   WHEN s.confirmed_flush_lsn>w.sent_lsn THEN CASE WHEN
     s.slot_name='supabase_realtime_messages_replication_slot_' AND s.plugin='pgoutput'
     AND a.application_name='realtime_replication_connection' AND a.backend_type='walsender'
     AND w.state='streaming' AND s.confirmed_flush_lsn=w.sent_lsn+1
     AND w.write_lsn=s.confirmed_flush_lsn AND w.flush_lsn=s.confirmed_flush_lsn
     AND w.replay_lsn=s.confirmed_flush_lsn THEN w.sent_lsn END
   ELSE s.confirmed_flush_lsn END),
 'status',s.wal_status) ORDER BY s.slot_name),'[]')
 FROM pg_replication_slots s LEFT JOIN pg_stat_activity a ON a.pid=s.active_pid
 LEFT JOIN pg_stat_ssl x ON x.pid=s.active_pid
 LEFT JOIN pg_stat_replication w ON w.pid=s.active_pid
 WHERE s.slot_type='logical' HAVING NOT pg_is_in_recovery()"""


def digest(value):
    return hashlib.sha256(json.dumps(value,sort_keys=True,separators=(",",":")).encode()).hexdigest()


def sql(call,r,statement):
    return core_pg.sql(call,r["database"]["failover"]["primary"],"supabase_admin",statement)


def logical_slots(rows,hosts,*,pair=False,observe=False):
    """A slot retained by a different tenant or address is never reset or dropped."""
    known={}
    for row in rows:
        name=row["name"]
        if observe and not pair and not name.startswith("supabase_realtime"):
            continue
        require(name in SLOTS and name not in known and row["plugin"]==SLOTS[name] and
                row["database"]=="postgres" and row["temporary"] is True and row["active"] is True and
                row["tls"] is True and row["owner"] in hosts and row["status"] in ("reserved","extended")
                and all(type(row[k]) is int and row[k]>=0 for k in ("retained","lag")),
                "logical replication slot ownership conflict")
        known[name]=row
    require(not pair or known.keys()==SLOTS.keys(),"incomplete CDC ownership")
    return dict(slots=len(known),owners=sorted({s["owner"] for s in known.values()}),
                retained=max((s["retained"] for s in known.values()),default=0),
                lag=max((s["lag"] for s in known.values()),default=0),
                owner=known.get("supabase_realtime_replication_slot_",{}).get("owner"))


def check_wal(proof):
    require(proof["retained"]<64*1024*1024 and proof["lag"]<1024*1024,
            "Realtime WAL retention requires review")


def paired_template(r,original,*,legacy=False):
    import project_services
    result=deepcopy(original)
    pod=result["template"]["spec"]
    app,=pod["containers"]
    dep={"spec":original}
    project_services.edits(dep,"realtime",app["image"])
    require(original["replicas"]==1 and original["strategy"]=={"type":"Recreate"}
            and pod.get("nodeName")==r["identity"]["db"]["name"] and not pod.get("affinity")
            and not pod.get("hostNetwork") and not pod.get("initContainers") and not app.get("envFrom")
            and not app.get("args") and pod.get("automountServiceAccountToken") is False,
            "unreviewed Realtime singleton")
    env={v["name"]:v for v in app["env"]}
    require(len(env)==len(app["env"]) and env["DB_USER"]["value"]=="supabase_admin" and
            env["DB_HOST"]["value"]==r["name"]+"-pg."+r["namespace"]+".svc.cluster.local"
            and env["SEED_SELF_HOST"]["value"]=="true","unexpected Realtime environment")
    values=dict(ERL_AFLAGS="-proto_dist inet_tls -ssl_dist_optfile /tmp/rt/tls.conf +S 2 "
                "-kernel inet_dist_listen_min 9100 inet_dist_listen_max 9100",
                REGION="us-east-1",REGION_MAPPING='{"us-east-1":"us-east-1"}',
                SEED_SELF_HOST="false",CLUSTER_STRATEGIES="POSTGRES",GEN_RPC_SSL_SERVER_PORT="6369",
                GEN_RPC_CERTFILE="/tmp/rt/node.crt",GEN_RPC_KEYFILE="/tmp/rt/node.key",
                GEN_RPC_CACERTFILE="/tmp/rt/ca.crt",DB_POOL_SIZE="3")
    require(not ({"POD_IP","RELEASE_COOKIE","RELEASE_NODE","RELEASE_DISTRIBUTION"} |
                 (values.keys()-{"ERL_AFLAGS","SEED_SELF_HOST"})).intersection(env),
            "existing clustering configuration")
    for key,field in (("DB_PASSWORD","admin"),("DB_ENC_KEY","realtimeKey"),
                      ("API_JWT_SECRET","PGRST_JWT_SECRET"),("SECRET_KEY_BASE","base")):
        require(env[key]["valueFrom"]["secretKeyRef"]==dict(name=r["name"]+"-realtime-keys",key=field),
                "Realtime credential reference changed")
    app["command"]=["sh","-ec",LEGACY_BOOT if legacy else realtime_member.BOOT]
    app["env"]=[v for v in app["env"] if v["name"] not in values]+[dict(name=k,value=v) for k,v in values.items()]
    app["env"].append(dict(name="POD_IP",valueFrom=dict(fieldRef=dict(apiVersion="v1",fieldPath="status.podIP"))))
    pod.pop("nodeName")
    pod["affinity"]=v3_dual._affinity(r,"realtime")
    result["replicas"]=2
    result["template"]["metadata"].setdefault("annotations",{})[PAIR]=r["operation"]
    return result


def compact_template(r,single):
    """Reconstruct the existing compact template for exact comparison only."""
    layout=r["identity"]
    require(layout.get("compactMixed") is True and layout["starterRole"]=="mixed"
            and layout.get("witness") and len(layout["replicas"])==1,"compact mixed pair required")
    dual=paired_template(r,single)
    app,=dual["template"]["spec"]["containers"]
    require(app["image"]=="supabase/realtime:v2.102.3" and
            all(e["name"]!="RELEASE_MODE" for e in app["env"]),"unsupported compact runtime")
    flags,=[e for e in app["env"] if e["name"]=="ERL_AFLAGS"]
    flags["value"]+=" +MMmcs 0 +Mummbcs 256 +Musmbcs 256 +Mulmbcs 1024"
    app["env"].append(dict(name="RELEASE_MODE",value="interactive"))
    return dual


def registered_template(r,state):
    original=paired_template(r,state["single"])
    if state["dual"]==original:
        return original
    optimized=compact_template(r,state["single"])
    require(state["dual"]==optimized,"unreviewed paired template")
    return optimized


def owned(call,r,kind):
    obj=v3_dual.owned(call,r,kind,r["name"]+"-realtime")
    meta=obj["metadata"]
    require(meta["resourceVersion"] and not meta.get("ownerReferences") and
            topology.AUTOSCALE not in meta["annotations"],"concurrent Realtime controller")
    return obj


def verify_image(r,dep,node,pod,tag,lock,status):
    # A config ID alone cannot identify the ordered compressed layers.
    require(status["imageID"].removeprefix("docker-pullable://")!=lock["config"],
            "Realtime requires a manifest or index digest")
    if runtime_catalog.matches_image(lock,tag,status):
        return
    # Older offline installations imported a Docker schema-2 manifest. Only
    # the registered local singleton may use this proof, never a second peer.
    require(not r.get("realtimePair"),"Realtime peer conversion is unsupported")
    runtime_image.verify_singleton(r,dep,node,pod,tag,lock,status,"realtime")


def identified_pods(call,r,dep,ready=True):
    ref=r["name"]+"-realtime"
    selector="sbi-v3-app="+ref
    rs={o["metadata"]["uid"] for o in topology._items(call,"replicasets","-l",selector)
        if capacity._owner(o,"Deployment")==dep["metadata"]["uid"] and not o["metadata"].get("deletionTimestamp")}
    result={}
    template=dep["spec"]["template"]["spec"]
    catalog,_=runtime_catalog.catalog()
    nodes={n["metadata"]["name"]:n for n in topology._items(call,"nodes")}
    for item in topology._items(call,"pods","-l",selector):
        m=item["metadata"]
        host=item["spec"].get("nodeName")
        require(capacity._owner(item,"ReplicaSet") in rs and host not in result and
                m["namespace"]==r["namespace"] and not m.get("deletionTimestamp") and
                item["status"]["phase"]=="Running" and (not ready or topology._ready(item)),
                "Realtime pod ownership or placement conflict")
        app,=item["spec"]["containers"]
        require(app["name"]=="realtime" and app==template["containers"][0]
                and m["uid"] and not item["spec"].get("hostNetwork") and not item["spec"].get("initContainers")
                and not item["spec"].get("ephemeralContainers") and item["spec"]["automountServiceAccountToken"] is False
                and item["spec"]["volumes"]==template["volumes"],"Realtime pod changed")
        node=nodes[host]
        info=node["status"]["nodeInfo"]
        lock=runtime_catalog.pin(catalog,info["operatingSystem"]+"/"+info["architecture"],app["image"])
        status,=item["status"]["containerStatuses"]
        require(status["name"]=="realtime" and status["containerID"] and "running" in status["state"],
                "Realtime container is not running")
        verify_image(r,dep,node,item,app["image"],lock,status)
        ip=ipaddress.IPv4Address(item["status"]["podIP"])
        require(ip.is_private and not ip.is_loopback and not ip.is_link_local and
                ip in ipaddress.IPv4Network(node["spec"]["podCIDR"]),"unexpected Realtime address")
        result[host]=dict(name=m["name"],uid=m["uid"],ip=str(ip),container=status["containerID"])
    require(len(result)==dep["spec"]["replicas"]==len({v["ip"] for v in result.values()}),"missing Realtime replica")
    return result


def pods(call,r,dep,ready=True):
    result=identified_pods(call,r,dep,ready)
    if len(result)==2:
        require(set(result)==set(v3_dual._nodes(r)),"Realtime peers must occupy distinct registered hosts")
    if len(result)==1:
        require(set(result)=={r["identity"]["db"]["name"]},"unregistered Realtime singleton")
    return result


def before_writer_restart(call,r,dep):
    """A singleton can exit when PostgreSQL disconnects. Drain before the writer changes."""
    spec=dep["spec"]
    require(spec["replicas"]==1 and spec["strategy"]["type"]=="Recreate"
            and spec["selector"]==dict(matchLabels={"sbi-v3-app":r["name"]+"-realtime"})
            and PAIR not in spec["template"]["metadata"].get("annotations",{}),
            "expected the registered Realtime singleton")
    # A promoted writer can have a different Realtime host. Use the reviewed
    # Deployment placement, never transplant the original pair's host rule.
    pins=identified_pods(call,r,dep)
    seats=runtime_catalog.seats(spec["template"]["spec"])
    require(len(pins)==1 and (seats==[None] or set(pins)<=set(seats))
            and clients(call,pins)==0,"drain Realtime sessions before restarting PostgreSQL")
    check_wal(slot_sample(call,r,pins,False))
    require(identified_pods(call,r,dep)==pins,"Realtime singleton changed before drain")


def slot_sample(call,r,peers,pair):
    return logical_slots(json.loads(sql(call,r,SLOT_QUERY)),{p["ip"] for p in peers.values()},pair=pair)


def membership(call,pins):
    require(len(pins)==2,"two Realtime peers required")
    ips=sorted(x["ip"] for x in pins.values())
    for member in pins.values():
        # Ask the current BEAM node for present membership. Startup logs alone
        # are not proof that a partition has healed.
        actual=call("exec","pod/"+member["name"],"-c","realtime","--",*business_signals.realtime_rpc(
                    "IO.puts(Enum.join(Enum.sort(Enum.map([node() | Node.list()], &Atom.to_string/1)),\",\"))",True),
                    timeout=6).decode().strip()
        require(actual==",".join("realtime@"+ip for ip in ips),"Realtime membership incomplete")
    return ips


def verify_pools(call,r,pins):
    ips=membership(call,pins)
    raw=sql(call,r,"""SELECT json_build_array(
        (SELECT array_agg(external_id) FROM _realtime.tenants),
        (SELECT count(DISTINCT application_name) FROM pg_stat_activity WHERE application_name LIKE 'cluster_node_%'),
        array_agg(host(client_addr) ORDER BY host(client_addr)),bool_and(ssl))
        FROM pg_stat_activity JOIN pg_stat_ssl USING(pid) WHERE application_name='supabase_mt_realtime'""")
    tenants,discovery,connections,secure=json.loads(raw)
    require(tenants==["realtime-dev"] and discovery==2 and secure is True and
            connections==sorted(ips*3),"Realtime tenant, discovery or pool conflict")


def evidence(call,r,pins):
    verify_pools(call,r,pins)
    slots=slot_sample(call,r,pins,True)
    check_wal(slots)
    return slots


# Both reviewed Realtime versions start the tenant connection and the CDC
# driver on demand. The closed Service cannot receive a WebSocket join.
# Use the same tenant APIs locally, without creating a subscription, changing
# a publication, passing a JWT, or exposing tenant settings in the reply.
START_CDC = """
id = "realtime-dev"
tenant = Realtime.Tenants.Cache.get_tenant_by_external_id(id)
with %{external_id: ^id, postgres_cdc_default: "postgres_cdc_rls"} <- tenant,
     {:ok, Extensions.PostgresCdcRls} <- Realtime.PostgresCdc.driver(tenant.postgres_cdc_default),
     %{"region" => "us-east-1"} <- Realtime.PostgresCdc.filter_settings(tenant.postgres_cdc_default, tenant.extensions),
     {:ok, _} <- Realtime.Tenants.Connect.lookup_or_start_connection(id) do
  case Realtime.PostgresCdc.connect(Extensions.PostgresCdcRls, %{"region" => "us-east-1", "id" => id}) do
    {:ok, _} -> IO.puts("SBI_CDC_RESPONSE:ready")
    nil -> IO.puts("SBI_CDC_RESPONSE:starting")
    _ -> IO.puts("SBI_CDC_RESPONSE:blocked")
  end
else
  _ -> IO.puts("SBI_CDC_RESPONSE:blocked")
end
"""


def start_cdc(call,r,pins,*,idle=False):
    """An approved transition may start missing temporary slots. Never reset an existing slot."""
    def ready(expect_empty=False):
        sample=slot_sample(call,r,pins,False)
        check_wal(sample)
        if expect_empty:
            require(sample["slots"]==0,"CDC ownership changed after review")
        return sample["slots"]==len(SLOTS)
    if not ready(idle):
        member=pins[sorted(pins)[0]]
        # Elixir can also log a warning on stdout during first connection.
        # Correlate the single reply and still require independent SQL proof.
        marker="sbi_cdc_"+secrets.token_hex(16)
        result=call("exec","pod/"+member["name"],"-c","realtime","--",
                    *business_signals.realtime_rpc(START_CDC.replace("SBI_CDC_RESPONSE",marker),True),timeout=30)
        replies=[line for line in result.splitlines() if line.startswith(marker.encode())]
        require(replies in ([(marker+":ready").encode()],[(marker+":starting").encode()]),
                "Realtime CDC startup rejected")
        # The driver may have started asynchronously. Only wait for SQL
        # evidence, never replay the RPC on an unknown result.
        core_pg.wait(ready)
    check_wal(slot_sample(call,r,pins,True))


def observation(call,r,dep,members,service,endpoints):
    """A read failure is independent of the physical replication sample."""
    state=r.get("realtimePair",{})
    phase=state.get("phase","single")
    if phase not in ("single","maintenance","paired"):
        return dict(phase="transition")
    count=2 if phase=="paired" else 1
    pins={p["spec"]["nodeName"]:dict(name=p["metadata"]["name"],uid=p["metadata"]["uid"],
        ip=p["status"]["podIP"],container=p["status"]["containerStatuses"][0]["containerID"]) for p in members}
    require(len(pins)==len(members)==dep["spec"]["replicas"]==count and all(topology._ready(p) for p in members)
        and endpoints=={p["uid"] for p in pins.values()} and service["spec"]["selector"]==dep["spec"]["selector"]["matchLabels"],
        "Realtime routing not confirmed")
    result=dict(phase=phase)
    if phase=="paired":
        require(pins==state["members"] and dep["metadata"]["uid"]==state["proof"]["uid"] and
                service["metadata"]["uid"]==state["proof"]["serviceUID"] and service["spec"]==state["route"]
                and dep["spec"]==state["dual"],"Realtime peer changed")
        membership(call,pins)
        result["certificateDays"]=int((state["expires"]-time.time())//86400)
    else:
        maintenance(call,r,dep)
    writer=r.get("database",{}).get("failover",{}).get("primary",r["name"]+"-pg")
    report=logical_slots(json.loads(core_pg.sql(call,writer,"supabase_admin",SLOT_QUERY)),
                         {p["ip"] for p in pins.values()},pair=count==2,observe=True)
    return dict(result,slots=report["slots"],retainedBytes=report["retained"],lagBytes=report["lag"])


def guarded_network(call,r):
    import v3_isolation as net
    ref=r["name"]+"-isolate-realtime"
    policies=topology._items(call,"networkpolicies")
    # Never introduce an unreviewed listener. Existing projects prepare the
    # peer-only paths during their explicit isolation rollout.
    policy,=[p for p in policies if p["metadata"]["name"]==ref]
    selector={"sbi-v3-app":r["name"]+"-realtime"}
    expected=net.labels(selector)
    spec=policy["spec"]
    meta=policy["metadata"]
    require(meta["annotations"][net.entry.OWNER]==r["operation"] and meta["namespace"]==r["namespace"]
            and not meta.get("deletionTimestamp") and spec["podSelector"]==expected["podSelector"]
            and set(spec["policyTypes"])=={"Ingress","Egress"} and
            net.rule("from",[expected],4369,6369,9100) in spec["ingress"] and
            net.rule("to",[expected],4369,6369,9100) in spec["egress"],"review Realtime peer isolation first")
    for p in policies:
        m=p["metadata"]
        ps=p["spec"]
        require(m["namespace"]==r["namespace"] and m["annotations"][net.entry.OWNER]==r["operation"]
                and not m.get("deletionTimestamp") and not m.get("ownerReferences"),"foreign network policy")
        if p==policy:
            for direction,k in (("ingress","from"),("egress","to")):
                for rule in ps[direction]:
                    if rule==net.rule(k,[expected],4369,6369,9100):
                        continue
                    require(rule.get(k) and rule.get("ports") and
                            all(port.get("port") in ((4000,) if direction=="ingress" else (53,5432))
                                and "endPort" not in port for port in rule["ports"]),"unexpected peer exposure")
            continue
        sel=ps["podSelector"]
        if sel.get("matchExpressions"):
            require(m["name"]==r["name"]+"-isolate-prepared" and
                    sel==dict(matchExpressions=[dict(key=k,operator="Exists") for k in ("sbi-standby","sbi-writer")]),
                    "unexpected policy selector")
        elif all(selector.get(k)==v for k,v in sel.get("matchLabels",{}).items()):
            require(not ps.get("ingress") and not ps.get("egress"),"additional policy selects Realtime")
    return {p["metadata"]["name"]:[p["metadata"]["uid"],p["metadata"]["resourceVersion"],digest(p["spec"])]
            for p in policies}


def hba(call,r):
    ref="deployment/"+r["database"]["failover"]["primary"]
    require(sql(call,r,"SHOW hba_file")=="/tmp/v3-hba","unmanaged PostgreSQL client controls")
    data=call("exec",ref,"-c","postgres","--","sh","-ec",'''cd /store
test "$(cat owner)" = "$OWNER"
test ! -e v3-frozen
test -f v3-rules
test ! -L v3-rules
test -f /tmp/v3-hba
test ! -L /tmp/v3-hba
cmp -s v3-rules /tmp/v3-hba
cat /tmp/v3-hba''')
    require(data and len(data)<65536 and b"\0" not in data,"invalid HBA data")
    return data


def pin_hba(r,original,addresses):
    rule=v3.client_rules(r["identity"])[-1].encode()
    clients=[row for row in original.splitlines() if row.startswith(b"hostssl postgres supabase_admin ")]
    cidr=ipaddress.IPv4Network(r["identity"]["cidr"])
    external=[ip for ip in map(ipaddress.IPv4Address,addresses) if ip not in cidr]
    require(clients==[rule] and len(set(addresses))==2 and len(external)==1 and external[0].is_private,
            "conflicting Realtime access rule")
    # Studio uses the same administrative role on the original app host.
    # Keep its exact existing ACL. Only the new peer gets an additional /32.
    new=rule+("\nhostssl postgres supabase_admin "+str(external[0])+"/32 scram-sha-256").encode()
    return b"".join(new+row[len(rule):] if row.rstrip(b"\r\n")==rule else row
                    for row in original.splitlines(keepends=True))


def replace_hba(call,r,before,after):
    require(hba(call,r)==before,"PostgreSQL access policy changed")
    loaded=sql(call,r,"SELECT extract(epoch from pg_conf_load_time())")
    require(re.fullmatch(r"[0-9]+[.][0-9]+",loaded),"unverified PostgreSQL reload timestamp")
    script="""set -eu
umask 077
cd /store
test "$(cat owner)" = "$OWNER"
test ! -e v3-frozen
dir=$(mktemp -d /tmp/sbi-rt.XXXXXX)
temp=$(mktemp /store/sbi-rt.XXXXXX)
trap 'rm -f "$dir/check" "$dir/next" "$temp"; rmdir "$dir"' EXIT
IFS= read -r current
IFS= read -r replacement
printf %s "$current" | base64 -d > "$dir/check"
printf %s "$replacement" | base64 -d > "$dir/next"
test -f /tmp/v3-hba
test ! -L /tmp/v3-hba
test -f v3-rules
test ! -L v3-rules
cp "$dir/next" "$temp"
cmp -s "$dir/check" v3-rules
cmp -s "$dir/check" /tmp/v3-hba
mv "$temp" v3-rules
sync
mv "$dir/next" /tmp/v3-hba
"""
    call("exec","-i","deployment/"+r["database"]["failover"]["primary"],"-c","postgres","--","sh","-ec",script,
         body=base64.b64encode(before)+b"\n"+base64.b64encode(after)+b"\n")
    require(hba(call,r)==after and sql(call,r,"SELECT pg_reload_conf()")=="t","PostgreSQL access policy not confirmed")
    core_pg.wait(lambda:sql(call,r,"SELECT extract(epoch from pg_conf_load_time())>"+loaded)=="t")
    require(sql(call,r,"SELECT count(*) FROM pg_hba_file_rules WHERE error IS NOT NULL")=="0"
            and hba(call,r)==after,"PostgreSQL access policy rejected")


def change(call,r,kind,current,spec,*,dry=False):
    m=current["metadata"]
    patch=[dict(op="test",path="/metadata/"+k,value=m[k]) for k in ("uid","resourceVersion")]
    patch+=[dict(op="test",path="/metadata/annotations/"+v3_dual.OWNER.replace("/","~1"),value=r["operation"]),
            dict(op="test",path="/spec",value=current["spec"]),dict(op="replace",path="/spec",value=spec)]
    args=("--dry-run=server",) if dry else ()
    updated=json.loads(call("patch",kind+"/"+m["name"],"--type=json","--patch-file=/dev/stdin",
                            "-o","json",*args,body=json.dumps(patch).encode()))
    require(updated["metadata"]["uid"]==m["uid"] and updated["spec"]==spec,"Realtime admission changed")
    return updated


def clients(call,members):
    total=0
    for pin in members.values():
        count=call("exec","pod/"+pin["name"],"-c","realtime","--",
                   *business_signals.realtime_rpc(business_signals.CONNECTIONS,len(members)==2),timeout=6).strip()
        require(re.fullmatch(rb"[0-9]{1,10}",count),"unverified Realtime sessions")
        total+=int(count)
    return total


def supported(r):
    state=r["database"]["failover"]
    layout=r["identity"]
    witness=layout.get("witness")
    require(layout.get("starterRole")=="mixed" and len(layout["replicas"])==1 and
            state["phase"]=="watch" and not any(state.get(k) for k in
                ("failures","suspected","external","retiring")) and
            ((state["generation"]==0 and state["primary"]==r["name"]+"-pg") or
             (witness and state["generation"]>0))
            and not r.get("migration") and not layout.get("readers"),"unstable Realtime writer")
    if witness is None:
        require(not state.get("armed"),"unexpected controller on two nodes")
    else:
        require(state.get("armed") and mixed_topology.writer(r) and
                state["armed"]["system"]==r["database"]["replication"]["identity"]["system"]
                and len(state["receiverNames"])==1 and set(state["receiverNames"])==
                set(state["armed"]["uids"])==set(state["armed"]["started"]),
                "unverified synchronous controller")
        nodes=[layout["db"],layout["replicas"][0],witness]
        require(all(len({n.get(k) for n in nodes if n.get(k)})==3 for k in ("uid","name","ip")),
                "duplicate or incomplete voter registration")



def base_proof(call,r):
    import project_scaling
    supported(r)
    if r["identity"].get("witness"):
        import starter_evolve
        starter_evolve.guard(call,r["identity"],r["operation"])
        starter_evolve.live_witness(call,r["identity"])
        mixed_topology.election(call,r)
        for ref in r["database"]["failover"]["receiverNames"]:
            candidate=v3_dual.owned(call,r,"deployment",ref)
            expected=r["database"]["failover"]["armed"]["uids"][ref]
            db,=[c for c in candidate["spec"]["template"]["spec"]["containers"] if c["name"]=="postgres"]
            require(candidate["metadata"]["uid"]==expected and db["command"][2]==core_pg.V3_START,
                    "candidate needs persistent Realtime rule support")
    state=r["database"]["failover"]
    v3_recovery.source(call,r)
    v3_recovery.verify_bound_writer(call,r)
    v3_dual._writer(call,r)
    mixed_capacity.exclusive(call,r)
    dep,svc=owned(call,r,"deployment"),owned(call,r,"service")
    label={"sbi-v3-app":r["name"]+"-realtime"}
    require(dep["spec"]["selector"]==dict(matchLabels=label) and not dep["spec"].get("paused")
            and svc["spec"]["type"]=="ClusterIP" and not svc["spec"].get("publishNotReadyAddresses")
            and len(svc["spec"]["ports"])==1 and svc["spec"]["ports"][0]["port"]==4000
            and svc["spec"]["ports"][0]["targetPort"]==4000,"unexpected Realtime service")
    keys=v3_dual.owned(call,r,"secret",r["name"]+"-realtime-keys")
    pg=v3_dual.owned(call,r,"secret",r["name"]+"-pg-keys")
    require(keys["immutable"] and pg["immutable"] and all(keys["data"][k]==pg["data"][k]
            for k in ("admin","PGRST_JWT_SECRET","ca.crt","realtimeKey","base")),"Realtime credentials differ")
    image=dep["spec"]["template"]["spec"]["containers"][0]["image"]
    images=runtime_catalog.evidence(topology._items(call,"nodes"),[(n,{image}) for n in v3_dual._nodes(r)])
    project_scaling.check_database(call,state["primary"])
    return dep,svc,dict(identity=v3_recovery.bind(r),system=r["database"]["replication"]["identity"]["system"],
        primary=state["uid"],uid=dep["metadata"]["uid"],serviceUID=svc["metadata"]["uid"],
        credentialUID=keys["metadata"]["uid"],network=guarded_network(call,r),images=images)


class MemberCapacityError(ValueError):
    def __init__(self,reason):
        super().__init__("insufficient Realtime headroom")
        self.reason=reason


class IdleCapacityError(MemberCapacityError):
    pass


def check_capacity(call,r,*,idle=False,quiet=False):
    # Read-only planning performs a burst of local kubectl calls. Start a
    # fixed measurement window AFTER those probes, before reserving the
    # controller. Never retry a failed reading or wait inside maintenance.
    since=None
    if quiet and r["identity"].get("compactMixed") is True:
        since=time.time()
        time.sleep(22)

    entries={n["name"]:(n,obj) for n,obj in compute_nodes._inventory(call)}
    # Idle CDC uses the two original processes. Replacement still needs a full member.
    in_place=idle and r["identity"].get("compactMixed") is True
    refusal=IdleCapacityError if in_place else MemberCapacityError
    required=mixed_capacity.RESERVE_MIB+(0 if in_place else 256)
    for node in [r["identity"]["db"],r["identity"]["replicas"][0]]:
        live,obj=entries[node["name"]]
        require(live["uid"]==node["uid"] and live["ip"]==node["ip"] and live["schedulable"],
                "Realtime host changed")
        if since is not None:
            reading=mixed_capacity.sample(call,obj)
            # An old kubelet window cannot authorize even a lightly loaded host.
            if min(reading.cpu_time,reading.memory_time)<since+10:
                raise refusal("sample")
            cpu,used,free=reading[:3]
        else:
            cpu,used,free=mixed_capacity.read(call,obj)
        if not free>=required:
            raise refusal("memory")
        if not used<=cpu*.75:
            raise refusal("cpu")


def verified_members(call,r):
    state=r.get("realtimePair",{})
    require(state.get("phase")=="paired","Realtime handoff incomplete")
    dep,svc,proof=base_proof(call,r)
    require(proof==state["proof"] and dep["spec"]==state["dual"] and svc["spec"]==state["route"]
            and hba(call,r)==base64.b64decode(state["rules"],validate=True),"Realtime pair drift")
    pins=pods(call,r,dep)
    require(pins==state["members"] and time.time()<state["expires"],"Realtime peer or certificate changed")
    if "fingerprints" in state:
        require(set(state["fingerprints"])==set(pins) and all(
            realtime_member.inspect(call,state,host).startswith("running ") for host in pins),
            "unconfirmed Realtime process")
    return dep,pins


def verify_active(call,r):
    dep,pins=verified_members(call,r)
    slots=evidence(call,r,pins)
    require(pods(call,r,dep)==pins,"Realtime peer changed during inspection")
    return slots


def idle_tenant(call,r,pins):
    """Bind both caches and both database rows without exporting tenant settings."""
    row=json.loads(sql(call,r,"""BEGIN READ ONLY; SET LOCAL search_path=pg_catalog;
        SELECT json_build_array(t.id,e.id,t.max_concurrent_users,
            encode(sha256(convert_to(jsonb_build_array(t,t.xmin,e,e.xmin)::text,'UTF8')),'hex'))
        FROM _realtime.tenants t JOIN _realtime.extensions e ON e.tenant_external_id=t.external_id
        WHERE NOT pg_is_in_recovery() AND t.external_id='realtime-dev' AND t.suspend IS FALSE
            AND t.postgres_cdc_default='postgres_cdc_rls' AND e.type='postgres_cdc_rls'
            AND (SELECT count(*) FROM _realtime.tenants)=1
            AND (SELECT count(*) FROM _realtime.extensions)=1; COMMIT;"""))
    ident,extension,limit,fingerprint=row
    require(type(limit) is int and limit>0 and re.fullmatch("[0-9a-f]{64}",fingerprint),
            "invalid CDC tenant")
    expression="""
t = Realtime.Tenants.Cache.get_tenant_by_external_id("realtime-dev")
%{external_id: "realtime-dev", suspend: false, postgres_cdc_default: "postgres_cdc_rls",
  extensions: [%{type: "postgres_cdc_rls"} = e]} = t
true = Realtime.Crypto.decrypt!(t.jwt_secret) == System.fetch_env!("API_JWT_SECRET")
%{"region" => "us-east-1"} = Realtime.PostgresCdc.filter_settings(t.postgres_cdc_default, t.extensions)
IO.write(t.id <> ":" <> e.id <> ":" <> Integer.to_string(t.max_concurrent_users))"""
    for pin in pins.values():
        result=call("exec","pod/"+pin["name"],"-c","realtime","--",
                    *business_signals.realtime_rpc(expression,True),timeout=8)
        require(result.decode().strip()==f"{ident}:{extension}:{limit}","Realtime tenant cache changed")
    return fingerprint


def idle_review(call,r,pins):
    require("fingerprints" in r["realtimePair"] and verified_members(call,r)[1]==pins,
            "expected unchanged supervised peers")
    verify_pools(call,r,pins)
    tenant=idle_tenant(call,r,pins)
    require(clients(call,pins)==0,"active Realtime clients")
    sample=slot_sample(call,r,pins,False)
    check_wal(sample)
    # wal2json can exit before pgoutput. Reusing a connection still draining
    # on its old idle timer can give a momentary, misleading two-slot result.
    require(sample["slots"]==0,"wait for both temporary CDC slots to exit naturally")
    return dict(tenant=tenant,slots=0)


def endpoints(call,r,svc,members):
    """Reject a second EndpointSlice writer, even during maintenance."""
    expected={p["uid"]:p["ip"] for p in members.values()}
    actual={}
    for item in topology._items(call,"endpointslices","-l","kubernetes.io/service-name="+svc["metadata"]["name"]):
        meta=item["metadata"]
        owner,=meta["ownerReferences"]
        require(owner.get("controller") and owner["kind"]=="Service" and owner["uid"]==svc["metadata"]["uid"]
                and meta["namespace"]==r["namespace"] and
                meta["labels"]["endpointslice.kubernetes.io/managed-by"]=="endpointslice-controller.k8s.io",
                "foreign Realtime endpoint controller")
        for entry in item.get("endpoints") or []:
            if not entry.get("conditions",{}).get("ready"):
                continue
            target=entry["targetRef"]
            ip,=entry["addresses"]
            require(target["kind"]=="Pod" and target["namespace"]==r["namespace"]
                    and target["uid"] not in actual,"ambiguous Realtime endpoint")
            actual[target["uid"]]=ip
    return expected==actual


def version_of(single,image):
    import project_services
    spec=deepcopy(single)
    app,=spec["template"]["spec"]["containers"]
    project_services.edits({"spec":spec},"realtime",image)
    app["image"]=image
    app["command"][2]=project_services.BOOT[project_services.PAIRS["realtime"].index(image)]
    return spec


def maintenance(call,r,dep):
    """Only the catalogued image and its matching seed script may vary."""
    state=r.get("realtimePair")
    marked=dep["spec"]["template"]["metadata"].get("annotations",{}).get(PAIR)
    require(not marked and dep["spec"]["replicas"]==1,"return Realtime to a single instance first")
    if state is None:
        return
    require(state["phase"]=="maintenance" and state["proof"]["identity"]==v3_recovery.bind(r)
            and state["proof"]["uid"]==dep["metadata"]["uid"]
            and state["proof"]["primary"]==r["database"]["failover"]["uid"]
            and dep["spec"]==version_of(state["single"],dep["spec"]["template"]["spec"]["containers"][0]["image"])
            and hba(call,r)==base64.b64decode(state["before"],validate=True),
            "Realtime maintenance binding changed")
    svc=owned(call,r,"service")
    require(svc["spec"]==state["closed" if state.get("parked") else "route"]
            and svc["metadata"]["uid"]==state["proof"]["serviceUID"],
            "Realtime service changed in maintenance")
    if state.get("parked"):
        require(endpoints(call,r,svc,{}),"parked Realtime service still has endpoints")


def running_pods(call,r,dep):
    # No readiness exemption outside the credential-gated bootstrap.
    selector="sbi-v3-app="+r["name"]+"-realtime"
    def running():
        items=topology._items(call,"pods","-l",selector)
        return len(items)==2 and all(p["status"]["phase"]=="Running" and
            len(p["status"].get("containerStatuses",[]))==1 and
            "running" in p["status"]["containerStatuses"][0]["state"] for p in items)
    core_pg.wait(running)
    return pods(call,r,dep,ready=False)


def current(call,r,state,kind,spec):
    obj=owned(call,r,kind)
    uid=state["proof"]["uid" if kind=="deployment" else "serviceUID"]
    require(obj["metadata"]["uid"]==uid and obj["spec"]==spec,"Realtime resource changed")
    return obj


def stage_keys(call,r,dep,members):
    cookie=secrets.token_urlsafe(32).encode()
    ips=[p["ip"] for p in members.values()]
    signatures={}
    for host,files in zip(members,issue(ips)):
        pin=members[host]
        require(pods(call,r,dep,False)==members,"Realtime candidate changed")
        # File content is never passed on the command line or to the journal.
        contents=dict(files,cookie=cookie,**{"tls.conf":TLS.encode()})
        signatures[host]=realtime_member.fingerprint(contents)
        script="""set -euC
umask 077
cd /tmp/rt
test ! -f go
for file in ca.crt node.crt node.key cookie tls.conf; do
  IFS= read -r value
  printf %s "$value" | base64 -d > "$file"
  test -s "$file"
done"""
        call("exec","-i","pod/"+pin["name"],"-c","realtime","--","sh","-ec",script,
             body=b"".join(base64.b64encode(contents[k])+b"\n" for k in ("ca.crt","node.crt","node.key","cookie","tls.conf")))
    require(pods(call,r,dep,False)==members,"Realtime candidate changed")
    return signatures


def empty(call,r):
    ref=r["name"]+"-realtime"
    core_pg.wait(lambda:not topology._items(call,"pods","-l","sbi-v3-app="+ref))
    core_pg.wait(lambda:json.loads(sql(call,r,SLOT_QUERY))==[])


def stopped(call,r,dep,state,pins):
    if dep["spec"]["replicas"]==0:
        empty(call,r)
        return
    require(pods(call,r,dep,False)==pins,"Realtime seats changed while draining")
    if len(pins)==2 and state.get("phase")=="draining":
        slots=slot_sample(call,r,pins,True)
        check_wal(slots)
        other,=[p for p in pins.values() if p["ip"]!=slots["owner"]]
        # Let the CDC owner finish last. A kubelet restart enters the
        # credential gate and cannot join the old cluster by itself.
        call("exec","pod/"+other["name"],"-c","realtime","--",*business_signals.realtime_rpc(
            "System.stop(0)",True))
        require(sql(call,r,"""SELECT host(a.client_addr) FROM pg_replication_slots s
             JOIN pg_stat_activity a ON a.pid=s.active_pid WHERE s.temporary
             AND s.slot_name='supabase_realtime_replication_slot_'""")==slots["owner"],
             "CDC owner changed while draining")
    latest=current(call,r,state,"deployment",dep["spec"])
    change(call,r,"deployment",latest,dict(dep["spec"],replicas=0))
    empty(call,r)


def operation(root,cluster):
    require(root and root["installed"] and root["identity"]["cluster"]==cluster and
            root.get("evolution",{}).get("phase")=="complete"
            and not root.get("migration") and not checkpoint.unresolved(root),
            "unbound or busy project")
    r=root["evolution"]["ha"]
    if r["identity"].get("witness") or "pairedController" in root:
        import starter_controller
        binding=root.get("pairedController")
        require(binding and binding.get("uid") and binding==dict(starter_controller._binding(r),uid=binding["uid"]),
                "missing or foreign paired controller")
    require(r["installed"] and v3_recovery.bind(r)==v3_recovery.bind(root) and
            r["identity"]["db"]==root["identity"]["db"],"Realtime source changed")
    return r


def replacement(call,r,pins,state):
    """A replacement can only be stopped, never admitted into the old trust group."""
    members=state["members"]
    require(set(pins)==set(members)==set(v3_dual._nodes(r)) and len(pins)==2,
            "missing Realtime member")
    survivors={}
    for host,pin in pins.items():
        old=members[host]
        if old==pin:
            survivors[host]=pin
            continue
        require(pin["container"]!=old["container"] and
                (same_pod(old,pin) or old["uid"]!=pin["uid"] and old["name"]!=pin["name"] and
                 not call("get","pod/"+old["name"],"--ignore-not-found","-o","name").strip()),
                "prior Realtime Pod is not confirmed absent")
        require(call("exec","pod/"+pin["name"],"-c","realtime","--","sh","-ec",
                     "test -d /tmp/rt && test ! -L /tmp/rt && test -z \"$(ls -A /tmp/rt)\" && echo gated",
                     timeout=6).strip()==b"gated","replacement has existing credentials")
        address=str(ipaddress.IPv4Address(old["ip"]))
        require(sql(call,r,"SELECT NOT EXISTS (SELECT FROM pg_stat_activity "
                    f"WHERE client_addr='{address}'::inet)")=="t","prior member still connected")
    require(len(survivors)<2,"no failed Realtime member")
    for pin in survivors.values():
        require(call("exec","pod/"+pin["name"],"-c","realtime","--",
                     *business_signals.realtime_rpc(business_signals.CONNECTIONS,True),timeout=6).strip()==b"0",
                "drain active Realtime clients first")
    slots=slot_sample(call,r,survivors,bool(survivors))
    check_wal(slots)
    return survivors


def safe_to_stop(call,r,dep,pins,previous,action):
    if dep["spec"]["replicas"]==0:
        require(not pins and json.loads(sql(call,r,SLOT_QUERY))==[],"live logical slots while stopped")
        return
    if action=="repair" or (action=="recover" and previous.get("repairing") and dep["spec"]==previous["dual"]):
        require(action=="repair" or previous["repairing"]==pins,"changed replacement set")
        return replacement(call,r,pins,previous)
    if action=="recover" and dep["spec"]==previous["dual"]:
        # Only already pinned, closed-gate containers may lack an RPC
        # endpoint. Never infer a failed peer from missing telemetry.
        addresses={p["ip"] for p in pins.values()}
        samples=logical_slots(json.loads(sql(call,r,SLOT_QUERY)),addresses)
        check_wal(samples)
        for host,pin in pins.items():
            bound=previous.get("members",{}).get(host)
            require(bound is None or same_pod(bound,pin),"Realtime pod identity changed")
            status=call("exec","pod/"+pin["name"],"-c","realtime","--","sh","-ec",
                        'test -d /tmp/rt && test ! -L /tmp/rt || exit 1; '
                        'if test -f /tmp/rt/go; then echo started; else echo gated; fi').strip()
            if status==b"gated":
                require(pin["ip"] not in samples["owners"],"closed peer owns a logical slot")
                continue
            require(bound==pin and status==b"started" and call("exec","pod/"+pin["name"],"-c","realtime","--",
                    *business_signals.realtime_rpc(business_signals.CONNECTIONS,True),timeout=6).strip()==b"0",
                    "unverified Realtime sessions in recovery")
    else:
        require(clients(call,pins)==0,"drain active Realtime clients before continuing")
        check_wal(slot_sample(call,r,pins,len(pins)==2))


def same_pod(a,b):
    return all(a[k] and a[k]==b[k] for k in ("name","uid","ip"))


def transition(phase,action):
    permitted={"single":{"pair","inspect"},"paired":{"single","maintenance","inspect","repair","renew"},
               "maintenance":{"resume","single","inspect"}}
    for step in ("closing","draining","stopping","offline","provisioning","starting","restoring","opening"):
        permitted[step]={"recover","inspect"}
    require(action in permitted.get(phase,()),"invalid Realtime transition")


def reviewed_root(root):
    if "pairedController" not in root:
        return root
    # The enclosing Lease verifies both independent WAL floors and pins the
    # controller boot and election. Keep all other bytes in the review.
    result=deepcopy(root)
    del result["evolution"]["ha"]["database"]["failover"]["armed"]["floor"]
    return result


def prepare(call,root,cluster,action,*,review=False):
    import v3_evolve
    r=operation(root,cluster)
    require(v3_evolve.source_binding(call,r)==root["singleBinding"],"source keys or routes changed")
    dep,svc,proof=base_proof(call,r)
    original=hba(call,r)
    old=r.get("realtimePair")
    phase=old["phase"] if old else "single"
    require(old is None or phase!="single","ambiguous Realtime journal")
    transition(phase,action)
    baseline=mixed_topology.baseline(r,r["database"]["failover"]["anchor"])
    if phase in ("single","maintenance"):
        maintenance(call,r,dep)
        parked=bool(old and old.get("parked"))
        require((not parked and svc["spec"]["selector"]==dep["spec"]["selector"]["matchLabels"])
                or (parked and action in ("inspect","resume") and svc["spec"]==old["closed"]
                    and old["route"]["selector"]==dep["spec"]["selector"]["matchLabels"]),
                "Realtime route changed")
        if old:
            require(dict(proof,images=None)==dict(old["proof"],images=None),"maintenance identity changed")
        state=dict(proof=proof,single=dep["spec"],dual=paired_template(r,dep["spec"]),
                   route=old["route"] if parked else svc["spec"],
                   before=base64.b64encode(original).decode())
        state["closed"]=dict(state["route"],selector={**state["route"]["selector"],DRAIN:r["operation"]})
        require(original==baseline,"unknown HBA rules")
    else:
        state=deepcopy(old)
        legacy=state["dual"]==paired_template(r,state["single"],legacy=True)
        if legacy:
            require("fingerprints" not in state and action in ("inspect","single","maintenance","recover"),
                    "drain legacy peers before enrolling supervised members")
        elif phase=="paired":
            require("fingerprints" in state,"missing supervised member credentials")
        require(proof==state["proof"] and state["dual"]==(paired_template(r,state["single"],legacy=True) if legacy else registered_template(r,state))
                and state["before"]==base64.b64encode(baseline).decode()
                and state["route"]["selector"]==state["single"]["selector"]["matchLabels"]
                and state["closed"]==dict(state["route"],selector={**state["route"]["selector"],DRAIN:r["operation"]})
                and svc["spec"] in (state["closed"],state["route"])
                and dep["spec"] in (state["dual"],state["single"],dict(state["dual"],replicas=0),
                                    dict(state["single"],replicas=0))
                and base64.b64encode(original).decode() in (state["before"],state.get("rules")),
                "unexpected live Realtime resources")
        if "rules" in state:
            rules=pin_hba(r,baseline,[p["ip"] for p in state["members"].values()])
            require(state["rules"]==base64.b64encode(rules).decode(),"Realtime peer ACL changed")
        if phase=="paired" and action!="repair":
            verify_active(call,r)
    pins=pods(call,r,dep,ready=phase in ("single","paired","maintenance") and action!="repair")
    if dep["spec"]==state["dual"] and state.get("members"):
        # Following an interrupted drain, a kubelet restart can only return to
        # the closed credential gate. The original Pod UID, address, image and
        # peer configuration must still match. Recovery never reissues keys.
        require(action=="repair" or pins==state["members"] or
                (action=="recover" and svc["spec"]==state["closed"] and pins==state.get("repairing")) or
                (action=="recover" and svc["spec"]==state["closed"]
                and pins.keys()==state["members"].keys()
                and all(same_pod(pin,state["members"][k]) for k,pin in pins.items())),
                "different peer generation")
    if action=="repair":
        require(dep["spec"]==state["dual"] and svc["spec"]==state["route"] and
                original==base64.b64decode(state["rules"],validate=True),"unverified Realtime repair state")
    serving=pins
    idle=None
    if action=="repair" and pins==state["members"]:
        check_capacity(call,r,idle=True,quiet=review and "pairedController" in root)
        require(realtime_events.present(call,r),"register the event replay log first")
        idle=idle_review(call,r,pins)
    elif action!="inspect" and not (action=="single" and phase=="maintenance"):
        verified=safe_to_stop(call,r,dep,pins,state,action)
        if verified is not None:
            serving=verified
        if action in ("pair","resume","repair","renew"):
            check_capacity(call,r,quiet=action=="pair" and review and "pairedController" in root)
            require(realtime_events.present(call,r),"register the event replay log first")
            change(call,r,"deployment",dep,state["dual"],dry=True)
        if dep["spec"]["replicas"]:
            change(call,r,"deployment",dep,dict(dep["spec"],replicas=0),dry=True)
        change(call,r,"service",svc,state["closed"],dry=True)
        change(call,r,"deployment",dep,state["single"],dry=True)
    if svc["spec"]==state["route"]:
        require(endpoints(call,r,svc,serving),"incomplete Realtime endpoints")
    plan=dict(action=action,phase=phase,identity=proof["identity"],writer=proof["primary"],
              members=pins,expires=state.get("expires"),service=proof["serviceUID"],
              deployment=proof["uid"],revision=digest([reviewed_root(root),dep["spec"],svc["spec"],state,
                  dep["metadata"]["resourceVersion"],svc["metadata"]["resourceVersion"],
                  base64.b64encode(original).decode()]))
    if idle:
        plan["idleCDC"]=idle
    return plan,state,dep,svc,original


def execute(call,journal,cluster,action,approved=None,*,park=False):
    root=journal.read()
    plan,state,dep,svc,original=prepare(call,root,cluster,action,review=approved is None)
    token=digest(plan)
    if approved is None:
        return dict(plan,sha256=token)
    if "pairedController" in root:
        import project_runtime
        require(isinstance(journal,project_runtime.MemberJournal),"verified controller reservation required")
        journal.check()
    require(action!="inspect" and secrets.compare_digest(approved,token) and journal.read()==root,
            "Realtime plan changed")
    r=operation(root,cluster)
    require(not park or action=="maintenance","only runtime maintenance can park Realtime")
    if "idleCDC" in plan:
        # This approval cannot enter the member replacement path, even on failure.
        pins=plan["members"]
        require(pods(call,r,dep)==pins and clients(call,pins)==0 and journal.read()==root,
                "Realtime changed before CDC startup")
        start_cdc(call,r,pins,idle=True)
        require(idle_tenant(call,r,pins)==plan["idleCDC"]["tenant"] and
                endpoints(call,r,svc,pins) and journal.read()==root,"changed CDC binding")
        verify_active(call,r)
        return dict(phase="paired")
    enable=action in ("pair","resume","repair","renew")
    if action=="single" and plan["phase"]=="maintenance":
        del r["realtimePair"]
        journal.write(root)
        return dict(phase="single")

    def record(phase):
        state["phase"]=phase
        r["realtimePair"]=state
        journal.write(root)

    def recheck():
        current_dep,current_svc,proof=base_proof(call,r)
        require(proof==state["proof"] and current_svc["spec"]==state["closed"] and
                current_dep["spec"] in (state["dual"],state["single"],dict(state["dual"],replicas=0),
                                         dict(state["single"],replicas=0)),
                "Realtime maintenance binding changed")
        return current_dep,current_svc

    # Persist intent first. A failed write, API timeout or mismatched identity
    # never authorizes an automatic second patch or a new key enrollment.
    if action=="repair":
        state["repairing"]=plan["members"]
    record("closing")
    if svc["spec"]==state["route"]:
        svc=change(call,r,"service",svc,state["closed"])
    core_pg.wait(lambda:endpoints(call,r,svc,{}))
    dep_now,svc=recheck()
    require(dep_now["spec"]==dep["spec"] and pods(call,r,dep_now,False)==plan["members"] and
            hba(call,r)==original,"Realtime inputs changed during drain")
    safe_to_stop(call,r,dep_now,plan["members"],state,action)
    record("draining" if plan["phase"]=="paired" and action!="repair" else "stopping")
    stopped(call,r,dep_now,state,plan["members"])
    record("offline")
    dep,svc=recheck()
    require(dep["spec"]["replicas"]==0 and hba(call,r)==original,"Realtime shutdown not verified")

    if enable:
        if action in ("repair","renew"):
            before=base64.b64decode(state["before"],validate=True)
            require(original==base64.b64decode(state["rules"],validate=True),"unexpected peer ACL")
            replace_hba(call,r,original,before)
            original=before
            for key in ("members","expires","fingerprints","rules","repairing"):
                state.pop(key,None)
            record("offline")
        check_capacity(call,r)
        dep=change(call,r,"deployment",dep,state["dual"])
        pins=running_pods(call,r,dep)
        rules=pin_hba(r,original,[p["ip"] for p in pins.values()])
        state.update(members=pins,rules=base64.b64encode(rules).decode(),expires=int(time.time())+29*86400)
        record("provisioning")
        state["fingerprints"]=stage_keys(call,r,dep,pins)
        dep,svc=recheck()
        require(dep["spec"]==state["dual"] and pods(call,r,dep,False)==pins,"candidate changed")
        replace_hba(call,r,original,rules)
        record("starting")
        for pin in pins.values():
            require(pods(call,r,dep,False)==pins and hba(call,r)==rules,"peer or HBA changed")
            call("exec","pod/"+pin["name"],"-c","realtime","--","sh","-ec",
                 "test -s /tmp/rt/cookie && test ! -e /tmp/rt/go && touch /tmp/rt/go")
    else:
        before=base64.b64decode(state["before"],validate=True)
        if original!=before:
            require(original==base64.b64decode(state["rules"],validate=True),"unrecognized HBA")
            replace_hba(call,r,original,before)
        record("restoring")
        dep=change(call,r,"deployment",dep,state["single"])

    call("rollout","status","deployment/"+r["name"]+"-realtime","--timeout=120s")
    dep,svc=recheck()
    require(dep["spec"]==state["dual" if enable else "single"],"unexpected Realtime rollout")
    live=pods(call,r,dep)
    if enable:
        require(live==pins,"Realtime peers replaced before admission")
    for pin in live.values():
        v3_apps.wait_peer(call,r["name"],pin["ip"])
    if enable:
        core_pg.wait(lambda:sql(call,r,"""SELECT count(DISTINCT application_name) FROM pg_stat_activity
            WHERE application_name LIKE 'cluster_node_%'""")=="2")
        verify_pools(call,r,live)
        require(pods(call,r,dep)==pins and endpoints(call,r,svc,{}) and
                hba(call,r)==base64.b64decode(state["rules"],validate=True),
                "Realtime members or route changed before CDC startup")
        start_cdc(call,r,live)
        evidence(call,r,live)
    else:
        check_wal(slot_sample(call,r,live,False))
    record("opening")
    dep,svc=recheck()
    require(pods(call,r,dep)==live and hba(call,r)==base64.b64decode(state["rules" if enable else "before"],validate=True)
            and endpoints(call,r,svc,{}),"Realtime changed before routing")
    if park:
        for k in ("members","expires","fingerprints","rules"):
            state.pop(k,None)
        state["parked"]=True
        record("maintenance")
        return dict(phase="maintenance",parked=True)
    svc=change(call,r,"service",svc,state["route"])
    core_pg.wait(lambda:endpoints(call,r,svc,live))
    v3_apps.wait_tenant(call,r["name"])
    require(current(call,r,state,"service",state["route"]) and pods(call,r,dep)==live,
            "Realtime changed after opening")
    if enable:
        state["phase"]="paired"
        verify_active(call,r)
        record("paired")
        return dict(phase="paired",expires=state["expires"])
    if action=="maintenance":
        for k in ("members","expires","fingerprints","rules"):
            state.pop(k,None)
        record("maintenance")
        return dict(phase="maintenance")
    del r["realtimePair"]
    journal.write(root)
    return dict(phase="single")


class RuntimePair:
    """A reviewed change spans pair -> closed singleton -> pair, including rollback."""
    def __init__(self,call,root,cluster):
        self.cluster=cluster
        self.call=call
        r=operation(root,cluster)
        require(realtime_events.present(call,r),"Realtime event binding missing")
        check_capacity(call,r)
        _,self.pin=self.review(root)
        self.single=deepcopy(r["realtimePair"]["single"])
        self.source=digest(reviewed_root(root))

    def review(self,root):
        plan,state,dep,svc,rules=prepare(self.call,root,self.cluster,"maintenance")
        # The database backup receipt is appended before draining. Every
        # other input, including resource versions and Pod identities, is pinned.
        body={k:v for k,v in plan.items() if k!="revision"}
        return digest(plan),digest([body,state,dep["metadata"]["resourceVersion"],
                                    svc["metadata"]["resourceVersion"],hashlib.sha256(rules).hexdigest()])

    def virtual(self,dep):
        return dict(dep,spec=deepcopy(self.single))

    def dry(self,r,dep,wanted):
        change(self.call,r,"deployment",dep,wanted["spec"],dry=True)
        change(self.call,r,"deployment",dep,paired_template(r,wanted["spec"]),dry=True)

    def park(self,journal,root,backup):
        require(journal.read()==root and root["runtimeBackups"][-1]==backup,"backup changed before drain")
        original=deepcopy(reviewed_root(root))
        original["runtimeBackups"].pop()
        if not original["runtimeBackups"] and digest(original)!=self.source:
            del original["runtimeBackups"]
        require(digest(original)==self.source,"project changed before Realtime maintenance")
        approval,pin=self.review(root)
        require(pin==self.pin,"Realtime peers changed before maintenance")
        result=execute(self.call,journal,self.cluster,"maintenance",approval,park=True)
        require(result==dict(phase="maintenance",parked=True),"Realtime drain not confirmed")
        r=operation(journal.read(),self.cluster)
        dep=owned(self.call,r,"deployment")
        maintenance(self.call,r,dep)
        require(dep["spec"]==self.single,"unexpected maintenance image")
        return dep

    def resume(self,journal,spec):
        root=journal.read()
        r=operation(root,self.cluster)
        require(r["realtimePair"].get("parked"),"missing Realtime release hold")
        plan,state,dep,_,_=prepare(self.call,root,self.cluster,"resume")
        require(dep["spec"]==spec and state["dual"]==paired_template(r,spec),
                "Realtime version changed before resume")
        execute(self.call,journal,self.cluster,"resume",digest(plan))
        restored=operation(journal.read(),self.cluster)
        require(restored["realtimePair"]["single"]==spec,"Realtime resumed a different version")
        verify_active(self.call,restored)


if __name__=="__main__":
    import release
    parser=argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    parser.add_argument("--state",type=Path,required=True)
    parser.add_argument("--authorize-cluster",required=True)
    parser.add_argument("--kubeconfig",required=True)
    parser.add_argument("--action",choices=("inspect","pair","maintenance","resume","single","recover","renew","repair"),
                        default="inspect")
    parser.add_argument("--apply",metavar="PREVIEW_SHA256")
    args=parser.parse_args()
    require(args.state.is_absolute() and args.state.is_dir(),"existing absolute project directory required")
    with checkpoint.locked(args.state,reader_journal=True) as journal:
        root=journal.read()
        call=release.kubectl(args.kubeconfig,root["namespace"])
        print(json.dumps(execute(call,journal,args.authorize_cluster,args.action,args.apply),sort_keys=True))
