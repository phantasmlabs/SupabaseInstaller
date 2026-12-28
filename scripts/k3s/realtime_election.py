"""Carry two registered peers across a fenced database election, never enroll a replacement."""
import base64
from copy import deepcopy
import time

from compute import require
import core_pg
import mixed_topology
import realtime_member as member
import realtime_pair as rt
import v3
import v3_recovery


def binding(controller):
    call,r,s=controller.call,controller.record,controller.s
    state=r["realtimePair"]
    proof=state["proof"]
    seats=mixed_topology.seats(r)
    require(controller.prepared and controller.starter and r["identity"]["witness"]
            and s["phase"] in ("promote","finish") and s["fenceUID"]
            and s["anchor"]==seats[s["generation"]%2] and s["leader"]==seats[1-s["generation"]%2]
            and s["winner"]==controller.next and s["receiverNames"]==[controller.next]
            and state["phase"]=="paired" and state["expires"]>time.time()
            and proof["primary"]==s["uid"] and proof["identity"]==v3_recovery.bind(r)
            and proof["system"]==s["armed"]["system"]==controller.system
            and state["dual"]==rt.paired_template(r,state["single"])
            and proof["network"]==rt.guarded_network(call,r),"unverified Realtime election")
    keys=controller.owned("secret/"+r["name"]+"-realtime-keys")
    db=controller.owned("secret/"+controller.base+"-keys")
    require(keys["immutable"] and db["immutable"] and keys["metadata"]["uid"]==proof["credentialUID"]
            and db["metadata"]["uid"]==r["keysUID"] and all(keys["data"][k]==db["data"][k]
            for k in ("admin","PGRST_JWT_SECRET","ca.crt","realtimeKey","base")),"Realtime keys changed")
    dep=rt.current(call,r,state,"deployment",state["dual"])
    rt.current(call,r,state,"service",state["route"])
    pins=rt.pods(call,r,dep,False)
    if pins!=state["members"]:
        changed=sorted({k for host in pins.keys()|state["members"].keys()
                        for k in ("name","uid","ip","container")
                        if pins.get(host,{}).get(k)!=state["members"].get(host,{}).get(k)})
        raise ValueError("Realtime member changed during election: "+",".join(changed))
    require(set(state["fingerprints"])==set(pins),"missing Realtime key binding")
    for host in pins:
        member.inspect(call,state,host)
    ips=[p["ip"] for p in pins.values()]
    old=mixed_topology.baseline(r,s["anchor"])
    require(base64.b64decode(state["before"],validate=True)==old and
            base64.b64decode(state["rules"],validate=True)==rt.pin_hba(r,old,ips),"source ACL conflict")
    target=controller.owned("deployment/"+controller.next)
    pod=target["spec"]["template"]["spec"]
    db,=[c for c in pod["containers"] if c["name"]=="postgres"]
    rules,=[v["value"] for v in db["env"] if v["name"]=="RULES"]
    before=mixed_topology.baseline(r,s["leader"])
    replication=before.decode().splitlines()[-1]
    require(target["metadata"]["uid"]==s["armed"]["uids"][controller.next] and
            pod["nodeName"]==s["leader"]["name"] and db["command"][2]==core_pg.V3_START and
            rules.splitlines()==v3.writer_clients(r["identity"],pod["nodeName"])+[replication],
            "unverified candidate access policy")
    return before,rt.pin_hba(r,before,ips)


def elected(controller):
    r=deepcopy(controller.record)
    s=r["database"]["failover"]
    s.update(primary=controller.next,uid=s["armed"]["uids"][controller.next])
    return r


