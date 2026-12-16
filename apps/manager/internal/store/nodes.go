package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/nodeidentity"
)

var (
	ErrNodeConflict    = errors.New("managed node identity or generation conflict")
	ErrNodeUnavailable = errors.New("managed node is unavailable")
)

// ManagedNode describes a remote Agent. Only GetNode reads the Agent's DER
// and the encrypted, generation-specific Manager client credential. No read
// API exposes an invitation digest.
type ManagedNode struct {
	ID            string
	Address       string
	FailureDomain string
	Fingerprint   string
	Generation    int64
	State         string
	ExpiresAt     time.Time
	LastSeen      time.Time
	Capabilities  []string
	CreatedAt     time.Time
	AgentCert     []byte           `json:"-"`
	Credential    secrets.Envelope `json:"-"`
}

func validNodeID(id string) bool {
	return id != "local" && nodeidentity.ValidName(id)
}

func validNodeAddress(address string) bool {
	_, err := nodeidentity.PrivateAddress(address)
	return err == nil
}

// Store precise instants as integers. Variable-width RFC3339 fractions do
// not sort chronologically across whole-second invitation boundaries.
func validNodeTime(t time.Time) bool {
	return !t.IsZero() && time.Unix(0, t.UnixNano()).Equal(t)
}

func validNodeCredential(e secrets.Envelope) bool {
	// Reject malformed AES-GCM nonces before they reach Cipher.Decrypt.
	return e.Version == 1 && len(e.Nonce) == 12 && len(e.Ciphertext) > 16
}

func fingerprintMatches(cert []byte, fingerprint string) bool {
	sum := sha256.Sum256(cert)
	return len(cert) > 0 && hex.EncodeToString(sum[:]) == fingerprint
}

const nodeSummary = `id,address,failure_domain,fingerprint,generation,state,expires_at_ns,last_seen_ns,created_at_ns,capability_version`

func scanNode(row interface{ Scan(...any) error }, withCredential bool) (ManagedNode, error) {
	var n ManagedNode
	var expires, seen sql.NullInt64
	var created, version int64
	fields := []any{&n.ID, &n.Address, &n.FailureDomain, &n.Fingerprint, &n.Generation, &n.State, &expires, &seen, &created, &version}
	if withCredential {
		fields = append(fields, &n.AgentCert, &n.Credential.Version, &n.Credential.Nonce, &n.Credential.Ciphertext)
	}
	if err := row.Scan(fields...); errors.Is(err, sql.ErrNoRows) {
		return ManagedNode{}, ErrNotFound
	} else if err != nil {
		return ManagedNode{}, fmt.Errorf("read managed node: %w", err)
	}
	if !validNodeID(n.ID) || !validNodeAddress(n.Address) || !nodeidentity.ValidName(n.FailureDomain) || n.Generation <= 0 {
		return ManagedNode{}, ErrNodeUnavailable
	}
	if withCredential && n.State == "active" && (!fingerprintMatches(n.AgentCert, n.Fingerprint) || !validNodeCredential(n.Credential)) {
		return ManagedNode{}, ErrNodeUnavailable
	}
	n.CreatedAt = time.Unix(0, created).UTC()
	if expires.Valid {
		n.ExpiresAt = time.Unix(0, expires.Int64).UTC()
	}
	if seen.Valid {
		n.LastSeen = time.Unix(0, seen.Int64).UTC()
		n.Capabilities = nodeidentity.Capabilities(int(version))
	}
	return n, nil
}

func (s *Store) GetNode(ctx context.Context, id string) (ManagedNode, error) {
	if !validNodeID(id) {
		return ManagedNode{}, ErrNodeUnavailable
	}
	return scanNode(s.db.QueryRowContext(ctx, `SELECT `+nodeSummary+`,
		agent_cert,COALESCE(credential_version,0),credential_nonce,credential_ciphertext FROM managed_nodes WHERE id=?`, id), true)
}

