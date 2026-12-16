package hapgprimary

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

// CheckEligibility verifies a replacement against the live successor while
// the caller owns the target workspace. It does not lift either Patroni veto.
// A later election must still prove a fresh vacancy and fence the successor.
func (t RejoinTarget) CheckEligibility(ctx context.Context, h HandoffEvidence, c *LocalRejoin) error {
	if ctx.Err() != nil || !t.valid(h) || !t.boundReplacement(h, c) {
		return ErrCandidate
	}
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	guard := func() bool { return ctx.Err() == nil && t.Guard(ctx, h) == nil && ctx.Err() == nil }
	if !guard() {
		return ErrOldWriter
	}
	if !c.joined.member(ctx, true) {
		return ErrCandidate
	}
	id, e := c.node.runningID(ctx, docker)
	if e != nil || id != c.ContainerID {
		return ErrCandidate
	}
	term := h.Current
	raw, e := docker(ctx, nil, "container", "exec", id, "python3", "-I", "-B", "-c", replacementProbe,
		term.SystemID, c.node.alias, term.Scope, "pg-"+strings.ToLower(term.Seat), fmt.Sprint(term.Timeline), fmt.Sprint(term.Cluster),
		fmt.Sprint(term.Revision), fmt.Sprint(term.Lease), t.Request.DCS.Workspace.Replication, fmt.Sprint(c.joined.lease), fmt.Sprint(c.joined.created))
	barrier, parseErr := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if e != nil || parseErr != nil || barrier == 0 || barrier < c.joined.minReplay || ctx.Err() != nil {
		return ErrCandidate
	}
	// Read the same postmaster's TLS receiver and local replay position after
	// the leader's flush sample. No administrator SQL is opened across nodes.
	if c.Verify(ctx, guard) != nil || c.Replay < barrier || !t.boundReplacement(h, c) || !guard() || !c.joined.member(ctx, true) || ctx.Err() != nil {
		return ErrCandidate
	}
	return nil
}

func (t RejoinTarget) boundReplacement(h HandoffEvidence, c *LocalRejoin) bool {
	if c == nil || c.joined == nil || !importedSeat(c.pin, h) || c.pin != c.Standby || !dockerID.MatchString(c.ContainerID) {
		return false
	}
	s, m := c.joined, c.node
	return s.target != nil && s.target.previous == h.Previous && s.target.term == h.Current && s.original == nil && s.candidate == nil &&
		s.boot > 0 && s.revision == h.Current.Revision && s.created > s.revision && s.lease > 0 && s.lease != h.Current.Lease && s.lease != h.Previous.Lease &&
		s.minReplay >= t.MinReplay && reflect.DeepEqual(s.request, t.Request) && s.dcs.Previous == t.DCS.Previous && s.dcs.StrictSync == t.DCS.StrictSync &&
		m.owner == localRejoinOwner && m.image == t.Runner.Image && m.label == c.pin.Binding && m.scope == h.Current.Scope &&
		m.alias == "pg-"+strings.ToLower(c.pin.Seat) && m.name == m.scope+"-"+m.alias+"-replacement" && len(m.mounts) > 0 &&
		m.mounts[0] == (mount{"volume", c.pin.Volume, "/var/lib/postgresql/data", false})
}

