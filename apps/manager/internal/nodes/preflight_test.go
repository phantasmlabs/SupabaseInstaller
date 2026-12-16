package nodes

import (
	"net/http/httptest"
	"slices"
	"testing"

	"supabase-manager/internal/nodeidentity"
)

func TestPlanningProbesUsePinnedAgentAndOldHeartbeat(t *testing.T) {
	s := newService(t)
	agent := enroll(t, s, "node-a", "10.1.1.1:9443", 0)
	server := agent.serve(t, agent.handler(2))
	routeTo(s, map[string]*httptest.Server{agent.address: server})
	if err := s.Heartbeat(t.Context(), agent.id, 1); err != nil {
		t.Fatal(err)
	}
	b, err := s.AgentBuild(t.Context(), agent.id, 1)
	if err != nil || !nodeidentity.ValidFingerprint(b.SHA256) || !slices.Equal(b.Capabilities, nodeidentity.Capabilities(1)) {
		t.Fatalf("agent build: %v %v", b, err)
	}
	if _, err = s.AgentBuild(t.Context(), agent.id, 2); err == nil {
		t.Fatal("wrong credential generation accepted")
	}
	for port, want := range map[int]bool{8101: true, 8102: false} {
		ok, err := s.PlanningPort(t.Context(), agent.id, 1, port)
		if err != nil || ok != want {
			t.Fatalf("port %d: %t %v", port, ok, err)
		}
	}
	for _, id := range []string{"local", "missing", ""} {
		if ok, err := s.PlanningPort(t.Context(), id, 1, 8101); ok || err == nil {
			t.Fatal("unexpected host fallback")
		}
	}
}
