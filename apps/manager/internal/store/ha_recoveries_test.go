package store

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRegionalRecoverySurvivesRestartAndRejectsCompetingPrimaries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manager.db")
	ctx := t.Context()
	open := func() *Store {
		t.Helper()
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	reg := HARecoveryRegistration{HARecoveryIdentity: HARecoveryIdentity{
		ProjectID: "bee", SystemID: "456", Attempt: strings.Repeat("c", 32),
		Manifest: strings.Repeat("0", 64), Controller: "south", Witness: "north", Term: "125",
	}, PublicKey: hex.EncodeToString(public)}
	if _, err := s.EnrollHARecovery(ctx, reg); err != nil {
		t.Fatal(err)
	}
	report := HARecoveryReport{HARecoveryIdentity: reg.HARecoveryIdentity, ObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
		State: "healthy", Primary: "A", Standbys: []string{"B", "C"}, Sequence: 1}
	send := func(p HARecoveryReport) error {
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		signature := ed25519.Sign(private, append([]byte(recoveryDomain), raw...))
		_, err = s.ReportHARecovery(ctx, p.ProjectID, raw, signature)
		return err
	}
	if err := send(report); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	requireHAConflict(t, send(report))
	// No native lifecycle operations or backup schedules are created by adoption.
	var count int
	if err := s.DB().QueryRow("SELECT count(*) FROM ha_servers").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	outcomes := make(chan error, 2)
	for _, primary := range []string{"B", "C"} {
		next := report
		next.State, next.Primary, next.Sequence = "degraded", primary, 2
		next.Standbys = []string{strings.Replace("BC", primary, "", 1)}
		go func() { outcomes <- send(next) }()
	}
	a, b := <-outcomes, <-outcomes
	if !((a == nil && errors.Is(b, ErrHAConflict)) || (b == nil && errors.Is(a, ErrHAConflict))) {
		t.Fatal(a, b)
	}
	list, err := s.ListHARecoveries(ctx)
	if err != nil || len(list) != 1 || list[0].Revision != 3 || list[0].Primary == "A" {
		t.Fatal(list, err)
	}
	if _, err = s.DB().Exec("UPDATE ha_recoveries SET observed_at=?", time.Now().Add(-3*time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	list, err = s.ListHARecoveries(ctx)
	if err != nil || len(list) != 1 || list[0].State != "stale" {
		t.Fatal(list, err)
	}
	report.Sequence = 3
	requireHAConflict(t, send(report))
	if _, err = s.RetireHARecovery(ctx, "bee", 3); err != nil {
		t.Fatal(err)
	}
	next := reg
	next.Attempt = strings.Repeat("d", 32)
	if _, err = s.EnrollHARecovery(ctx, next); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RetireHARecovery(ctx, "bee", 5); err != nil {
		t.Fatal(err)
	}
	_, err = s.EnrollHARecovery(ctx, reg)
	requireHAConflict(t, err)
}
