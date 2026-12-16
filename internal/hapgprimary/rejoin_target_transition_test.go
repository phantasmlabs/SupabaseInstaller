package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func candidateReceipt(t *testing.T) (RejoinTarget, HandoffEvidence, LocalRejoin, TargetReceipt) {
	t.Helper()
	x, h, v := targetFixture(t)
	s := x.seat(h)
	s.created, s.lease, s.boot = h.Current.Revision+1, 99, 6
	a := TargetReceipt{Standby: v, ContainerID: strings.Repeat("c", 64), Boot: s.boot, Lease: s.lease, Created: s.created, Replay: s.minReplay}
	c := LocalRejoin{pin: v, ContainerID: a.ContainerID, joined: s, node: a.replacementMember(x.Runner, x.Request),
		StandbyStatus: StandbyStatus{Standby: v, InRecovery: true, ReadOnly: true, TLS: true, Streaming: true, Flush: s.minReplay, Replay: s.minReplay}}
	return x, h, c, a
}

func TestTargetReceiptBinding(t *testing.T) {
	x, h, c, a := candidateReceipt(t)
	if got, e := c.TargetReceipt(); e != nil || got != a {
		t.Fatal(got, e)
	}
	q := x.Request
	q.Action = "inspect"
	if !a.ValidFor(q) || c.node.name != h.Current.Scope+"-pg-b-replacement" || c.node.mounts[0].Source != a.Standby.Volume || !strings.Contains(c.node.args[1], seatStart) {
		t.Fatal("wrong replacement identity")
	}
	q.Leader, q.Target, q.Action = "B", "B", "ready"
	if !a.ValidFor(q) {
		t.Fatal("writer cannot observe replacement")
	}
	for _, change := range []func(*TargetReceipt){
		func(a *TargetReceipt) { a.Boot = 0 }, func(a *TargetReceipt) { a.Lease = h.Current.Lease }, func(a *TargetReceipt) { a.Created = h.Current.Revision },
		func(a *TargetReceipt) { a.ContainerID = "broken" }, func(a *TargetReceipt) { a.Replay = 0 }, func(a *TargetReceipt) { a.Standby.Seat = "A" },
		func(a *TargetReceipt) { a.Standby.Volume = h.Current.Scope + "-data-b" }, func(a *TargetReceipt) { a.Standby.Leader.SystemID = "43" },
	} {
		bad := a
		change(&bad)
		if bad.ValidFor(q) {
			t.Fatal("unbound identity")
		}
	}
	if _, e := x.ResumeTarget(t.Context(), h, a); e == nil {
		t.Fatal("resumed with no witness")
	}
	calls := 0
	x.Guard = func(context.Context, HandoffEvidence) error { calls++; return ErrOldWriter }
	next := x.Request
	next.Action = "inspect"
	next.ID = strings.Repeat("9", 32)
	next.Epoch++
	if _, e := c.AuthorizeTarget(t.Context(), x, h, next); e == nil || calls != 1 {
		t.Fatal("new identity must require witness", calls)
	}
	next.DCS.ID = strings.Repeat("a", 32)
	if _, e := c.AuthorizeTarget(t.Context(), x, h, next); e == nil || calls != 1 {
		t.Fatal("changed DCS reached witness")
	}
	c.TLS = false
	if _, e := c.TargetReceipt(); e == nil {
		t.Fatal("stale status accepted")
	}
}

func TestTargetVacancyKeepsMembership(t *testing.T) {
	_, h, _, a := candidateReceipt(t)
	role := fmt.Sprintf(`{"role":"replica","state":"streaming","timeline":%d,"tags":{"nofailover":true,"noloadbalance":true}}`, h.Current.Timeline)
	row := func(payload string, lease, created int64) dcsRead {
		return dcsRead{Count: 1, KVs: []dcsKV{{Lease: lease, Created: created, Value: []byte(payload)}}}
	}
	if !a.memberRow(row(role, a.Lease, a.Created), h.Current.Timeline) {
		t.Fatal("own lease rejected")
	}
	for _, bad := range []dcsRead{{}, row(role, a.Lease+1, a.Created), row(role, a.Lease, a.Created+1), row(strings.Replace(role, "replica", "primary", 1), a.Lease, a.Created), row(strings.Replace(role, "true", "false", 1), a.Lease, a.Created), row(strings.Replace(role, "noloadbalance", "nosync", 1), a.Lease, a.Created)} {
		if a.memberRow(bad, h.Current.Timeline) {
			t.Fatal("foreign or unlocked member")
		}
	}
}

func TestTargetPromotionRequiresReceipt(t *testing.T) {
	x, h, c, a := candidateReceipt(t)
	q := x.Request
	q.Action = "inspect"
	x.Runner.Replacement = &a
	p := ReplicaPin{runner: x.Runner, request: q, previous: h.Current, container: a.ContainerID, boot: a.Boot, replay: a.Replay}
	s := c.joined
	s.candidate = &p
	claim := PromotionClaim{Candidate: p.progress(), DeletedAt: a.Created + 1, ReadRevision: a.Created + 2}
	claim.Candidate.Eligible = true
	claim.Candidate.Synchronous = true
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	count := 0
	run := func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		count++
		if args[2] != a.ContainerID || args[7] != "pg-b" || !strings.Contains(args[6], `"rejoined":true`) || !strings.Contains(args[6], `"member_lease":99`) {
			t.Fatal("wrong delivery")
		}
		return []byte("promoted\n"), nil
	}
	if p.promoteCandidate(ctx, claim, run, nil) == nil {
		t.Fatal("bypassed rejoin hook")
	}
	changed := *s
	changed.lease++
	if p.promoteCandidate(ctx, claim, run, &changed) == nil {
		t.Fatal("lease changed")
	}
	if e := p.promoteCandidate(ctx, claim, run, s); e != nil || count != 1 {
		t.Fatal(e, count)
	}
}

