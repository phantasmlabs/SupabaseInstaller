package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
)

var nodeTime = time.Date(2026, 12, 12, 1, 0, 0, 125, time.UTC)

func testNode(t *testing.T, id, address string) (ManagedNode, []byte, []byte, secrets.Envelope) {
	t.Helper()
	agentCert := []byte("agent-der-" + id)
	hash := sha256.Sum256(agentCert)
	digest := sha256.Sum256([]byte("invitation-" + id))
	node := ManagedNode{
		ID: id, Address: address, FailureDomain: "zone-1",
		Fingerprint: hex.EncodeToString(hash[:]), ExpiresAt: nodeTime.Add(time.Minute),
	}
	cipher, err := secrets.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	credential, err := cipher.Encrypt("node:"+id, "mtls:1", []byte("private-client-der-"+id))
	if err != nil {
		t.Fatal(err)
	}
	return node, digest[:], agentCert, credential
}

func requireNodeError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func requireNoCredential(t *testing.T, n ManagedNode) {
	t.Helper()
	if len(n.AgentCert) != 0 || n.Credential.Version != 0 || len(n.Credential.Nonce) != 0 || len(n.Credential.Ciphertext) != 0 {
		t.Fatal("unexpected node certificate or credential")
	}
}

func TestManagedNodeRegistrationSurvivesRestartWithoutLeakingCredentials(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "manager.db")
	open := func() *Store {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	s := open()
	n, digest, cert, credential := testNode(t, "node-a", "10.0.0.1:8443")
	pending, err := s.InviteNode(ctx, n, digest, nodeTime)
	if err != nil || pending.State != "pending" || pending.Generation != 1 || !pending.CreatedAt.Equal(nodeTime) || !pending.ExpiresAt.Equal(n.ExpiresAt) {
		t.Fatalf("pending state=%s generation=%d expires=%v, err=%v", pending.State, pending.Generation, pending.ExpiresAt, err)
	}
	requireNoCredential(t, pending)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	requireNodeError(t, s.RecordNodeHeartbeat(ctx, n.ID, 1, nodeTime), ErrNodeUnavailable)
	requireNodeError(t, s.EnrollNode(ctx, n.ID, 2, digest, cert, credential, nodeTime), ErrNodeUnavailable)
	requireNodeError(t, s.EnrollNode(ctx, n.ID, 1, make([]byte, 32), cert, credential, nodeTime), ErrNodeUnavailable)
	requireNodeError(t, s.EnrollNode(ctx, n.ID, 1, digest, []byte("other certificate"), credential, nodeTime), ErrNodeUnavailable)
	requireNodeError(t, s.EnrollNode(ctx, n.ID, 1, digest, cert, secrets.Envelope{}, nodeTime), ErrNodeUnavailable)
	if err := s.EnrollNode(ctx, n.ID, 1, digest, cert, credential, nodeTime); err != nil {
		t.Fatal(err)
	}
	requireNodeError(t, s.EnrollNode(ctx, n.ID, 1, digest, cert, credential, nodeTime), ErrNodeUnavailable)
	seen := nodeTime.Add(5 * time.Second)
	if err := s.RecordNodeHeartbeat(ctx, n.ID, 1, seen); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordNodeHeartbeat(ctx, n.ID, 1, seen.Add(-time.Nanosecond)); err != nil {
		t.Fatalf("delayed heartbeat: %v", err)
	}
	requireNodeError(t, s.RecordNodeHeartbeat(ctx, n.ID, 2, seen.Add(time.Hour)), ErrNodeUnavailable)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	active, err := s.GetNode(ctx, n.ID)
	if err != nil || active.State != "active" || active.Generation != 1 || active.Fingerprint != n.Fingerprint || active.Address != n.Address || !active.LastSeen.Equal(seen) || !active.ExpiresAt.IsZero() {
		t.Fatalf("active state=%s generation=%d heartbeat=%v, err=%v", active.State, active.Generation, active.LastSeen, err)
	}
	if !bytes.Equal(active.AgentCert, cert) || !bytes.Equal(active.Credential.Ciphertext, credential.Ciphertext) {
		t.Fatal("changed agent identity or encrypted credential")
	}
	cipher, err := secrets.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if plaintext, err := cipher.Decrypt("node:"+n.ID, "mtls:1", active.Credential); err != nil || string(plaintext) != "private-client-der-node-a" {
		t.Fatalf("credential failed to round trip: %v", err)
	}
	if _, err := cipher.Decrypt("node:node-b", "mtls:1", active.Credential); err == nil {
		t.Fatal("accepted another node's credential")
	}
	var cleared bool
	if err := s.DB().QueryRow(`SELECT invitation_digest IS NULL FROM managed_nodes WHERE id=?`, n.ID).Scan(&cleared); err != nil || !cleared {
		t.Fatalf("invitation left behind after enrollment: %v", err)
	}
	raw, err := json.Marshal(active)
	if err != nil || bytes.Contains(bytes.ToLower(raw), []byte("credential")) || bytes.Contains(bytes.ToLower(raw), []byte("agentcert")) {
		t.Fatalf("node JSON exposes credentials: %v", err)
	}
	list, err := s.ListNodes(ctx)
	if err != nil || len(list) != 1 || list[0].ID != n.ID || !list[0].LastSeen.Equal(seen) {
		t.Fatalf("listed nodes = %d, %v", len(list), err)
	}
	requireNoCredential(t, list[0])
}

