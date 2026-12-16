package secrets

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func haSecretFixture(t *testing.T) (*Cipher, contracts.HAServer, Envelope, contracts.ProjectSecrets) {
	t.Helper()
	c, err := NewCipher(bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	s := contracts.HAServer{
		ID: id, AllocationID: id, Scope: "sbi-ha-" + id, Slug: "bee", State: "prepared", Generation: 1,
		ConfigSHA256: strings.Repeat("b", 64), ManifestSHA256: strings.Repeat("c", 64), CreatedAt: time.Now().UTC(),
	}
	e, err := c.NewHAServerEnvelope(s)
	if err != nil {
		t.Fatal(err)
	}
	k, err := c.OpenHAServerEnvelope(s, e)
	if err != nil {
		t.Fatal(err)
	}
	return c, s, e, k
}

func rejectHAEnvelope(t *testing.T, c *Cipher, s contracts.HAServer, e Envelope) {
	t.Helper()
	if k, err := c.OpenHAServerEnvelope(s, e); err != ErrHAServerSecrets || k != (contracts.ProjectSecrets{}) {
		t.Fatal("invalid envelope exposed secret data or a non-uniform error")
	}
}

func TestHAServerEnvelopeOneIdentityPerServer(t *testing.T) {
	c, s, e, k := haSecretFixture(t)
	if len(k.VaultEncryptionKey) != 32 || len(k.RealtimeDBEncryptionKey) != 16 || len(k.SecretKeyBase) != 64 ||
		!validHAKey(k.AnonKey, k.JWTSecret, "anon", time.Now()) || !validHAKey(k.ServiceRoleKey, k.JWTSecret, "service_role", time.Now()) ||
		bytes.Contains(e.Ciphertext, []byte(k.JWTSecret)) || bytes.Contains(e.Ciphertext, []byte(k.DatabasePassword)) {
		t.Fatal("incorrect runtime identity or exposed plaintext")
	}
	reopened, err := NewCipher(bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	again, err := reopened.OpenHAServerEnvelope(s, e)
	if err != nil || again != k {
		t.Fatal("saved identity changed after reopen")
	}
	other, err := c.NewHAServerEnvelope(s)
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.OpenHAServerEnvelope(s, other)
	if err != nil || bytes.Equal(e.Nonce, other.Nonce) || k.JWTSecret == second.JWTSecret || k.DatabasePassword == second.DatabasePassword {
		t.Fatal("generator reused a nonce or credential")
	}
	if raw, err := c.Decrypt(s.ID, "database-password", e); err == nil || raw != nil {
		t.Fatal("HA credentials accepted for a standalone secret kind")
	}
}

func TestCryptoGeneratorDoesNotReturnPartialCredentials(t *testing.T) {
	// Exhaust the entropy source in turn at every field of the shared generator.
	available := 0
	for _, size := range []int{32, 32, 24, 48, 16, 12, 32, 32, 16, 32, 16} {
		source := bytes.NewReader(make([]byte, available+size-1))
		if partial, err := (CryptoGenerator{Random: source}).Generate(); err == nil || partial != (contracts.ProjectSecrets{}) {
			t.Fatal("incomplete random source produced usable credentials")
		}
		available += size
	}
}

func TestHAServerEnvelopeRejectsMismatchedIdentityOrCipher(t *testing.T) {
	c, s, e, _ := haSecretFixture(t)
	for _, mutate := range []func(*contracts.HAServer){
		func(s *contracts.HAServer) { s.ID = strings.Repeat("e", 32) },
		func(s *contracts.HAServer) { s.ManifestSHA256 = strings.Repeat("d", 64) },
	} {
		changed := s
		mutate(&changed)
		rejectHAEnvelope(t, c, changed, e)
	}
	for _, mutate := range []func(*contracts.HAServer){
		func(s *contracts.HAServer) { s.ID = "" },
		func(s *contracts.HAServer) { s.ID = strings.Repeat("A", 32) },
		func(s *contracts.HAServer) { s.Generation++ },
		func(s *contracts.HAServer) { s.Generation = 0 },
		func(s *contracts.HAServer) { s.State = "retired" },
		func(s *contracts.HAServer) { s.ManifestSHA256 = strings.Repeat("Z", 64) },
	} {
		changed := s
		mutate(&changed)
		rejectHAEnvelope(t, c, changed, e)
		if enc, err := c.NewHAServerEnvelope(changed); err != ErrHAServerSecrets || len(enc.Ciphertext) != 0 {
			t.Fatal("created credentials for an invalid identity")
		}
	}
	for _, invalid := range []*Cipher{nil, {}} {
		rejectHAEnvelope(t, invalid, s, e)
		if enc, err := invalid.NewHAServerEnvelope(s); err != ErrHAServerSecrets || len(enc.Ciphertext) != 0 {
			t.Fatal("empty cipher generated an envelope")
		}
	}
	wrong, err := NewCipher(bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	rejectHAEnvelope(t, wrong, s, e)
}

func TestMalformedSecretEnvelopeFailsWithoutPanic(t *testing.T) {
	c, s, e, _ := haSecretFixture(t)
	kind, _ := haServerKind(s)
	rejectHAEnvelope(t, c, s, Envelope{})
	for _, n := range []int{0, 1, len(e.Nonce) - 1, len(e.Nonce) + 1, 128} {
		changed := e
		changed.Nonce = make([]byte, n)
		if raw, err := c.Decrypt(s.ID, kind, changed); err == nil || raw != nil {
			t.Fatal("malformed nonce was accepted by Decrypt")
		}
		rejectHAEnvelope(t, c, s, changed)
	}
	for _, mutate := range []func(*Envelope){
		func(e *Envelope) { e.Version++ },
		func(e *Envelope) { e.Nonce = bytes.Clone(e.Nonce); e.Nonce[0] ^= 1 },
		func(e *Envelope) { e.Ciphertext = nil },
		func(e *Envelope) { e.Ciphertext = make([]byte, 4097) },
		func(e *Envelope) { e.Ciphertext = e.Ciphertext[:len(e.Ciphertext)-1] },
		func(e *Envelope) { e.Ciphertext = bytes.Clone(e.Ciphertext); e.Ciphertext[0] ^= 1 },
	} {
		changed := e
		mutate(&changed)
		rejectHAEnvelope(t, c, s, changed)
	}
}

func TestHAServerRejectsAuthenticatedInvalidPlaintext(t *testing.T) {
	c, s, _, k := haSecretFixture(t)
	kind, _ := haServerKind(s)
	reject := func(raw []byte) {
		t.Helper()
		e, err := c.Encrypt(s.ID, kind, raw)
		if err != nil {
			t.Fatal(err)
		}
		rejectHAEnvelope(t, c, s, e)
	}
	encode := func(v any) []byte {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal("test payload encoding failed")
		}
		return raw
	}
	raw := encode(k)
	var fields map[string]string
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal("test payload decoding failed")
	}
	for name := range fields {
		incomplete := maps.Clone(fields)
		delete(incomplete, name)
		reject(encode(incomplete))
	}
	for _, prefix := range []string{`{"jwtKeys":"forbidden",`, `{"jwtSecret":"duplicate",`, `{"AnonKey":"alias",`} {
		reject(append([]byte(prefix), raw[1:]...))
	}
	reject(append(raw, []byte("{}")...))
	reject([]byte("null"))
	for _, mutate := range []func(*contracts.ProjectSecrets){
		func(k *contracts.ProjectSecrets) { k.VaultEncryptionKey = strings.Repeat("g", 32) },
		func(k *contracts.ProjectSecrets) { k.RealtimeDBEncryptionKey = strings.Repeat("!", 16) },
		func(k *contracts.ProjectSecrets) { k.LogflarePrivateAccessToken = k.LogflarePublicAccessToken },
		func(k *contracts.ProjectSecrets) { k.AnonKey, k.ServiceRoleKey = k.ServiceRoleKey, k.AnonKey },
		func(k *contracts.ProjectSecrets) { k.AnonKey = k.AnonKey + "A" },
		func(k *contracts.ProjectSecrets) { k.ServiceRoleKey = "bad-credential" },
		func(k *contracts.ProjectSecrets) { k.ServiceRoleKey = "a.!.a" },
		func(k *contracts.ProjectSecrets) {
			k.AnonKey, _ = generatedAPIKey(k.JWTSecret, "anon", time.Now().UTC().AddDate(-11, 0, 0))
		},
		func(k *contracts.ProjectSecrets) {
			k.AnonKey, _ = generatedAPIKey(k.JWTSecret, "anon", time.Now().UTC().Add(time.Hour))
		},
	} {
		bad := k
		mutate(&bad)
		reject(encode(bad))
	}
}

func TestProbeTokenLifetimeAndRole(t *testing.T) {
	_, _, _, keys := haSecretFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	token, expires, err := PrivateProbeToken(keys, now)
	expected, _ := signAPIKey(keys.JWTSecret, "anon", now, now.Add(5*time.Minute))
	if err != nil || expires.Sub(now) != 5*time.Minute || token != expected || token == keys.AnonKey || token == keys.ServiceRoleKey {
		t.Fatal("unexpected temporary token")
	}
	keys.JWTSecret = ""
	if tok, _, err := PrivateProbeToken(keys, now); err == nil || tok != "" {
		t.Fatal("invalid keys signed a token")
	}
}

func TestRotateHAEnvelopeKeepsAllOtherCredentials(t *testing.T) {
	c, s, old, initial := haSecretFixture(t)
	current := old
	for range 2 {
		next, err := c.RotateHAEnvelope(s, current)
		if err != nil {
			t.Fatal(err)
		}
		k, err := c.OpenHAServerEnvelope(s, next)
		if err != nil || k.DatabasePassword == initial.DatabasePassword {
			t.Fatal("rotation failed", err)
		}
		k.DatabasePassword = initial.DatabasePassword
		if k != initial {
			t.Fatal("unrelated credentials changed")
		}
		for _, kind := range []string{"realtime", "singleton"} {
			before, err := c.HAWorkloadPassword(s, old, kind)
			if err != nil {
				t.Fatal(err)
			}
			after, err := c.HAWorkloadPassword(s, next, kind)
			if err != nil || before != after || after == "" {
				t.Fatal("derived identity drift")
			}
		}
		current = next
	}
}
