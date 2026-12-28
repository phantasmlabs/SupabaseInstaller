package hapgprimary

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"strings"

	"supabase-manager/internal/contracts"
)

//go:embed clone.sh
var cloneScript string

const standbyOwner = "io.supabase-manager.ha.standby"

func standbyBinding(q contracts.HAStandbyRequest) string {
	w := q.DCS.Workspace
	h := sha256.Sum256([]byte(strings.Join([]string{"standby-v1", w.Scope, w.ID, w.SHA256, w.Seat, w.NodeID, w.ManifestSHA256, q.SeedID, q.SystemID}, "\x00")))
	return hex.EncodeToString(h[:])
}

func (m *member) asStandby(q contracts.HAStandbyRequest) {
	w := q.DCS.Workspace
	binding := standbyBinding(q)
	hash := sha256.Sum256([]byte(m.label + "\x00" + q.ID + "\x00" + binding))
	m.label = hex.EncodeToString(hash[:])
	m.owner = standbyOwner
	m.args = []string{"-euc", cloneScript + "\n" + startScript, "clone", q.SystemID, binding}
	suffix := strings.ToLower(w.Seat)
	m.mounts[0].Source = w.Scope + "-data-" + suffix
	m.mounts[1].Source = w.Scope + "-config-" + suffix
	m.mounts[1].Target = "/standby-config"
}
