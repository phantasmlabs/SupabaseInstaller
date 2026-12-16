package hapreflight

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

type overlapFixture struct {
	ReservationAgent
	stages, checks atomic.Int32
	fail           string
}

func (f *overlapFixture) StageRotation(_ context.Context, a, b contracts.HATrustRequest) (string, error) {
	f.stages.Add(1)
	if a.Seat == f.fail {
		return "", ErrTrustFailed
	}
	return strings.Repeat(strings.ToLower(a.Seat), 64), nil
}
func (f *overlapFixture) CheckRotation(_ context.Context, a, b contracts.HATrustRequest, d string) error {
	f.checks.Add(1)
	if d != strings.Repeat(strings.ToLower(a.Seat), 64) {
		return ErrTrustChanged
	}
	return nil
}
func TestTrustOverlap(t *testing.T) {
	f := newTrustFixture(t)
	a := f.op
	a.State = "installed"
	for i := range a.Members {
		a.Members[i].State = "verified"
	}
	b := a
	a.ExpiresAt = a.ExpiresAt.Add(-time.Hour)
	b.ID = strings.Repeat("9", 32)
	agent := &overlapFixture{fail: "B"}
	s := Reservations{Agent: agent}
	if got, err := s.PrepareOverlap(t.Context(), f.server, a, b); err == nil || got != (TrustOverlap{}) || agent.checks.Load() != 0 {
		t.Fatal("accepted partial staging")
	}
	agent.fail = ""
	pins, err := s.PrepareOverlap(t.Context(), f.server, a, b)
	if err != nil || agent.stages.Load() != 6 || agent.checks.Load() != 3 {
		t.Fatal(err, agent.stages.Load(), agent.checks.Load())
	}
	if s.VerifyOverlap(t.Context(), f.server, a, b, pins) != nil || agent.stages.Load() != 6 {
		t.Fatal("verification modified an installation")
	}
	pins.Digests[0] = pins.Digests[1]
	if s.VerifyOverlap(t.Context(), f.server, a, b, pins) == nil {
		t.Fatal("mixed receipt")
	}
	b.Members[2].NodeID = b.Members[1].NodeID
	if _, err := s.PrepareOverlap(t.Context(), f.server, a, b); err == nil || agent.stages.Load() != 6 {
		t.Fatal("called wrong Agent")
	}
}
