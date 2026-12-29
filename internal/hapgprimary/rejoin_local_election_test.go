package hapgprimary

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestLocalRejoinReelectionGuard(t *testing.T) {
	p := sample(t)
	q := contracts.HASwitchRequest{ID: strings.Repeat("8", 32), Epoch: time.Now().UnixNano(), PrimaryID: p.ID, SeedID: p.SeedID, SystemID: p.SystemID, DCS: p.DCS, Leader: "A", Target: "A", Action: "ready"}
	term := gateTerm()
	term.Seat, term.Scope, term.SystemID = "B", q.DCS.Workspace.Scope, q.SystemID
	for _, mode := range []string{"missing", "replaced", "no lease", "no boot", "foreign", "stale", "lost", "unproven"} {
		s := &localSeat{revision: term.Revision, lease: 12, created: term.Revision + 1, boot: 91, minReplay: 12, original: &LocalFence{}, request: q}
		c := LocalRejoin{joined: s, pin: CleanStandby{Seat: "A", Leader: term}}
		switch mode {
		case "missing":
			c.joined = nil
		case "replaced":
			s.revision++
		case "no lease":
			s.lease = 0
		case "no boot":
			s.boot = 0
		case "foreign":
			s.request.SystemID = "123"
		case "stale":
			s.created--
		}
		called := false
		err := c.AuthorizeReelection(t.Context(), func() bool { called = true; return mode == "unproven" })
		if err == nil || s.candidate != nil || called != (mode == "lost" || mode == "unproven") {
			t.Fatalf("%s: %v called=%v", mode, err, called)
		}
		if _, err := c.RunReelection(t.Context(), LocalFailover{}, ReplicaPin{}); err != ErrCandidate {
			t.Fatal(mode, err)
		}
	}
}

func TestLocalRejoinPromotionRequiresPinnedLease(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p := ReplicaPin{previous: election(t).policy.Previous, container: strings.Repeat("a", 64), boot: 76, replay: lastFlush}
	p.previous.Seat, p.previous.Scope = "B", "sbi-ha-"+strings.Repeat("d", 32)
	p.request.DCS.Workspace.Seat = "A"
	p.request.DCS.Workspace.Replication = "strict_sync"
	claim := PromotionClaim{Candidate: p.progress(), DeletedAt: 105, ReadRevision: 110}
	claim.Candidate.Eligible = true
	claim.Candidate.Synchronous = true
	s := localSeat{candidate: &p, lease: 55, created: 103, revision: 100, boot: p.boot}
	calls := 0
	run := func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		calls++
		if args[2] != p.container || args[7] != "pg-a" || !strings.Contains(args[6], `"member_lease":55`) || !strings.Contains(args[6], `"member_created":103`) || !strings.Contains(args[6], `"rejoined":true`) {
			t.Fatal("unbound grant")
		}
		return []byte("promoted\n"), nil
	}
	if p.promoteLocked(ctx, claim, run) == nil || p.promoteCandidate(ctx, claim, run, nil) == nil {
		t.Fatal("unprotected promotion")
	}
	for _, mutate := range []func(*localSeat){func(s *localSeat) { s.candidate = nil }, func(s *localSeat) { s.boot++ }, func(s *localSeat) { s.lease = 0 }, func(s *localSeat) { s.created = 105 }, func(s *localSeat) { s.revision++ }} {
		bad := s
		mutate(&bad)
		if p.promoteCandidate(ctx, claim, run, &bad) == nil {
			t.Fatal("changed binding accepted")
		}
	}
	if p.promoteCandidate(ctx, claim, run, &s) != nil || calls != 1 {
		t.Fatal("expected exactly one promotion")
	}
}

func TestLocalRejoinGuardScript(t *testing.T) {
	const script = `
import time
ns={"__name__":"test"}
exec(open("promotion_local_guard.py").read(),ns)
encode=ns["encode"]
ticket=dict(cluster=1,scope="test",previous=100,deleted=105,reserved=110,seat="A",rejoined=True,
        member_lease=55,member_created=103,system="123",strict=False,until=time.time_ns()+10000000000)
member=dict(lease="55",create_revision="103",value="before")
rows=[dict(create_revision="110",mod_revision="110",value=encode("A:105")),dict(value=encode("123")),
      dict(value=encode("pg-a"),lease="90",create_revision="111"),
      dict(value=encode("{}"),mod_revision="5"),None,None,member]
def verify(change):
    seen=[]
    def read(cluster,keys):
        assert keys[-1]==("/service/test/members/pg-a",0)
        seen.append(True)
        return 111, rows if len(seen)==1 else rows[:6]+[change]
    ns["read"]=read
    ns["validate"](ticket,True)
verify(dict(member,value="after"))
for bad in (None,dict(member,lease="56"),dict(member,create_revision="104")):
    try:
        verify(bad)
    except RuntimeError:
        continue
    raise AssertionError("changed membership accepted")
`
	if out, err := exec.Command("python3", "-I", "-B", "-c", script).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
}
