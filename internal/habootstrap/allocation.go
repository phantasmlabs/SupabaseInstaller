package habootstrap

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"regexp"
	"slices"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

var (
	allocationID  = regexp.MustCompile("^[0-9a-f]{32}$")
	errAllocation = errors.New("invalid HA allocation snapshot")
)

// NewAllocation consumes the original Manager snapshot and the stage after
// successful mTLS verification of all three Agents. Reproduce every digest
// here, before the temporary files and lease can be released.
func NewAllocation(r contracts.HAReservation, stage contracts.HAStage, now time.Time) (contracts.HAAllocation, error) {
	verified, err := verifyStage(stage, r, now)
	if err != nil {
		return contracts.HAAllocation{}, err
	}
	a := contracts.HAAllocation{
		ID: r.ID, StageID: stage.ID, Scope: verified.preview.Scope, State: "allocated", CreatedAt: now.UTC(),
		Plan: r.Plan, Members: stage.Members, Database: *verified.preview,
	}
	// The plan's only slice must survive reuse of the reservation by the caller.
	a.Plan.Services = slices.Clone(r.Plan.Services)
	if !boundAllocation(a) {
		return contracts.HAAllocation{}, errAllocation
	}
	a.ConfigSHA256, err = allocationDigest(a)
	if err != nil {
		return contracts.HAAllocation{}, errAllocation
	}
	return a, nil
}

// ValidateAllocation checks the persisted record, including a released one.
// It must not depend on an unexpired lease, live Agents or today's renderer.
// The checksum detects corruption. Admission and state transitions still
// require the Manager's trusted store.
func ValidateAllocation(a contracts.HAAllocation) error {
	if !boundAllocation(a) || len(a.ConfigSHA256) != sha256.Size*2 {
		return errAllocation
	}
	sum, err := allocationDigest(a)
	if err != nil || sum != a.ConfigSHA256 {
		return errAllocation
	}
	return nil
}

func boundAllocation(a contracts.HAAllocation) bool {
	p, db := a.Plan, a.Database
	if (a.State != "allocated" && a.State != "released") || !allocationID.MatchString(a.ID) || !allocationID.MatchString(a.StageID) ||
		a.CreatedAt.IsZero() || !time.Unix(0, a.CreatedAt.UnixNano()).Equal(a.CreatedAt) ||
		a.Scope != "sbi-ha-"+a.ID || db.Scope != a.Scope ||
		p.Mode != contracts.DeploymentModeHA || p.SourceProjectID != "" || p.RecoveryPointID != "" ||
		(p.Replication != "async" && p.Replication != "strict_sync") || db.Replication != p.Replication ||
		len(p.Services) != 6 || !bytes.HasPrefix(bytes.TrimSpace(db.Writer), []byte("{")) {
		return false
	}
	seen := make(map[string]bool, len(a.Members))
	writers := 0
	for i, member := range a.Members {
		seat, stored := p.Members[i], db.Members[i]
		init := "standby_clone"
		if i == 0 {
			init = "bootstrap"
		}
		if member.Seat != string(rune('A'+i)) || member.State != "verified" || member.NodeID != seat.NodeID ||
			!nodeidentity.ValidName(seat.NodeID) || seat.NodeID == contracts.LocalNodeID || seen[seat.NodeID] ||
			seat.Generation < 1 || seat.Generation > (1<<53)-1 || len(member.SHA256) != sha256.Size*2 || !nodeidentity.ValidFingerprint(member.SHA256) ||
			stored.Seat != member.Seat || stored.NodeID != member.NodeID || stored.Initialization != init ||
			stored.WriterPort != p.MemberPorts(i)["writer"] || stored.Patroni["scope"] != a.Scope {
			return false
		}
		seen[seat.NodeID] = true
		if seat.Writer {
			writers++
		}
	}
	return writers >= 2 && p.Ingress.WriterPort > 0 && p.Ingress.WriterPort <= 65535
}

// Canonicalize all immutable fields using RFC 8785. In particular, Writer
// is raw JSON and Patroni contains nested maps whose Go types change after
// decoding. State can only change from allocated to released in the store.
func allocationDigest(a contracts.HAAllocation) (string, error) {
	raw, err := json.Marshal(map[string]any{
		"id": a.ID, "stageId": a.StageID, "scope": a.Scope, "createdAt": a.CreatedAt.UTC(),
		"plan": a.Plan, "members": a.Members, "database": a.Database,
	})
	if err != nil {
		return "", err
	}
	data := jsontext.Value(raw)
	if err := data.Canonicalize(); err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
