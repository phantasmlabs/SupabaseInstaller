package nodeapi

import (
	"bytes"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestStandbyPinAndReceipt(t *testing.T) {
	q := contracts.HAStandbyRequest{ID: "standby", PrimaryID: "primary", SeedID: "seed", SystemID: "234", Action: "export", DCS: contracts.HADCSRequest{Action: "check"}}
	action, id, proof := standbyPin(q)
	p := contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS, Action: "start", Password: "not part of the pin"}
	if action != "check" || id != p.ID || proof != primaryProof(p) {
		t.Fatal("export not bound to the primary pin")
	}
	q.Action, q.Password, q.RootKey = "start", "credential", bytes.Repeat([]byte("a"), 64)
	_, id, start := standbyPin(q)
	if id != q.ID || start == proof {
		t.Fatal("wrong standby pin")
	}
	first := HAStandbyReceipt(q.RootKey, "challenge", nil, []byte("body"))
	q.RootKey[1] = 'b'
	if first == HAStandbyReceipt(q.RootKey, "challenge", nil, []byte("body")) || first == HAStandbyReceipt(nil, "challenge", nil, []byte("body")) {
		t.Fatal("receipt did not cover key")
	}
	q.Action, q.Password, q.RootKey, q.DCS.Action = "stop", "", nil, "stop"
	if _, _, stop := standbyPin(q); stop != start {
		t.Fatal("cannot stop original run without credentials")
	}
	q.PrimaryID = "different"
	if _, _, other := standbyPin(q); other == start {
		t.Fatal("accepted a different leader")
	}
}
