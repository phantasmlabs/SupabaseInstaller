package nodeapi

import (
	"crypto/sha256"
	"encoding/json"

	"supabase-manager/internal/contracts"
)

// One database process per seat. A key export must acquire the existing
// primary pin, while each standby uses its own workspace's database pin.
func standbyPin(q contracts.HAStandbyRequest) (string, string, [32]byte) {
	if q.Action == "export" {
		p := contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS}
		return "check", p.ID, primaryProof(p)
	}
	q.Password, q.RootKey, q.DCS.Action = "", nil, "check"
	action := q.Action
	q.Action = ""
	b, _ := json.Marshal(q)
	return action, q.ID, sha256.Sum256(b)
}