def authorize(controller):
    _,rules=binding(controller)
    call=controller.call
    r=elected(controller)
    v3_recovery.verify_bound_writer(call,r)
    # An interrupted attempt may only resume with the identical persisted policy.
    script=r"""
cd /store
test "$(cat owner)" = "$OWNER"
test "$(cat elected)" = "$OWNER"
test ! -e data/standby.signal && test ! -e v3-frozen || exit 1
for file in v3-rules active /tmp/v3-hba; do test ! -L "$file"; done
umask 077
tmp=$(mktemp /store/acl.XXXXXX)
trap 'rm -f "$tmp"' EXIT
cat > "$tmp"
if test -e active; then
  test "$(cat active)" = "$OWNER"
  cmp "$tmp" v3-rules
  cmp "$tmp" /tmp/v3-hba
else
  printf '%s\n' "$RULES" | grep -E '^(local |hostssl replication )' | cmp - /tmp/v3-hba
  if test -e v3-rules; then cmp "$tmp" v3-rules; else ln "$tmp" v3-rules; fi
  sync
  cp "$tmp" /tmp/v3-hba.next
  mv /tmp/v3-hba.next /tmp/v3-hba
  (set -C; echo "$OWNER" > active)
  sync
fi
"""
    call("exec","-i","deployment/"+controller.next,"-c","postgres","--","sh","-ec",script,body=rules)
    stamp=rt.sql(call,r,"SELECT pg_conf_load_time()")
    require(rt.hba(call,r)==rules and rt.sql(call,r,"SELECT pg_reload_conf()")=="t","writer ACL reload failed")
    core_pg.wait(lambda:rt.sql(call,r,"SELECT pg_conf_load_time()")!=stamp)
    require(rt.sql(call,r,"SELECT count(*) FROM pg_hba_file_rules WHERE error IS NOT NULL")=="0"
            and rt.hba(call,r)==rules,"writer rejected peer ACL")


def reconnect(controller):
    call=controller.call
    before,rules=binding(controller)
    r=elected(controller)
    state=r["realtimePair"]
    pins=state["members"]
    svc=controller.owned("service/"+controller.base)
    require(svc["metadata"]["uid"]==controller.s["serviceUID"] and
            svc["spec"]["selector"]=={"sbi-writer":controller.next} and rt.hba(call,r)==rules,
            "Realtime elected route changed")
    proof=controller.owned("configmap/"+controller.term+"-election")
    receipt=dict(primary=controller.s["uid"],winner=r["database"]["failover"]["uid"],
                 fence=controller.s["fenceUID"])
    require(proof["immutable"] and proof["data"]==receipt,"Realtime election proof changed")
    v3_recovery.verify_bound_writer(call,r)
    require(rt.realtime_events.present(call,r),"event replay log missing on promoted database")
    statuses={host:member.inspect(call,state,host) for host in pins}
    term=rt.digest([r["operation"],controller.term,receipt])
    for host,status in statuses.items():
        if status.startswith("parked "):
            require(rt.pods(call,r,rt.current(call,r,state,"deployment",state["dual"]),False)==pins,
                    "Realtime identity changed before release")
            member.resume(call,state,host,term,status)
    for pin in pins.values():
        rt.v3_apps.wait_peer(call,r["name"],pin["ip"])
    core_pg.wait(lambda:rt.sql(call,r,"SELECT count(DISTINCT application_name) FROM pg_stat_activity "
                               "WHERE application_name LIKE 'cluster_node_%'")=="2")
    for host,status in statuses.items():
        expected="running "+term if status.startswith("parked ") else status
        require(member.inspect(call,state,host)==expected,"unexpected Realtime child after election")
    rt.verify_pools(call,r,pins)
    rt.start_cdc(call,r,pins)
    rt.evidence(call,r,pins)
    require(binding(controller)==(before,rules) and rt.endpoints(call,r,rt.owned(call,r,"service"),pins)
            and rt.hba(call,r)==rules,"Realtime admission changed")
    state.update(before=base64.b64encode(before).decode(),rules=base64.b64encode(rules).decode())
    state["proof"]["primary"]=r["database"]["failover"]["uid"]
    return state
