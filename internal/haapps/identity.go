package haapps

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"

	"supabase-manager/internal/contracts"
)

const identityLabel = "io.supabase-manager.ha.identity-v1"

// Bind every managed service to the same immutable project signing identity.
// Exclude the seat, app run and replica index. Never read Config.Env back from
// Docker or put a reusable bearer token or signing key on the command line.
func projectIdentity(q contracts.HAAppRequest) string {
	w := q.DCS.Workspace
	mac := hmac.New(sha256.New, []byte(q.JWTSecret))
	mac.Write([]byte("ha/app-identity/v1\x00" + w.ServerID + "\x00" + w.ManifestSHA256))
	return hex.EncodeToString(mac.Sum(nil))
}

type replicaIdentity struct {
	value string
	known bool
}

func newReplicaIdentity(q contracts.HAAppRequest) replicaIdentity {
	if q.Action == "start" {
		return replicaIdentity{value: projectIdentity(q), known: true}
	}
	return replicaIdentity{}
}

// A start must match the supplied key, including retries. A credential-free
// check may observe a wholly legacy deployment, never a mixture. Stop uses
// the original ownership checks even when signing identities have diverged.
func (p *replicaIdentity) accept(labels map[string]string) bool {
	value, present := labels[identityLabel]
	if present && !digest.MatchString("sha256:"+value) {
		return false
	}
	if !p.known {
		p.value, p.known = value, true
	}
	return value == p.value
}
