package hapreflight

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type StandbyStore interface {
	BeginHAStandby(context.Context, contracts.HAStandby) error
	UpdateHAStandby(context.Context, contracts.HAStandby, contracts.HAStandby) error
	HAStandby(context.Context, string) (contracts.HAStandby, error)
	HAStandbys(context.Context) ([]contracts.HAStandby, error)
}

var (
	ErrStandbyFailed  = errors.New("standby startup failed")
	ErrStandbyChanged = errors.New("standby replication not verified")
	ErrStandbyCleanup = errors.New("standby shutdown pending")
)

const standbyTimeout = 210 * time.Second

// Resolve both endpoints from the same immutable allocation. Use only the
// original seat for shutdown, even when the primary or quorum is unavailable.
func (s Reservations) standbyTargets(ctx context.Context, b contracts.HAStandby) (dcsInputs, error) {
	d, err := s.Store.HADCS(ctx, b.DCSID)
	if err != nil || d.State != "running" || d.ServerID != b.ServerID || d.WorkspaceID != b.WorkspaceID || d.ManifestSHA256 != b.ManifestSHA256 || (b.Seat != "B" && b.Seat != "C") || d.Members[b.Seat[0]-'A'].NodeID != b.NodeID {
		return dcsInputs{}, ErrStandbyChanged
	}
	return s.dcsInputs(ctx, d)
}
func standbyRequest(b contracts.HAStandby, x dcsInputs, action string) contracts.HAStandbyRequest {
	i := int(b.Seat[0] - 'A')
	if action == "export" {
		i = 0
	}
	mode := "check"
	if action == "stop" {
		mode = "stop"
	}
	d := contracts.HADCSRequest{ID: b.DCSID, Action: mode, Workspace: workspaceRequest(x.server, x.allocation, x.workspace, i, "check"), Trust: trustRequest(x.trust, x.server, i, "check")}
	return contracts.HAStandbyRequest{ID: b.ID, PrimaryID: b.PrimaryID, SeedID: b.SeedID, SystemID: b.SystemID, DCS: d, Action: action}
}

