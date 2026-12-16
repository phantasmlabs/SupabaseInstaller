package hapgprimary

import (
	"os/exec"
	"testing"
	"time"

	"supabase-manager/internal/haconfig"
)

func TestLeadershipGate(t *testing.T) {
	now := time.Now()
	prev := LeaderTerm{Scope: "scope", Seat: "A", SystemID: "123", Timeline: 2, Cluster: 8, Revision: 120, Lease: 32}
	current := LeaderTerm{Scope: "scope", Seat: "B", SystemID: "123", Timeline: 3, Cluster: 8, Revision: 151, Lease: 54}
	o := LeaderObservation{term: current, started: now}
	if o.Ready(current, nil) != nil || o.Ready(prev, nil) != ErrOldWriter || o.Ready(LeaderTerm{}, nil) != ErrLeadershipUnknown {
		t.Fatal("term binding")
	}
	if o.ready(current, nil, now.Add(10*time.Second)) != ErrLeadershipUnknown || o.ready(current, nil, now.Add(-1)) != ErrLeadershipUnknown {
		t.Fatal("observation reused")
	}
	good := HandoffEvidence{Previous: prev, Current: current, OldWriterIsolated: true, ReplayTimeline: 2, FlushLSN: 1 << 25, ReplayLSN: 1<<25 - haconfig.MaxFailoverLagBytes}
	if o.ready(prev, &good, now) != nil {
		t.Fatal("lag limit rejected")
	}
	for _, edit := range []func(*HandoffEvidence){
		func(p *HandoffEvidence) { p.OldWriterIsolated = false },
		func(p *HandoffEvidence) { p.Current.Lease++ },
		func(p *HandoffEvidence) { p.Previous.Seat = "C" },
		func(p *HandoffEvidence) { p.ReplayTimeline++ },
		func(p *HandoffEvidence) { p.ReplayLSN-- },
		func(p *HandoffEvidence) { p.FlushLSN = 0 },
		func(p *HandoffEvidence) { p.ReplayLSN = 0 },
	} {
		p := good
		edit(&p)
		if o.ready(prev, &p, now) == nil {
			t.Fatal(p)
		}
	}
	for _, edit := range []func(*LeaderTerm){
		func(v *LeaderTerm) { v.SystemID = "9" },
		func(v *LeaderTerm) { v.Scope = "other" },
		func(v *LeaderTerm) { v.Cluster = 12 },
		func(v *LeaderTerm) { v.Revision = prev.Revision },
		func(v *LeaderTerm) { v.Lease = prev.Lease },
		func(v *LeaderTerm) { v.Timeline = prev.Timeline },
	} {
		b, p := o, good
		edit(&b.term)
		p.Current = b.term
		if b.ready(prev, &p, now) != ErrLeadershipUnknown {
			t.Fatal(p)
		}
	}
	o.strict = true
	good.Synchronous = true
	if o.ready(prev, &good, now) != ErrCandidate {
		t.Fatal("strict lag")
	}
	good.ReplayLSN = good.FlushLSN
	if o.ready(prev, &good, now) != nil {
		t.Fatal("caught up")
	}
	good.Synchronous = false
	if o.ready(prev, &good, now) != ErrCandidate {
		t.Fatal("not synchronous")
	}
}

func TestLeadershipProbe(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires python3")
	}
	if out, err := exec.Command(python, "-I", "-B", "testdata/leadership.py").CombinedOutput(); err != nil {
		t.Fatalf("leadership probe: %v %s", err, out)
	}
}
