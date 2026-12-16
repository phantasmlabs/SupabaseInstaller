package hapgprimary

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestReplacementEligibilityIdentity(t *testing.T) {
	target, h, pin := targetFixture(t)
	seat := target.seat(h)
	seat.created, seat.lease, seat.boot = h.Current.Revision+1, 99, 6
	c := LocalRejoin{pin: pin, joined: seat, StandbyStatus: StandbyStatus{Standby: pin}, ContainerID: strings.Repeat("c", 64),
		node: member{owner: localRejoinOwner, alias: "pg-b", name: h.Current.Scope + "-pg-b-replacement", scope: h.Current.Scope, image: target.Runner.Image, label: pin.Binding, mounts: []mount{{"volume", pin.Volume, "/var/lib/postgresql/data", false}}}}
	if !target.boundReplacement(h, &c) {
		t.Fatal("valid identity")
	}
	calls := 0
	target.Guard = func(context.Context, HandoffEvidence) error { calls++; return ErrOldWriter }
	if target.CheckEligibility(t.Context(), h, &c) != ErrOldWriter || calls != 1 {
		t.Fatal("no independent fence")
	}
	for _, mutate := range []func(*LocalRejoin){
		func(v *LocalRejoin) { v.ContainerID = "bogus" },
		func(v *LocalRejoin) { v.node.name += "-other" },
		func(v *LocalRejoin) { v.node.label = "different" },
		func(v *LocalRejoin) { v.node.mounts = nil },
		func(v *LocalRejoin) { v.joined.boot = 0 },
		func(v *LocalRejoin) { v.joined.lease = h.Current.Lease },
		func(v *LocalRejoin) { v.joined.created = h.Current.Revision },
		func(v *LocalRejoin) { v.joined.request.DCS.ID = "different" },
		func(v *LocalRejoin) { v.joined.minReplay-- },
		func(v *LocalRejoin) { v.joined.candidate = &ReplicaPin{} },
	} {
		v := c
		s := *seat
		v.joined = &s
		mutate(&v)
		if target.CheckEligibility(t.Context(), h, &v) != ErrCandidate || calls != 1 {
			t.Fatal("unbound volume or term reached witness")
		}
	}
}

func TestReplacementEligibilityHealth(t *testing.T) {
	python, e := exec.LookPath("python3")
	if e != nil {
		t.Skip("needs Python 3")
	}
	script := `import sys, base64, json, copy
sys.argv=["check","123","pg-b","test","pg-c","2","7","11","20","strict_sync","21","12"]
def require(ok):
    if not ok:
        raise ValueError("unsafe")
` + strings.TrimSuffix(replacementHealth, "print(inspect_group())\n") + `
def record(data, lease=0, created=1):
    data = data if isinstance(data,str) else json.dumps(data)
    return dict(value=base64.b64encode(data.encode()).decode(),lease=str(lease),create_revision=str(created),mod_revision=str(created))
def leader_term(cid,row,name):
    return cid,int(row["create_revision"]),int(row["lease"])
rows=[record(leader,20,11),record({},20),record({},21,12),record({},22),
      record(dict(synchronous_mode=True,synchronous_mode_strict=True,synchronous_node_count=1)),
      record(system),None,None,record(dict(leader=leader,sync_standby=alias))]
def status(name):
    return dict(patroni=dict(scope=scope,name=name),database_system_identifier=system,timeline=timeline,state="running",
                role="primary" if name==leader else "replica",tags=dict(nofailover=True))
primary=status(leader)
primary.update(xlog=dict(location=120),replication=[dict(application_name=n,usename="ha_repl",state="streaming",sync_state="sync" if n==alias else "async") for n in (other,alias)])
peer=status(other)
peer.update(replication_state="streaming",xlog=dict(paused=False,replayed_location=120))
members=[dict(name=n,role=r,state="running",timeline=timeline,tags=dict(nofailover=True)) for n,r in ((leader,"leader"),(alias,"sync_standby"),(other,"replica"))]
def run(mutate=None):
    w,p,m,r=copy.deepcopy((primary,peer,members,rows))
    samples = [r,copy.deepcopy(r)]
    globals()["snapshot"]=lambda *args: (7,samples.pop(0))
    globals()["statuses"]=lambda name,path: w if name==leader else p
    globals()["rest"]=lambda path: json.dumps(dict(scope=scope,members=m))
    if mutate:
        mutate(w,p,m,samples[1])
    return inspect_group()
require(run()==120)
for bad in (
    lambda w,p,m,r: w["replication"].pop(),
    lambda w,p,m,r: w["replication"][1].update(sync_state="async"),
    lambda w,p,m,r: w["patroni"].update(name="pg-a"),
    lambda w,p,m,r: p.update(replication_state="stopped"),
    lambda w,p,m,r: p["xlog"].update(replayed_location=119),
    lambda w,p,m,r: p.update(timeline=1),
    lambda w,p,m,r: p.update(pending_restart=True),
    lambda w,p,m,r: m[1]["tags"].update(nofailover=False),
    lambda w,p,m,r: m[2].update(name=alias),
    lambda w,p,m,r: r[0].update(lease="99"),
    lambda w,p,m,r: r[2].update(create_revision="15"),
    lambda w,p,m,r: r[3].update(lease="26"),
    lambda w,p,m,r: r[4].update(mod_revision="20"),
    lambda w,p,m,r: r.__setitem__(4,record(dict(synchronous_mode=False))),
    lambda w,p,m,r: r.__setitem__(6,record("maintenance")),
    lambda w,p,m,r: r.__setitem__(7,record("failover")),
    lambda w,p,m,r: r.__setitem__(8,record(dict(leader=leader,sync_standby=other))),
):
    try:
        run(bad)
    except ValueError:
        continue
    raise AssertionError("unsafe candidate")
strict=False
rows[8]=None
members[1].update(role="replica")
primary["replication"][1].update(sync_state="async")
require(run()==120)
`
	if out, e := exec.CommandContext(t.Context(), python, "-I", "-B", "-c", script).CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
}