// Query only the fixed, certificate-verified status endpoints. A standby's
// latest_end_lsn alone can be stale, so use the writer's live WAL barrier
// and independently check the third member as well.
const replacementHealth = `
system, alias, scope, leader, timeline, cluster, revision, lease, policy, target_lease, target_created = sys.argv[1:]
timeline = int(timeline)
strict = policy == "strict_sync"
require(policy in ("strict_sync", "async"))
names = {"pg-a", "pg-b", "pg-c"}
other, = names - {alias, leader}

def statuses(name, path):
    ctx = ssl.create_default_context(cafile="/run/supabase-ha/tls/pg-ca.crt")
    conn = http.client.HTTPSConnection(name, 8008, context=ctx, timeout=2)
    try:
        conn.request("GET", path)
        resp = conn.getresponse()
        require(resp.status == 200)
        body = resp.read(65537)
        require(len(body) <= 65536)
        return json.loads(body)
    finally:
        conn.close()

def healthy(s, name):
    require(s["patroni"]["scope"] == scope and s["patroni"]["name"] == name)
    require(str(s["database_system_identifier"]) == system and s["timeline"] == timeline)
    require(not any(s.get(k) for k in ("pause", "scheduled_restart", "pending_restart", "watchdog_failed")))

def registrations():
    cid, rows = snapshot(scope, ["leader","members/"+leader,"members/"+alias,"members/"+other,
                                 "config","initialize","maintenance","failover","sync"])
    key, source, local, peer, config, init, maintenance, failover, sync = rows
    require(leader_term(cid,key,leader) == (int(cluster),int(revision),int(lease)))
    require(maintenance is None and failover is None and int(source["lease"]) == int(lease))
    require(int(local["lease"]) == int(target_lease) and int(local["create_revision"]) == int(target_created))
    require(int(peer["lease"]) > 0 and int(peer["lease"]) not in (int(lease),int(target_lease)))
    require(base64.b64decode(init["value"],validate=True) == system.encode())
    def content(row):
        return json.loads(base64.b64decode(row["value"],validate=True))
    cfg = content(config)
    require(cfg.get("pause",False) is False)
    assigned = None
    if strict:
        require(cfg.get("synchronous_mode") is True and cfg.get("synchronous_mode_strict") is True
                and type(cfg.get("synchronous_node_count")) is int and cfg["synchronous_node_count"] == 1)
        state = content(sync)
        assigned = state["sync_standby"]
        require(state["leader"] == leader and assigned in (other,alias) and state.get("quorum",0) == 0)
    return (assigned, source["create_revision"], peer["create_revision"], peer["lease"],
            init["mod_revision"],config["mod_revision"],sync["mod_revision"] if strict else None)

def inspect_group():
    before = registrations()
    primary = statuses(leader,"/primary")
    healthy(primary,leader)
    require(primary["role"] in ("primary","master") and primary["state"] == "running")
    barrier = primary["xlog"]["location"]
    require(type(barrier) is int and barrier > 0)
    rows = primary["replication"]
    require(len(rows) == 2 and {r["application_name"] for r in rows} == {alias,other})
    require(all(r["state"] == "streaming" and r["usename"] == "ha_repl" for r in rows))
    if strict:
        require([r["application_name"] for r in rows if r["sync_state"]=="sync"] == [before[0]])
    peer = statuses(other,"/patroni")
    healthy(peer,other)
    require(peer["state"] in ("running","streaming") and peer["role"]=="replica" and peer["replication_state"]=="streaming")
    require(peer["tags"]["nofailover"] is True and not peer["tags"].get("nosync"))
    require(peer["xlog"]["paused"] is False and peer["xlog"]["replayed_location"] >= barrier)
    view = json.loads(rest("/cluster"))
    require(view["scope"] == scope and not view.get("pause") and not view.get("scheduled_switchover"))
    members = view["members"]
    require(len(members)==3 and {m["name"] for m in members}==names)
    for m in members:
        require(m["timeline"]==timeline and not m.get("scheduled_restart") and not m.get("pending_restart"))
        if m["name"] == leader:
            require(m["role"]=="leader" and m["state"]=="running")
        else:
            require(m["role"] in ("replica","sync_standby") and m["state"] in ("running","streaming"))
            require(m["tags"]["nofailover"] is True and not m["tags"].get("nosync"))
            require(not strict or (m["role"]=="sync_standby") == (before[0]==m["name"]))
    require(before == registrations())
    return barrier

print(inspect_group())
`

// Isolated Python ignores PYTHONPATH. Use the same pinned dependencies as start.sh.
var replacementProbe = "import sys\nsys.path.append('/opt/lab')\n" + restScript + "\n" + quorumBody + "\n" + replacementHealth