func TestManagedNodeEnrollmentIsSingleUseAcrossConnections(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "manager.db")
	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	n, digest, cert, credential := testNode(t, "node-a", "10.0.0.1:443")
	if _, err := a.InviteNode(ctx, n, digest, nodeTime); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, db := range []*Store{a, b} {
		go func() {
			<-start
			results <- db.EnrollNode(ctx, n.ID, 1, digest, cert, credential, nodeTime)
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrNodeUnavailable) {
		t.Fatalf("concurrent enrollment = %v and %v, want one winner", first, second)
	}
}

func TestManagedNodeConflictsExpiryAndAddressReuse(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	a, digestA, certA, credentialA := testNode(t, "node-a", "10.0.0.1:443")
	b, digestB, _, _ := testNode(t, "node-b", "[fd00::1]:443")
	if _, err := s.InviteNode(ctx, a, digestA, nodeTime); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"id", "address", "fingerprint"} {
		conflicting := b
		switch field {
		case "id":
			conflicting.ID = a.ID
		case "address":
			conflicting.Address = a.Address
		case "fingerprint":
			conflicting.Fingerprint = strings.ToUpper(a.Fingerprint)
		}
		_, err := s.InviteNode(ctx, conflicting, digestB, nodeTime)
		requireNodeError(t, err, ErrNodeConflict)
	}
	requireNodeError(t, s.EnrollNode(ctx, a.ID, 1, digestA, certA, credentialA, a.ExpiresAt), ErrNodeUnavailable)
	b.Address, b.Fingerprint, b.ExpiresAt = a.Address, a.Fingerprint, a.ExpiresAt.Add(time.Minute)
	if _, err := s.InviteNode(ctx, b, digestB, a.ExpiresAt); err != nil {
		t.Fatalf("expired pending node blocked a new invitation: %v", err)
	}
	old, err := s.GetNode(ctx, a.ID)
	if err != nil || old.State != "revoked" || !old.ExpiresAt.IsZero() {
		t.Fatalf("retired invitation state=%s, %v", old.State, err)
	}
	// Even a clock rollback must not resurrect the superseded invitation.
	requireNodeError(t, s.EnrollNode(ctx, a.ID, 1, digestA, certA, credentialA, nodeTime), ErrNodeUnavailable)
	a.Generation, a.ExpiresAt = 1, b.ExpiresAt
	_, err = s.RotateNode(ctx, a, digestA, a.ExpiresAt.Add(-time.Second))
	requireNodeError(t, err, ErrNodeConflict)
	if err := s.RevokeNode(ctx, b.ID, 1, a.ExpiresAt.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RotateNode(ctx, a, digestA, a.ExpiresAt.Add(-time.Second)); err != nil {
		t.Fatalf("revoked node did not release address: %v", err)
	}
}

