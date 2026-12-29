"""Planned V3 switchover. Only the journal lock holder may advance a move."""
import argparse
import json
import secrets
from pathlib import Path

import checkpoint
import core_failover
import core_pg
import db_promote
import release
from compute import require


def begin(call,journal,target=None,cpu_m=None,memory_mib=None,*,rollback=False,preview=False):
    import v3_resize
    record=journal.read()
    require(record.get("installed") and not record.get("migration"),"installation incomplete or move pending")
    ctl=core_failover.Controller(call,record,journal)
    s=ctl.s
    require(ctl.prepared and s["phase"]=="watch","requires stable prewarmed V3 HA")
    ctl.guard()
    prior=record.get("lastMove",{})
    if rollback:
        require(not any(v is not None for v in (target,cpu_m,memory_mib)) and
                prior.get("kind")=="move" and prior["generation"]+1==s["generation"] and
                prior["winner"]==ctl.old,"no current rollback point")
        target=prior["source"]
    peers=dict(zip((n["name"] for n in s["followers"]),s["receiverNames"]))
    require(target in peers,"target must be an existing synchronous standby")
    for name in [ctl.old,peers[target]]:
        command=ctl.owned("deployment/"+name)["spec"]["template"]["spec"]["containers"][0]["command"]
        require("/store/v3-frozen" in command[2],"upgrade V3 database templates before migrating")
    plan=None if rollback else v3_resize.plan(call,record,target,cpu_m,memory_mib)
    move=dict(kind="rollback" if rollback else "move",phase="backup",generation=s["generation"],
              source=s["anchor"]["name"],target=target,winner=peers[target],primary=ctl.old,
              resize=plan,ref="move-"+secrets.token_hex(8))
    if not preview:
        record["migration"]=move
        journal.write(record)
    return move


_GATE=r"""
set -eu
cd /store
test "$(cat owner)" = "$OWNER"
test ! -e data/standby.signal
rules="${V3_HBA:-${RULES:?}}"
if test -f v3-rules; then rules="$(cat v3-rules)"; fi
if test "$1" = freeze; then
  echo "$OWNER" > v3-frozen
  sync
  printf '%s\n' "$rules" | grep -E '^(local |hostssl replication )' > /tmp/v3-next
else
  printf '%s\n' "$rules" > /tmp/v3-next
  rm -f v3-frozen
  sync
fi
mv /tmp/v3-next /tmp/v3-hba
"""

def gate(ctl,freeze):
    def sql(q):
        return core_pg.sql(ctl.call,ctl.old,ctl.user,q)
    before=sql("SELECT extract(epoch from pg_conf_load_time())")
    ctl.call("exec","deployment/"+ctl.old,"-c","postgres","--","sh","-ec",_GATE,
             "migration","freeze" if freeze else "restore")
    require(sql("SELECT pg_reload_conf()")=="t","HBA reload failed")
    core_pg.wait(lambda:sql(f"""SELECT extract(epoch from pg_conf_load_time())>{before}
        AND NOT EXISTS(SELECT FROM pg_hba_file_rules WHERE error IS NOT NULL)
        AND EXISTS(SELECT FROM pg_hba_file_rules WHERE type <> 'local'
          AND database <> ARRAY['replication'])={'false' if freeze else 'true'}""")=="t")
    if freeze:
        sql("""SELECT pg_terminate_backend(pid,5000) FROM pg_stat_activity
             WHERE backend_type='client backend' AND pid<>pg_backend_pid()""")
        require(sql("""SELECT NOT EXISTS(SELECT FROM pg_stat_activity
                WHERE backend_type='client backend' AND pid<>pg_backend_pid())
                AND NOT EXISTS(SELECT FROM pg_prepared_xacts)""")=="t","writes not drained")


def continuity(backup,snap,armed):
    require(backup["system"]==snap["system"]==armed["system"] and
            backup["timeline"]==snap["timeline"]==armed["timeline"] and
            db_promote._lsn(backup["startLSN"])<=db_promote._lsn(backup["endLSN"])
            <=db_promote._lsn(snap["flush"])<=db_promote._lsn(armed["floor"]),
            "backup or WAL barrier mismatch")


