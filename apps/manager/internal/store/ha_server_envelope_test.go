package store

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
)

func requireNoServerKeys(t *testing.T, s *Store, server contracts.HAServer, want error) {
	t.Helper()
	got, err := s.HAServerEnvelope(t.Context(), server)
	if !errors.Is(err, want) || !reflect.DeepEqual(got, secrets.Envelope{}) {
		t.Fatal("unsafe credential read")
	}
}

func TestHAServerEnvelopeCommitAndRetire(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "envelope.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	enrollHASeats(t, s)
	r := allocationLease(0)
	server := readyServer(t, s, r, "sealed", 1)
	requireNoServerKeys(t, s, server, ErrNotFound)
	cipher, err := secrets.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("only-the-service-can-decrypt-this")
	keys, err := cipher.Encrypt(server.ID, server.ManifestSHA256, secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []secrets.Envelope{
		{}, {Version: 2, Nonce: keys.Nonce, Ciphertext: keys.Ciphertext},
		{Version: 1, Nonce: keys.Nonce[:11], Ciphertext: keys.Ciphertext},
		{Version: 1, Nonce: make([]byte, 12), Ciphertext: keys.Ciphertext},
		{Version: 1, Nonce: keys.Nonce, Ciphertext: []byte("sensitive-value")},
		{Version: 1, Nonce: keys.Nonce, Ciphertext: keys.Ciphertext[:16]},
	} {
		err = s.PrepareHAServer(ctx, server, r.Report, bad)
		if !errors.Is(err, ErrHAConflict) || strings.Contains(err.Error(), "sensitive-value") {
			t.Fatal("unsafe envelope admission")
		}
	}
	if _, err = s.DB().Exec(`CREATE TRIGGER fail_ha_server_insert AFTER INSERT ON ha_servers
 BEGIN SELECT RAISE(ABORT,'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err = s.PrepareHAServer(ctx, server, r.Report, keys); err == nil {
		t.Fatal("missing write failure")
	}
	requireNoServerKeys(t, s, server, ErrNotFound)
	if _, err = s.DB().Exec("DROP TRIGGER fail_ha_server_insert"); err != nil {
		t.Fatal(err)
	}
	if err = s.PrepareHAServer(ctx, server, r.Report, keys); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	servers, err := s.HAServers(ctx)
	if err != nil || len(servers) != 1 {
		t.Fatal("lost manifest")
	}
	public, err := json.Marshal(servers)
	if err != nil {
		t.Fatal(err)
	}
	var manifest string
	if err = s.DB().QueryRow("SELECT manifest_json FROM ha_servers WHERE id=?", server.ID).Scan(&manifest); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{string(secret), base64.StdEncoding.EncodeToString(keys.Ciphertext), base64.StdEncoding.EncodeToString(keys.Nonce)} {
		if strings.Contains(manifest, value) || bytes.Contains(public, []byte(value)) {
			t.Fatal("credentials leaked into manifest")
		}
	}
	wrong := server
	wrong.Generation++
	requireNoServerKeys(t, s, wrong, ErrHAConflict)
	wrong = server
	wrong.State = "retired"
	requireNoServerKeys(t, s, wrong, ErrHAConflict)
	requireHAConflict(t, s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()))
	if _, err = s.DB().Exec("UPDATE ha_servers SET nonce=randomblob(12),ciphertext=randomblob(64)"); err == nil {
		t.Fatal("changed immutable credentials")
	}
	if _, err = s.DB().Exec(`INSERT OR REPLACE INTO ha_servers
 SELECT id,active_id,slug,http_host,state,created_at_ns,manifest_json,1,randomblob(12),randomblob(64) FROM ha_servers`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB().Exec(`CREATE TRIGGER fail_ha_server_retire AFTER UPDATE OF state ON ha_servers
 WHEN NEW.state='retired' BEGIN SELECT RAISE(ABORT,'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err = s.RetireHAServer(ctx, server.ID); err == nil {
		t.Fatal("missing retirement failure")
	}
	got, err := s.HAServerEnvelope(ctx, server)
	if err != nil || !reflect.DeepEqual(got, keys) {
		t.Fatal("credentials changed on replay or aborted retirement")
	}
	plain, err := cipher.Decrypt(server.ID, server.ManifestSHA256, got)
	if err != nil || !bytes.Equal(secret, plain) {
		t.Fatal("stored ciphertext not authentic")
	}
	if _, err = s.DB().Exec("DROP TRIGGER fail_ha_server_retire"); err != nil {
		t.Fatal(err)
	}
	if err = s.RetireHAServer(ctx, server.ID); err != nil {
		t.Fatal(err)
	}
	requireNoServerKeys(t, s, server, ErrNotFound)
	var erased bool
	if err = s.DB().QueryRow(`SELECT envelope_version IS NULL AND nonce IS NULL AND ciphertext IS NULL
 FROM ha_servers WHERE id=?`, server.ID).Scan(&erased); err != nil || !erased {
		t.Fatal("credentials remain after retirement")
	}
	if old, err := s.HAServer(ctx, server.ID); err != nil || old.State != "retired" || old.ManifestSHA256 != server.ManifestSHA256 {
		t.Fatal("retirement changed the public manifest")
	}
	if _, err = s.DB().Exec("UPDATE ha_servers SET envelope_version=1,nonce=randomblob(12),ciphertext=randomblob(64)"); err == nil {
		t.Fatal("repopulated retired credentials")
	}
}

func TestHAServerMissingOrMalformedEnvelopeFailsClosed(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	enrollHASeats(t, s)
	r := allocationLease(0)
	server := readyServer(t, s, r, "damaged", 1)
	if err := s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()); err != nil {
		t.Fatal(err)
	}
	// Simulate a damaged database, bypassing SQL constraints only in this fixture.
	if _, err := s.DB().Exec("DROP TRIGGER ha_server_envelope_immutable; PRAGMA ignore_check_constraints=ON"); err != nil {
		t.Fatal(err)
	}
	for _, fault := range []string{
		"envelope_version=2",
		"envelope_version=1,nonce=randomblob(1)",
		"nonce=randomblob(12),ciphertext=randomblob(16)",
		"envelope_version=NULL,nonce=NULL,ciphertext=NULL",
	} {
		if _, err := s.DB().Exec("UPDATE ha_servers SET " + fault); err != nil {
			t.Fatal(err)
		}
		requireNoServerKeys(t, s, server, ErrHAConflict)
		requireHAConflict(t, s.PrepareHAServer(ctx, server, r.Report, testServerEnvelope()))
	}
	if _, err := s.DB().Exec("PRAGMA ignore_check_constraints=OFF"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HAServer(ctx, server.ID); err != nil || !reflect.DeepEqual(server, got) {
		t.Fatal("unreadable manifest")
	}
	requireHAConflict(t, s.ReleaseHAAllocation(ctx, server.ID))
	if err := s.RetireHAServer(ctx, server.ID); err != nil {
		t.Fatal("missing keys prevented safe retirement")
	}
	requireNoServerKeys(t, s, server, ErrNotFound)
}