func TestManagedNodeRotationRevocationAndGenerationFencing(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	a, digestA, certA, credentialA := testNode(t, "node-a", "10.0.0.1:443")
	b, digestB, _, _ := testNode(t, "node-b", "[fd00::1]:443")
	if _, err := s.InviteNode(ctx, a, digestA, nodeTime); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InviteNode(ctx, b, digestB, nodeTime); err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollNode(ctx, a.ID, 1, digestA, certA, credentialA, nodeTime); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordNodeHeartbeat(ctx, a.ID, 1, nodeTime); err != nil {
		t.Fatal(err)
	}
	c, digestC, certC, _ := testNode(t, "node-c", "10.0.0.3:443")
	now := nodeTime.Add(time.Second)
	rotation := ManagedNode{ID: a.ID, Generation: 1, Fingerprint: b.Fingerprint, ExpiresAt: c.ExpiresAt}
	_, err := s.RotateNode(ctx, rotation, digestC, now)
	requireNodeError(t, err, ErrNodeConflict)
	old, err := s.GetNode(ctx, a.ID)
	if err != nil || old.State != "active" || old.Generation != 1 || !bytes.Equal(old.Credential.Ciphertext, credentialA.Ciphertext) {
		t.Fatalf("conflicting rotation changed active credential: %v", err)
	}
	rotation.Fingerprint = c.Fingerprint
	next, err := s.RotateNode(ctx, rotation, digestC, now)
	if err != nil || next.Generation != 2 || next.State != "pending" || next.ID != a.ID || next.Address != a.Address || next.FailureDomain != a.FailureDomain || !next.CreatedAt.Equal(nodeTime) || !next.LastSeen.IsZero() {
		t.Fatalf("rotated node state=%s, generation=%d, err=%v", next.State, next.Generation, err)
	}
	requireNoCredential(t, next)
	_, err = s.RotateNode(ctx, rotation, digestA, now)
	requireNodeError(t, err, ErrNodeConflict)
	requireNodeError(t, s.RevokeNode(ctx, a.ID, 1, now), ErrNodeConflict)
	requireNodeError(t, s.RecordNodeHeartbeat(ctx, a.ID, 1, now), ErrNodeUnavailable)
	requireNodeError(t, s.EnrollNode(ctx, a.ID, 1, digestA, certA, credentialA, now), ErrNodeUnavailable)
	requireNodeError(t, s.EnrollNode(ctx, a.ID, 2, digestA, certC, credentialA, now), ErrNodeUnavailable)
	requireNodeError(t, s.EnrollNode(ctx, a.ID, 2, digestC, certA, credentialA, now), ErrNodeUnavailable)
	cipher, err := secrets.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := cipher.Encrypt("node:"+a.ID, "mtls:2", []byte("rotated"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollNode(ctx, a.ID, 2, digestC, certC, rotated, now); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordNodeHeartbeat(ctx, a.ID, 2, now); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeNode(ctx, a.ID, 2, now); err != nil {
		t.Fatal(err)
	}
	revoked, err := s.GetNode(ctx, a.ID)
	if err != nil || revoked.State != "revoked" || !revoked.LastSeen.IsZero() || !revoked.ExpiresAt.IsZero() {
		t.Fatalf("revoked state=%s, err=%v", revoked.State, err)
	}
	requireNoCredential(t, revoked)
	requireNodeError(t, s.RecordNodeHeartbeat(ctx, a.ID, 2, now), ErrNodeUnavailable)
	requireNodeError(t, s.EnrollNode(ctx, a.ID, 2, digestC, certC, rotated, now), ErrNodeUnavailable)
	rotation.Generation = 2
	reinvited, err := s.RotateNode(ctx, rotation, digestA, now)
	if err != nil || reinvited.Generation != 3 || reinvited.State != "pending" {
		t.Fatalf("reinvite generation=%d state=%s, %v", reinvited.Generation, reinvited.State, err)
	}
}

func TestManagedNodeRejectsInvalidInputsAndMissingIDs(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	n, digest, cert, credential := testNode(t, "node-a", "10.0.0.1:8443")
	for _, address := range []string{"", "10.0.0.1", "10.0.0.1:0", "10.0.0.1:080", "node.example.com:8443", "127.0.0.1:443", "169.254.1.1:443", "8.8.8.8:443", "[fd00::1%eth0]:443", "[::ffff:10.0.0.1]:443"} {
		bad := n
		bad.Address = address
		if _, err := s.InviteNode(ctx, bad, digest, nodeTime); !errors.Is(err, ErrNodeUnavailable) {
			t.Fatalf("accepted invalid address %q: %v", address, err)
		}
	}
	for _, id := range []string{"", "local", "-node", "node /", "NODE", strings.Repeat("a", 64)} {
		bad := n
		bad.ID = id
		_, err := s.InviteNode(ctx, bad, digest, nodeTime)
		requireNodeError(t, err, ErrNodeUnavailable)
	}
	for name, mutate := range map[string]func(*ManagedNode){
		"domain": func(n *ManagedNode) { n.FailureDomain = "" },
		"hash":   func(n *ManagedNode) { n.Fingerprint = strings.Repeat("g", 64) },
		"expiry": func(n *ManagedNode) { n.ExpiresAt = nodeTime },
	} {
		t.Run(name, func(t *testing.T) {
			bad := n
			mutate(&bad)
			_, err := s.InviteNode(ctx, bad, digest, nodeTime)
			requireNodeError(t, err, ErrNodeUnavailable)
		})
	}
	_, err := s.InviteNode(ctx, n, digest[:31], nodeTime)
	requireNodeError(t, err, ErrNodeUnavailable)
	_, err = s.GetNode(ctx, n.ID)
	requireNodeError(t, err, ErrNotFound)
	n.Generation = 1
	_, err = s.RotateNode(ctx, n, digest, nodeTime)
	requireNodeError(t, err, ErrNotFound)
	for i, err := range []error{
		s.EnrollNode(ctx, n.ID, 1, digest, cert, credential, nodeTime),
		s.RecordNodeHeartbeat(ctx, n.ID, 1, nodeTime),
		s.RevokeNode(ctx, n.ID, 1, nodeTime),
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) { requireNodeError(t, err, ErrNotFound) })
	}
}