def step(call,journal):
    import v3_backup,v3_audit,v3_resize
    record=journal.read()
    m=record["migration"]
    ctl=core_failover.Controller(call,record,journal)
    ctl.guard()
    s=ctl.s
    phase=m["phase"]
    require(ctl.prepared and (s["generation"]==m["generation"] and ctl.old==m["primary"]
        or phase=="switch" and s["generation"]==m["generation"]+1 and ctl.old==m["winner"]),
        "migration term changed")
    def save(new):
        m["phase"]=new
        journal.write(record)
        return new
    if m.get("cancelling"):
        cancel(call,journal)
        return "cancelled"
    if phase=="backup":
        ctl.observe()
        require(s["phase"]=="watch" and s.get("armed") and not s.get("failures"),"writer unhealthy")
        m["backup"]=v3_backup.backup(call,record,m["ref"])
        return save("resize")
    if phase=="resize":
        if m["resize"]:
            v3_resize.apply(call,record,m["resize"])
        ctl.observe()
        require(s["phase"]=="watch" and not s.get("failures") and s["armed"],"standbys not ready")
        return save("freeze")
    if phase=="freeze":
        v3_resize.check_target(call,record,m["target"],m["resize"])
        if record["identity"].get("readers"):
            import v3_route
            v3_route.sample(call,record,{})
        gate(ctl,True)
        m["before"]=v3_audit.snapshot(call,record,ctl.old)
        ctl.observe()
        require(s["phase"]=="watch" and not s.get("failures") and s["armed"],"writer unhealthy")
        continuity(m["backup"],m["before"],s["armed"])
        for peer in s["receiverNames"]:
            core_pg.wait(lambda:db_promote._lsn(ctl.sample(peer)["replay"])>=db_promote._lsn(s["armed"]["floor"]))
        return save("stop")
    if phase=="stop":
        ctl.stop(ctl.old,s["uid"])
        s.update(phase="fence",external=False,retiring=False,suspected=False)
        return save("switch")
    require(phase=="switch","unexpected migration phase")
    if s["phase"]=="watch":
        require(ctl.old==m["winner"] and s["anchor"]["name"]==m["target"] and m.get("after"),
                "unverified destination")
        ctl.observe()
        require(s["phase"]=="watch" and not s.get("failures") and s["armed"],"new primary unhealthy")
        if m["kind"]=="rollback":
            v3_resize.restore(call,record,record["lastMove"]["resize"])
        if "lastMove" in record:
            record["previousBackup"]=record["lastMove"]["backup"]
        record["lastMove"]=record.pop("migration")
        m["phase"]="complete"
        journal.write(record)
        return "complete"
    if s["phase"]=="elect":
        ctl.elect(preferred=m["winner"])
    elif s["phase"]=="route" and not m.get("after"):
        after=v3_audit.snapshot(call,record,m["winner"])
        v3_audit.verify(m["before"],after)
        m["after"]=after
        journal.write(record)
    else:
        ctl.tick()
    return s["phase"]


def cancel(call,journal):
    import v3_resize
    record=journal.read()
    m=record["migration"]
    ctl=core_failover.Controller(call,record,journal)
    require(m["phase"] in ("backup","resize","freeze") and ctl.s["phase"]=="watch" and
            ctl.old==m["primary"] and ctl.s["generation"]==m["generation"],"past cancellation point")
    ctl.guard()
    m["cancelling"]=True
    journal.write(record)
    if m["phase"]=="freeze":
        gate(ctl,False)
    if m["resize"] and m["phase"]!="backup":
        v3_resize.restore(call,record,m["resize"])
    record["cancelledMove"]=record.pop("migration")
    journal.write(record)


def main(argv):
    p=argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    p.add_argument("action",choices=["plan","apply","rollback","resume","cancel"])
    p.add_argument("--state",type=Path,required=True)
    for key in ("kubeconfig","authorize-cluster"):
        p.add_argument("--"+key,required=True)
    p.add_argument("--target")
    p.add_argument("--cpu-m",type=int)
    p.add_argument("--memory-mib",type=int)
    a=p.parse_args(argv)
    require(a.state.is_absolute(),"absolute state path required")
    with checkpoint.locked(a.state,reader_journal=True) as journal:
        import v3_evolve
        journal=v3_evolve.active(journal)
        r=journal.read()
        require(r and r["cluster"]==a.authorize_cluster,"cluster mismatch")
        call=release.kubectl(a.kubeconfig,r["namespace"])
        if a.action=="cancel":
            return cancel(call,journal)
        if a.action!="resume":
            m=begin(call,journal,a.target,a.cpu_m,a.memory_mib,
                    rollback=a.action=="rollback",preview=a.action=="plan")
            print(json.dumps(m),flush=True)
        require(journal.read().get("migration") or a.action=="plan","no pending migration")
        while journal.read().get("migration"):
            print(step(call,journal),flush=True)
