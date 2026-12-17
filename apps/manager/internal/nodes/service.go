// Package nodes manages remote Agent identities. Node registration never
// changes project placement or grants access to the local provisioner.
package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/nodeidentity"
)

const (
	requestTimeout = 3 * time.Second
	invitationTTL  = 10 * time.Minute
	pollInterval   = 15 * time.Second
	freshness      = 3 * pollInterval
)

var ErrInvalid = errors.New("invalid managed node parameters")

type Service struct {
	db               *store.Store
	inventory        InventorySource
	cipher           *secrets.Cipher
	now              func() time.Time
	dial             func(context.Context, string, string) (net.Conn, error)
	timeout          time.Duration
	minPort, maxPort int
}

func New(db *store.Store, cipher *secrets.Cipher, minPort, maxPort int) *Service {
	return NewWithInventory(db, cipher, minPort, maxPort, nil)
}

// NewWithInventory replaces only inventory reads. Registration, identity,
// heartbeat writes and deployments always use the managed node store.
func NewWithInventory(db *store.Store, cipher *secrets.Cipher, minPort, maxPort int, source InventorySource) *Service {
	s := &Service{db: db, cipher: cipher, now: time.Now, dial: (&net.Dialer{Timeout: requestTimeout}).DialContext, timeout: requestTimeout, minPort: minPort, maxPort: maxPort}
	if source == nil {
		source = managedInventory{s}
	}
	s.inventory = source
	return s
}

type Invitation struct {
	NodeID     string    `json:"nodeId"`
	Generation int64     `json:"generation"`
	Token      string    `json:"token"`
	ExpiresAt  time.Time `json:"expiresAt"`
}
type Registration struct {
	ID            string `json:"id"`
	Address       string `json:"address"`
	FailureDomain string `json:"failureDomain"`
	Fingerprint   string `json:"fingerprint"`
}
type Status struct {
	Registration
	Generation   int64     `json:"generation"`
	State        string    `json:"state"`
	Online       bool      `json:"online"`
	Capabilities []string  `json:"capabilities"`
	LastSeen     time.Time `json:"lastSeen,omitzero"`
	ExpiresAt    time.Time `json:"expiresAt,omitzero"`
}

func (s *Service) List(ctx context.Context) ([]Status, error) {
	nodes, err := s.inventory.Observations(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	result := make([]Status, 0, len(nodes))
	for _, n := range nodes {
		state := n.State
		if state == "pending" && !now.Before(n.ExpiresAt) {
			state = "expired"
		}
		age := now.Sub(n.LastSeen)
		result = append(result, Status{Registration: n.Registration,
			Generation: n.Generation, State: state, Online: state == "active" && !n.LastSeen.IsZero() && age >= 0 && age < freshness,
			Capabilities: append([]string{}, n.Capabilities...), LastSeen: n.LastSeen, ExpiresAt: n.ExpiresAt})
	}
	return result, nil
}

func (s *Service) Invite(ctx context.Context, r Registration) (Invitation, error) {
	if _, err := nodeidentity.PrivateAddress(r.Address); err != nil || !nodeidentity.ValidName(r.FailureDomain) {
		return Invitation{}, ErrInvalid
	}
	return s.issue(ctx, store.ManagedNode{ID: r.ID, Address: r.Address, FailureDomain: r.FailureDomain, Fingerprint: r.Fingerprint}, false)
}
func (s *Service) Rotate(ctx context.Context, id string, generation int64, fingerprint string) (Invitation, error) {
	if generation < 1 {
		return Invitation{}, ErrInvalid
	}
	return s.issue(ctx, store.ManagedNode{ID: id, Generation: generation, Fingerprint: fingerprint}, true)
}
func (s *Service) issue(ctx context.Context, n store.ManagedNode, rotate bool) (Invitation, error) {
	if !nodeidentity.ValidFingerprint(n.Fingerprint) {
		return Invitation{}, ErrInvalid
	}
	token, err := nodeidentity.NewToken(n.ID, n.Generation+1)
	if err != nil {
		return Invitation{}, ErrInvalid
	}
	save := s.db.InviteNode
	if rotate {
		save = s.db.RotateNode
	}
	now := s.now()
	n.ExpiresAt = now.Add(invitationTTL)
	saved, err := save(ctx, n, nodeidentity.Digest(token), now)
	if err != nil {
		return Invitation{}, err
	}
	return Invitation{NodeID: n.ID, Generation: saved.Generation, Token: token, ExpiresAt: saved.ExpiresAt}, nil
}
func (s *Service) Revoke(ctx context.Context, id string, generation int64) error {
	if !nodeidentity.ValidName(id) || id == "local" || generation < 1 {
		return ErrInvalid
	}
	return s.db.RevokeNode(ctx, id, generation, s.now())
}

func credentialKind(generation int64) string { return fmt.Sprintf("mtls:%d", generation) }

func (s *Service) Enroll(ctx context.Context, e nodeidentity.Enrollment) (nodeidentity.Grant, error) {
	id, gen, err := nodeidentity.ParseToken(e.Token)
	if err != nil || id != e.NodeID || gen != e.Generation {
		return nodeidentity.Grant{}, nodeidentity.ErrIdentity
	}
	n, err := s.db.GetNode(ctx, id)
	now := s.now()
	if err != nil || n.State != "pending" || gen != n.Generation || !now.Before(n.ExpiresAt) || e.Verify(n.Address, n.Fingerprint, now) != nil {
		return nodeidentity.Grant{}, nodeidentity.ErrIdentity
	}
	manager, err := nodeidentity.NewManager(id, gen, now)
	if err != nil {
		return nodeidentity.Grant{}, err
	}
	data, err := json.Marshal(manager)
	if err != nil {
		return nodeidentity.Grant{}, err
	}
	credential, err := s.cipher.Encrypt("node:"+id, credentialKind(gen), data)
	if err != nil {
		return nodeidentity.Grant{}, err
	}
	if err = s.db.EnrollNode(ctx, id, gen, nodeidentity.Digest(e.Token), e.Certificate, credential, s.now()); err != nil {
		return nodeidentity.Grant{}, err
	}
	return nodeidentity.Grant{NodeID: id, Generation: gen, ManagerCertificate: manager.Certificate}, nil
}