func (s Reservations) StartStandby(ctx context.Context, id, seat string) (contracts.HAStandby, bool, error) {
	var zero contracts.HAStandby
	if seat != "B" && seat != "C" {
		return zero, false, store.ErrHAConflict
	}
	rows, err := s.Store.HAStandbys(ctx)
	if err != nil {
		return zero, false, err
	}
	for _, b := range rows {
		if b.ServerID == id && b.Seat == seat {
			got, err := s.VerifyStandby(ctx, b.ID)
			return got, false, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, standbyTimeout)
	defer cancel()
	server, err := s.Store.HAServer(ctx, id)
	if err != nil {
		return zero, false, err
	}
	primaries, err := s.Store.HAPrimaries(ctx)
	if err != nil {
		return zero, false, err
	}
	var p contracts.HAPrimary
	for _, candidate := range primaries {
		if candidate.ServerID == id {
			p = candidate
			break
		}
	}
	if p.State != "running" || server.State != "prepared" || server.ManifestSHA256 != p.ManifestSHA256 {
		return zero, false, store.ErrHAConflict
	}
	if _, err = s.VerifyPrimary(ctx, p.ID); err != nil {
		return zero, false, ErrStandbyChanged
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	now := time.Now().UTC()
	b := contracts.HAStandby{ID: hex.EncodeToString(nonce[:]), ServerID: id, PrimaryID: p.ID, SeedID: p.SeedID, DCSID: p.DCSID, WorkspaceID: p.WorkspaceID, ManifestSHA256: p.ManifestSHA256, SystemID: p.SystemID, Seat: seat, NodeID: server.Members[seat[0]-'A'].NodeID, State: "starting", CreatedAt: now, UpdatedAt: now}
	x, err := s.standbyTargets(ctx, b)
	if err != nil {
		return zero, false, err
	}
	if !x.trust.ExpiresAt.After(now.Add(10 * time.Minute)) {
		return zero, false, store.ErrHAConflict
	}
	if _, err = s.Agent.ApplyHAStandby(ctx, standbyRequest(b, x, "probe")); err != nil {
		if errors.Is(err, nodes.ErrHAStandbyUnsupported) {
			return zero, false, err
		}
		return zero, false, ErrStandbyFailed
	}
	envelope, err := s.Store.HAServerEnvelope(ctx, server)
	if err != nil {
		return zero, false, err
	}
	keys, err := s.Cipher.OpenHAServerEnvelope(server, envelope)
	if err != nil {
		return zero, false, err
	}
	// No write takes place until the pinned primary is committed. A failed
	// export cannot leave an unconfirmed clone or trigger a replacement key.
	key, err := s.Agent.ApplyHAStandby(ctx, standbyRequest(b, x, "export"))
	defer clear(key)
	if errors.Is(err, nodes.ErrHAStandbyUnsupported) {
		return zero, false, err
	}
	if err != nil || !contracts.ValidHARootKey(key) {
		return zero, false, ErrStandbyFailed
	}
	if err = s.Store.BeginHAStandby(ctx, b); err != nil {
		return zero, false, err
	}
	req := standbyRequest(b, x, "start")
	req.Password, req.RootKey = keys.DatabasePassword, key
	_, err = s.Agent.ApplyHAStandby(ctx, req)
	clear(key)
	if err == nil {
		_, err = s.Agent.ApplyHAStandby(ctx, standbyRequest(b, x, "check"))
	}
	if err == nil {
		next := b
		next.State, next.UpdatedAt = "running", time.Now().UTC()
		if s.Store.UpdateHAStandby(ctx, b, next) == nil {
			return next, true, nil
		}
	}
	if s.stopStandby(context.WithoutCancel(ctx), b) != nil {
		return zero, false, ErrStandbyCleanup
	}
	return zero, false, ErrStandbyFailed
}

func (s Reservations) VerifyStandby(ctx context.Context, id string) (contracts.HAStandby, error) {
	var zero contracts.HAStandby
	b, err := s.Store.HAStandby(ctx, id)
	if err != nil {
		return zero, err
	}
	if b.State != "running" {
		return zero, store.ErrHAConflict
	}
	p, err := s.VerifyPrimary(ctx, b.PrimaryID)
	if err != nil || p.SystemID != b.SystemID || p.DCSID != b.DCSID || p.SeedID != b.SeedID {
		return zero, ErrStandbyChanged
	}
	x, err := s.standbyTargets(ctx, b)
	if err != nil {
		return zero, ErrStandbyChanged
	}
	if _, err = s.Agent.ApplyHAStandby(ctx, standbyRequest(b, x, "check")); err != nil {
		return zero, ErrStandbyChanged
	}
	if current, err := s.Store.HAStandby(ctx, id); err != nil || current != b {
		return zero, ErrStandbyChanged
	}
	if current, err := s.currentSwitch(ctx, b.PrimaryID); err != nil || current.ID != "" {
		return zero, ErrStandbyChanged
	}
	return b, nil
}

func (s Reservations) StopStandby(ctx context.Context, id string) error {
	b, err := s.Store.HAStandby(ctx, id)
	if err != nil {
		return err
	}
	return s.stopStandby(ctx, b)
}
func (s Reservations) stopStandby(ctx context.Context, b contracts.HAStandby) error {
	if b.State == "stopped" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 135*time.Second)
	defer cancel()
	if b.State != "stopping" {
		next := b
		next.State, next.UpdatedAt = "stopping", time.Now().UTC()
		if err := s.Store.UpdateHAStandby(ctx, b, next); err != nil {
			if b.State == "running" && errors.Is(err, store.ErrHAConflict) {
				return store.ErrHAConflict
			}
			return ErrStandbyCleanup
		}
		b = next
	}
	x, err := s.standbyTargets(ctx, b)
	if err != nil {
		return ErrStandbyCleanup
	}
	if _, err = s.Agent.ApplyHAStandby(ctx, standbyRequest(b, x, "stop")); err != nil {
		return ErrStandbyCleanup
	}
	next := b
	next.State, next.UpdatedAt = "stopped", time.Now().UTC()
	if s.Store.UpdateHAStandby(ctx, b, next) != nil {
		return ErrStandbyCleanup
	}
	return nil
}
func (s Reservations) ReconcileStandbys(ctx context.Context, now time.Time) error {
	rows, err := s.Store.HAStandbys(ctx)
	if err != nil {
		return err
	}
	for _, b := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if b.State == "stopping" || b.State == "starting" && !now.Before(b.CreatedAt.Add(standbyTimeout)) {
			if s.stopStandby(ctx, b) != nil {
				err = ErrStandbyCleanup
			}
		}
	}
	return err
}
