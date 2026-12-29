package hapreflight

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type trustFixture struct {
	reservationFixture
	server            contracts.HAServer
	op                contracts.HATrust
	mu                sync.Mutex
	calls             [3]int
	failC             bool
	completeBeforeCAS bool
}

func (f *trustFixture) HAServer(context.Context, string) (contracts.HAServer, error) {
	return f.server, nil
}
func (f *trustFixture) HATrusts(context.Context) ([]contracts.HATrust, error) {
	if f.op.State == "removed" {
		return nil, nil
	}
	return []contracts.HATrust{f.op}, nil
}
func (f *trustFixture) UpdateHATrust(_ context.Context, before, after contracts.HATrust) error {
	if f.completeBeforeCAS {
		f.op.State = "installed"
	}
	if f.op != before {
		return store.ErrHAConflict
	}
	f.op = after
	return nil
}
func (f *trustFixture) ApplyHATrust(_ context.Context, req contracts.HATrustRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.Action != "remove" || req.Files != nil || f.op.State != "removing" || req.ManifestSHA256 != f.server.ManifestSHA256 || !req.ValidAt(time.Now()) {
		panic("cleanup may only remove the original operation")
	}
	f.calls[req.Seat[0]-'A']++
	if f.failC && req.Seat == "C" {
		return errors.New("offline")
	}
	return nil
}

func newTrustFixture(t *testing.T) *trustFixture {
	t.Helper()
	sid := strings.Repeat("b", 32)
	server := contracts.HAServer{ID: sid, State: "prepared", Scope: "sbi-ha-" + sid, ManifestSHA256: strings.Repeat("c", 64)}
	for i := range server.Members {
		server.Members[i] = contracts.HAServerMember{Seat: string(rune('A' + i)), NodeID: string(rune('a' + i)), Generation: 3}
	}
	op, files, wipe, err := issueTrust(server, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer wipe()
	for i := range files {
		req := trustRequest(op, server, i, "install")
		req.Files = files[i]
		if !req.ValidAt(time.Now()) {
			t.Fatal("invalid seat bundle")
		}
	}
	return &trustFixture{server: server, op: op}
}

func TestHATrustReconcileCrashedInstall(t *testing.T) {
	f := newTrustFixture(t)
	f.failC = true
	f.op.Members[0].State = "verified"
	s := Reservations{Store: f, Agent: f}
	deadline := f.op.CreatedAt.Add(trustTimeout)
	if s.ReconcileTrust(t.Context(), deadline.Add(-1)) != nil || f.calls != [3]int{} {
		t.Fatal("interrupted a live request")
	}
	if !errors.Is(s.ReconcileTrust(t.Context(), deadline), ErrTrustCleanup) || f.op.State != "removing" || f.calls != [3]int{1, 1, 1} {
		t.Fatal("unconfirmed recipients must be included in cleanup")
	}
	f.failC = false
	if s.ReconcileTrust(t.Context(), deadline) != nil || f.op.State != "removed" || f.calls != [3]int{1, 1, 2} {
		t.Fatal("cleanup did not retry just the outstanding seat")
	}
}

func TestHATrustReconcileExpiryAndConcurrentCompletion(t *testing.T) {
	f := newTrustFixture(t)
	s := Reservations{Store: f, Agent: f}
	f.completeBeforeCAS = true
	if !errors.Is(s.ReconcileTrust(t.Context(), f.op.CreatedAt.Add(trustTimeout)), ErrTrustCleanup) || f.calls != [3]int{} {
		t.Fatal("a stale scan removed a concurrent completion")
	}
	f.completeBeforeCAS = false
	if s.ReconcileTrust(t.Context(), f.op.ExpiresAt.Add(-1)) != nil || f.calls != [3]int{} {
		t.Fatal("unexpected early expiry")
	}
	if s.ReconcileTrust(t.Context(), f.op.ExpiresAt) != nil || f.calls != [3]int{1, 1, 1} || f.op.State != "removed" {
		t.Fatal("expired files were not removed")
	}
}
