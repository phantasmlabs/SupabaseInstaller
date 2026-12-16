package nodeidentity

import (
	"testing"
	"time"
)

func TestPinEndpointGenerationAndKey(t *testing.T) {
	now := time.Now()
	for _, address := range []string{"10.0.0.1:9443", "[fd11:22::5]:9443"} {
		agent, err := NewAgent("node", address, now)
		if err != nil {
			t.Fatal(err)
		}
		manager, err := NewManager("node", 2, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := PeerTLS("node", address, 2, manager, agent.Certificate, false, now); err != nil {
			t.Fatalf("endpoint %s: %v", address, err)
		}
		if _, err := PeerTLS("node", address, 1, manager, agent.Certificate, false, now); err == nil {
			t.Fatal("wrong generation accepted")
		}
		if err := agent.ValidateAgent("node", address, now.Add(366*24*time.Hour)); err == nil {
			t.Fatal("expired agent accepted")
		}
		agent.Seed = manager.Seed
		if err := agent.ValidateAgent("node", address, now); err == nil {
			t.Fatal("unrelated key accepted")
		}
	}
}