func (s *Store) ListNodes(ctx context.Context) ([]ManagedNode, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+nodeSummary+` FROM managed_nodes ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list managed nodes: %w", err)
	}
	defer rows.Close()
	nodes := make([]ManagedNode, 0)
	for rows.Next() {
		n, err := scanNode(rows, false)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

// InviteNode creates generation 1. An identity, including a revoked one,
// can only be reissued by RotateNode with its current generation.
func (s *Store) InviteNode(ctx context.Context, n ManagedNode, digest []byte, now time.Time) (ManagedNode, error) {
	if !validNodeAddress(n.Address) || !nodeidentity.ValidName(n.FailureDomain) || (n.Generation != 0 && n.Generation != 1) {
		return ManagedNode{}, ErrNodeUnavailable
	}
	return s.saveNodeInvitation(ctx, n, digest, now, false)
}

// RotateNode replaces an invitation or retires an active credential in
// one transaction. Address, identity, failure domain and creation time are
// immutable even if the caller passes a different value for those fields.
func (s *Store) RotateNode(ctx context.Context, n ManagedNode, digest []byte, now time.Time) (ManagedNode, error) {
	if n.Generation <= 0 || n.Generation == math.MaxInt64 {
		return ManagedNode{}, ErrNodeUnavailable
	}
	return s.saveNodeInvitation(ctx, n, digest, now, true)
}

func (s *Store) saveNodeInvitation(ctx context.Context, n ManagedNode, digest []byte, now time.Time, rotate bool) (ManagedNode, error) {
	if !validNodeID(n.ID) || !validNodeTime(now) || !validNodeTime(n.ExpiresAt) || !n.ExpiresAt.After(now) ||
		len(digest) != sha256.Size || len(n.Fingerprint) != 2*sha256.Size {
		return ManagedNode{}, ErrNodeUnavailable
	}
	if _, err := hex.DecodeString(n.Fingerprint); err != nil {
		return ManagedNode{}, ErrNodeUnavailable
	}
	n.Fingerprint = strings.ToLower(n.Fingerprint)
	var saved ManagedNode
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		if rotate {
			var generation, changed int64
			var previous []byte
			err := tx.QueryRowContext(ctx, `SELECT address,generation,changed_at_ns,invitation_digest FROM managed_nodes WHERE id=?`, n.ID).
				Scan(&n.Address, &generation, &changed, &previous)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if n.Generation != generation || now.UnixNano() < changed || hmac.Equal(previous, digest) {
				return ErrNodeConflict
			}
		}
		// Make expired claims reusable without deleting the old ID or
		// allowing clock rollback to revive the superseded invitation.
		if _, err := tx.ExecContext(ctx, `UPDATE managed_nodes SET state='revoked',invitation_digest=NULL,expires_at_ns=NULL,changed_at_ns=?
			WHERE state='pending' AND expires_at_ns<=? AND (address=? OR fingerprint=? OR invitation_digest=?)`,
			now.UnixNano(), now.UnixNano(), n.Address, n.Fingerprint, digest); err != nil {
			return fmt.Errorf("retire expired node invitations: %w", err)
		}
		var result sql.Result
		var err error
		if rotate {
			result, err = tx.ExecContext(ctx, `UPDATE OR IGNORE managed_nodes SET
				fingerprint=?,generation=generation+1,state='pending',changed_at_ns=?,expires_at_ns=?,invitation_digest=?,
				last_seen_ns=NULL,capability_version=0,agent_cert=NULL,credential_version=NULL,credential_nonce=NULL,credential_ciphertext=NULL
				WHERE id=? AND generation=?`, n.Fingerprint, now.UnixNano(), n.ExpiresAt.UnixNano(), digest, n.ID, n.Generation)
		} else {
			result, err = tx.ExecContext(ctx, `INSERT INTO managed_nodes
				(id,address,failure_domain,fingerprint,generation,state,created_at_ns,changed_at_ns,expires_at_ns,invitation_digest)
				VALUES(?,?,?,?,1,'pending',?,?,?,?) ON CONFLICT DO NOTHING`, n.ID, n.Address, n.FailureDomain, n.Fingerprint,
				now.UnixNano(), now.UnixNano(), n.ExpiresAt.UnixNano(), digest)
		}
		if err != nil {
			return fmt.Errorf("write node invitation: %w", err)
		}
		if count, err := result.RowsAffected(); err != nil {
			return err
		} else if count != 1 {
			return ErrNodeConflict
		}
		saved, err = scanNode(tx.QueryRowContext(ctx, `SELECT `+nodeSummary+` FROM managed_nodes WHERE id=?`, n.ID), false)
		return err
	})
	if err != nil {
		return ManagedNode{}, err
	}
	return saved, nil
}

// EnrollNode consumes a pending invitation after the caller verifies the
// Agent's proof. BEGIN IMMEDIATE serializes the constant-time digest check
// and credential write with competing enrollments, revocations and rotations.
func (s *Store) EnrollNode(ctx context.Context, id string, generation int64, digest, agentCert []byte, credential secrets.Envelope, now time.Time) error {
	if !validNodeID(id) || generation <= 0 || len(digest) != sha256.Size || !validNodeTime(now) || !validNodeCredential(credential) {
		return ErrNodeUnavailable
	}
	return s.InTx(ctx, func(tx *sql.Tx) error {
		var fingerprint, state string
		var current, issued int64
		var expires sql.NullInt64
		var expected []byte
		err := tx.QueryRowContext(ctx, `SELECT fingerprint,generation,state,changed_at_ns,expires_at_ns,invitation_digest
			FROM managed_nodes WHERE id=?`, id).Scan(&fingerprint, &current, &state, &issued, &expires, &expected)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("read node invitation: %w", err)
		}
		if state != "pending" || current != generation || now.UnixNano() < issued || !expires.Valid || now.UnixNano() >= expires.Int64 ||
			!hmac.Equal(digest, expected) || !fingerprintMatches(agentCert, fingerprint) {
			return ErrNodeUnavailable
		}
		result, err := tx.ExecContext(ctx, `UPDATE managed_nodes SET state='active',changed_at_ns=?,expires_at_ns=NULL,invitation_digest=NULL,
			agent_cert=?,credential_version=?,credential_nonce=?,credential_ciphertext=?
			WHERE id=? AND generation=? AND state='pending'`, now.UnixNano(), agentCert, credential.Version,
			credential.Nonce, credential.Ciphertext, id, generation)
		if err != nil {
			return fmt.Errorf("activate managed node: %w", err)
		}
		if count, err := result.RowsAffected(); err != nil {
			return err
		} else if count != 1 {
			return ErrNodeUnavailable
		}
		return nil
	})
}

func (s *Store) RevokeNode(ctx context.Context, id string, generation int64, now time.Time) error {
	if !validNodeID(id) || generation <= 0 || !validNodeTime(now) {
		return ErrNodeUnavailable
	}
	return s.updateManagedNode(ctx, id, ErrNodeConflict, `UPDATE managed_nodes SET
		state='revoked',changed_at_ns=?,expires_at_ns=NULL,last_seen_ns=NULL,capability_version=0,invitation_digest=NULL,
		agent_cert=NULL,credential_version=NULL,credential_nonce=NULL,credential_ciphertext=NULL
		WHERE id=? AND generation=?`, now.UnixNano(), id, generation)
}

// RecordNodeHeartbeat ignores out-of-order observations for the current
// credential. No heartbeat may activate a node, or cross a rotation.
func (s *Store) RecordNodeHeartbeat(ctx context.Context, id string, generation int64, now time.Time) error {
	return s.RecordNodeCapabilities(ctx, id, generation, now, 1)
}

// RecordNodeCapabilities publishes the verified protocol version and its
// observation time together. Late heartbeats cannot resurrect old permissions.
func (s *Store) RecordNodeCapabilities(ctx context.Context, id string, generation int64, now time.Time, version int) error {
	if !validNodeID(id) || generation <= 0 || !validNodeTime(now) || version < 1 || version > 3 {
		return ErrNodeUnavailable
	}
	return s.updateManagedNode(ctx, id, ErrNodeUnavailable, `UPDATE managed_nodes SET
		capability_version=CASE WHEN last_seen_ns IS NULL OR last_seen_ns<=? THEN ? ELSE capability_version END,
		last_seen_ns=CASE WHEN last_seen_ns IS NULL OR last_seen_ns<? THEN ? ELSE last_seen_ns END
		WHERE id=? AND generation=? AND state='active' AND changed_at_ns<=?`, now.UnixNano(), version,
		now.UnixNano(), now.UnixNano(), id, generation, now.UnixNano())
}

func (s *Store) updateManagedNode(ctx context.Context, id string, mismatch error, query string, args ...any) error {
	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("update managed node: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil || count == 1 {
		return err
	}
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM managed_nodes WHERE id=?`, id).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	return mismatch
}
