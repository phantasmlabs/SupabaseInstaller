package hapgprimary

import (
	"os/exec"
	"testing"
)

func TestFailoverReplicaProbe(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires python3")
	}
	if raw, err := exec.Command(python, "-I", "-B", "testdata/failover_replica.py").CombinedOutput(); err != nil {
		t.Fatal(err, string(raw))
	}
}

func TestFailoverReplicaBindings(t *testing.T) {
	f := election(t)
	o := EtcdVacancyObserver{Previous: f.policy.Previous}
	a := ReplicaPin{previous: o.Previous, container: "a"}
	a.request.DCS.Workspace.Seat = "B"
	a.request.DCS.Workspace.Replication = "strict_sync"
	b := a
	b.container = "b"
	b.request.DCS.Workspace.Seat = "C"
	bound, err := o.WithReplicas(a, b)
	if err != nil || !bound.StrictSync || bound.Sample == nil {
		t.Fatal("lost strict eligibility")
	}
	if _, err = o.WithReplicas(a, a); err == nil {
		t.Fatal("duplicate")
	}
	b.previous.Lease++
	if _, err = o.WithReplicas(a, b); err == nil {
		t.Fatal("old lease")
	}
}