func TestTargetGuardBAndC(t *testing.T) {
	python, e := exec.LookPath("python3")
	if e != nil {
		t.Skip("requires Python")
	}
	script := `
import time
ns={"__name__":"test"}
exec(open("promotion_local_guard.py").read(),ns)
encode=ns["encode"]
for seat in ("B","C"):
    name="pg-"+seat.lower()
    ticket=dict(cluster=1,scope="test",previous=100,deleted=105,reserved=110,seat=seat,rejoined=True,
        member_lease=55,member_created=103,system="123",strict=False,until=time.time_ns()+10000000000)
    member=dict(lease="55",create_revision="103",value="before")
    rows=[dict(create_revision="110",mod_revision="110",value=encode(seat+":105")),dict(value=encode("123")),
          dict(value=encode(name),lease="90",create_revision="111"),dict(value=encode("{}"),mod_revision="5"),None,None,member]
    def read(cluster,keys):
        assert keys[-1]==("/service/test/members/"+name,0)
        return 111,rows
    ns["read"]=read
    ns["validate"](ticket,True)
    member["create_revision"]="83"
    older=dict(ticket, member_created=83, joined_revision=80)
    ns["validate"](older,True)
    for bad in (dict(older,joined_revision=0),dict(older,joined_revision=83),dict(older,joined_revision=100)):
        try:
            ns["validate"](bad,True)
        except RuntimeError:
            continue
        raise AssertionError("invalid original registration")
    member["create_revision"]="103"
    member["lease"]="56"
    try:
        ns["validate"](ticket,True)
    except RuntimeError:
        continue
    raise AssertionError("replacement lease changed")
`
	if out, e := exec.CommandContext(t.Context(), python, "-I", "-B", "-c", script).CombinedOutput(); e != nil {
		t.Fatalf("%v %s", e, out)
	}
}

func TestTargetFollowingChain(t *testing.T) {
	x, h, c, a := candidateReceipt(t)
	q := x.Request
	q.Action, q.Leader, q.Target = "inspect", "A", "A"
	w := q.DCS.Workspace
	pub, key, e := ed25519.GenerateKey(nil)
	if e != nil {
		t.Fatal(e)
	}
	sign := func(from LeaderTerm, seat string, wal uint64) WriterGrant {
		to := from
		to.Revision += 10
		to.Lease += 10
		to.Timeline++
		to.Seat = seat
		now := time.Now().Add(-time.Hour)
		g := WriterGrant{Manifest: w.ManifestSHA256, Generation: w.Generation, Strict: w.Replication == "strict_sync", IssuedAt: now, ExpiresAt: now.Add(time.Second), Proof: HandoffEvidence{Previous: from, Current: to, OldWriterIsolated: true, Synchronous: true, ReplayTimeline: from.Timeline, ReplayLSN: wal, FlushLSN: wal}}
		if e := g.Sign(key); e != nil {
			t.Fatal(e)
		}
		return g
	}
	first := sign(h.Current, "A", a.Replay+10)
	second := sign(first.Proof.Current, "C", a.Replay+20)
	third := sign(second.Proof.Current, "A", a.Replay+30)
	next := third.Proof.Current
	history := []WriterGrant{first, second, third}
	if e := a.ValidateFollowing(q, next, history, pub); e != nil {
		t.Fatal(e)
	}
	if e := a.ValidateFollowing(q, next, history, make(ed25519.PublicKey, 32)); e == nil {
		t.Fatal("different signing key")
	}
	mutated := third
	mutated.Generation++
	participated := sign(h.Current, "B", a.Replay+10)
	for _, chain := range [][]WriterGrant{nil, {third}, {first, third}, {first, second, mutated}, {first, sign(first.Proof.Current, "C", a.Replay+9), third}, {participated, sign(participated.Proof.Current, "C", a.Replay+20), third}} {
		if a.ValidateFollowing(q, next, chain, pub) == nil {
			t.Fatal("accepted incomplete, unsafe or unsigned sequence")
		}
	}
	tr, e := a.following(q, next, history, pub)
	if e != nil {
		t.Fatal(e)
	}
	x.Runner.Replacement = &a
	p := ReplicaPin{runner: x.Runner, request: q, previous: next, container: a.ContainerID, boot: a.Boot, replay: tr.replay, following: tr}
	s := c.joined
	s.candidate = &p
	claim := PromotionClaim{Candidate: p.progress(), DeletedAt: next.Revision + 2, ReadRevision: next.Revision + 3}
	claim.Candidate.Eligible, claim.Candidate.Synchronous = true, true
	ctx, cancel := context.WithTimeout(t.Context(), time.Second*5)
	defer cancel()
	calls := 0
	run := func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		calls++
		if !strings.Contains(args[6], fmt.Sprintf(`"joined_revision":%d`, h.Current.Revision)) || !strings.Contains(args[6], fmt.Sprintf(`"previous":%d`, next.Revision)) {
			t.Fatal("lost independent registration and vacancy revisions")
		}
		return []byte("promoted\n"), nil
	}
	unsigned := p
	unsigned.following = nil
	if unsigned.promoteCandidate(ctx, claim, run, s) == nil {
		t.Fatal("unsigned transition")
	}
	stale := p
	stale.replay--
	if stale.matchesTarget(a) {
		t.Fatal("regressed WAL")
	}
	if e := p.promoteCandidate(ctx, claim, run, s); e != nil || calls != 1 {
		t.Fatal(e, calls)
	}
}
