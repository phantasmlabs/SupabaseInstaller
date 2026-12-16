package habootstrap

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"reflect"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

var errServer = errors.New("invalid HA server manifest")

// NewServer derives one immutable, secret-free startup manifest from an active
// allocation. Neither the temporary reservation nor the Agent files are needed.
func NewServer(a contracts.HAAllocation, slug string, now time.Time) (contracts.HAServer, error) {
	if a.State != "allocated" {
		return contracts.HAServer{}, errServer
	}
	return serverManifest(a, slug, now)
}

// ValidateServer verifies the exact projection of the stored allocation.
// Retirement can precede release. A retired manifest remains readable after
// release, but can never be used by ServerDatabase.
func ValidateServer(s contracts.HAServer, a contracts.HAAllocation) error {
	if s.State != "retired" && (s.State != "prepared" || a.State != "allocated") {
		return errServer
	}
	expected, err := serverManifest(a, s.Slug, s.CreatedAt)
	if err != nil {
		return err
	}
	expected.State = s.State
	s.CreatedAt = s.CreatedAt.UTC()
	if !reflect.DeepEqual(s, expected) {
		return errServer
	}
	return nil
}

func serverManifest(a contracts.HAAllocation, slug string, created time.Time) (contracts.HAServer, error) {
	created = created.UTC()
	if !contracts.ValidServerSlug(slug) || created.IsZero() || created.Before(a.CreatedAt) ||
		!time.Unix(0, created.UnixNano()).Equal(created) || ValidateAllocation(a) != nil {
		return contracts.HAServer{}, errServer
	}
	s := contracts.HAServer{
		ID: a.ID, AllocationID: a.ID, Scope: a.Scope, Slug: slug, State: "prepared",
		ConfigSHA256: a.ConfigSHA256, Generation: 1, CreatedAt: created,
	}
	for i, seat := range a.Plan.Members {
		db := a.Database.Members[i]
		m := contracts.HAServerMember{
			Seat: db.Seat, NodeID: seat.NodeID, Generation: seat.Generation, Initialization: db.Initialization,
			Ports: a.Plan.MemberPorts(i), Replicas: make(map[string]int, len(a.Plan.Services)),
		}
		for _, service := range a.Plan.Services {
			m.Replicas[service.Name] = service.Replicas[i]
		}
		for _, name := range []string{"gateway", "postgrest", "auth", "storage", "functions", "supavisor"} {
			if n, ok := m.Replicas[name]; !ok || n < 0 || n > 100 {
				return contracts.HAServer{}, errServer
			}
		}
		seen := make(map[int]bool, len(m.Ports))
		for _, port := range m.Ports {
			if port < 1 || port > 65535 || seen[port] {
				return contracts.HAServer{}, errServer
			}
			seen[port] = true
		}
		s.Members[i] = m
	}
	sum, err := manifestDigest(s)
	if err != nil {
		return contracts.HAServer{}, errServer
	}
	s.ManifestSHA256 = sum
	return s, nil
}

// Match the allocation checksum convention. Only state can change after
// preparation. Use UTC and canonical JSON for stable persistence and replay.
func manifestDigest(s contracts.HAServer) (string, error) {
	raw, err := json.Marshal(map[string]any{
		"id": s.ID, "allocationId": s.AllocationID, "scope": s.Scope, "slug": s.Slug,
		"configSha256": s.ConfigSHA256, "generation": s.Generation, "createdAt": s.CreatedAt.UTC(), "members": s.Members,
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

// ServerDatabase returns an independent copy of the verified, stored database
// configuration. A renderer upgrade must never rewrite an existing server.
func ServerDatabase(s contracts.HAServer, a contracts.HAAllocation) (*haconfig.Preview, error) {
	if s.State != "prepared" || ValidateServer(s, a) != nil {
		return nil, errServer
	}
	raw, err := json.Marshal(a.Database)
	if err != nil {
		return nil, errServer
	}
	var db haconfig.Preview
	if err := json.Unmarshal(raw, &db); err != nil {
		return nil, errServer
	}
	return &db, nil
}
