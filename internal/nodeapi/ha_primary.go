package nodeapi

import (
	"crypto/sha256"
	"encoding/json"

	"supabase-manager/internal/contracts"
)

func primaryProof(q contracts.HAPrimaryRequest) [32]byte {
	q.Password, q.Action, q.DCS.Action = "", "", "check"
	b, _ := json.Marshal(q)
	return sha256.Sum256(b)
}
