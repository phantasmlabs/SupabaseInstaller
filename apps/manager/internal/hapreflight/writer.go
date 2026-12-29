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

type WriterStore interface {
	BeginHAWriter(context.Context, contracts.HAWriter, [2]string) error
	UpdateHAWriter(context.Context, contracts.HAWriter, contracts.HAWriter) error
	HAWriter(context.Context, string) (contracts.HAWriter, error)
	HAWriters(context.Context) ([]contracts.HAWriter, error)
}

var (
	ErrWriterFailed  = errors.New("writer startup not confirmed")
	ErrWriterChanged = errors.New("writer routing not verified")
	ErrWriterCleanup = errors.New("writer shutdown pending")
)

const writerTimeout = 180 * time.Second

// Reconstruct the local database pin from the immutable deployment and both
// reserved replica runs. For stop, never require a live leader or valid TLS.
func (s Reservations) writerRequest(ctx context.Context, w contracts.HAWriter, action string) (contracts.HAWriterRequest, [2]string, error) {
	var req contracts.HAWriterRequest
	var ids [2]string
	if w.Seat != "A" && w.Seat != "B" && w.Seat != "C" || w.Port != 5432 {
		return req, ids, store.ErrHAConflict
	}
	i := int(w.Seat[0] - 'A')
	p, err := s.Store.HAPrimary(ctx, w.PrimaryID)
	if err != nil || p.State != "running" || p.ID != w.PrimaryID || p.ServerID != w.ServerID ||
		p.DCSID != w.DCSID || p.SeedID != w.SeedID || p.SystemID != w.SystemID || p.ManifestSHA256 != w.ManifestSHA256 || p.WorkspaceID != w.WorkspaceID {
		return req, ids, store.ErrHAConflict
	}
	d, err := s.Store.HADCS(ctx, p.DCSID)
	if err != nil || d.State != "running" || d.ID != p.DCSID || d.ServerID != p.ServerID ||
		d.WorkspaceID != p.WorkspaceID || d.ManifestSHA256 != p.ManifestSHA256 {
		return req, ids, store.ErrHAConflict
	}
	x, err := s.dcsInputs(ctx, d)
	if err != nil {
		return req, ids, err
	}
	m := x.server.Members[i]
	if x.server.State != "prepared" || m.Seat != w.Seat || m.NodeID != w.NodeID || m.Ports["writer"] <= 0 {
		return req, ids, store.ErrHAConflict
	}
	ids, err = s.replicaRuns(ctx, p, x.server)
	if err != nil {
		return req, ids, err
	}
	req = contracts.HAWriterRequest{ID: w.ID, PrimaryID: p.ID, SeedID: p.SeedID, SystemID: p.SystemID, Action: action,
		DCS: contracts.HADCSRequest{ID: d.ID, Action: "check",
			Workspace: workspaceRequest(x.server, x.allocation, x.workspace, i, "check"),
			Trust:     trustRequest(x.trust, x.server, i, "check"),
		},
	}
	if i != 0 {
		req.StandbyID = ids[i-1]
	}
	if action == "stop" {
		req.DCS.Action = "stop"
		return req, ids, nil
	}
	if action == "probe" && !x.trust.ExpiresAt.After(time.Now().Add(10*time.Minute)) {
		return req, ids, store.ErrHAConflict
	}
	leader, err := s.Writer(ctx, p.ID)
	if errors.Is(err, store.ErrHAConflict) {
		return req, ids, err
	}
	if err != nil || leader.SystemID != w.SystemID || leader.ServerID != w.ServerID {
		return req, ids, ErrWriterChanged
	}
	req.Leader = leader.Seat
	return req, ids, nil
}

func (s Reservations) StartWriter(ctx context.Context, id, seat string) (contracts.HAWriter, bool, error) {
	var zero contracts.HAWriter
	if seat != "A" && seat != "B" && seat != "C" {
		return zero, false, store.ErrHAConflict
	}
	rows, err := s.Store.HAWriters(ctx)
	if err != nil {
		return zero, false, err
	}
	for _, w := range rows {
		if w.ServerID == id && w.Seat == seat {
			got, err := s.VerifyWriter(ctx, w.ID)
			return got, false, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, writerTimeout)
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
	for _, r := range primaries {
		if r.ServerID == id {
			p = r
			break
		}
	}
	if p.State != "running" || p.ManifestSHA256 != server.ManifestSHA256 {
		return zero, false, store.ErrHAConflict
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	now := time.Now().UTC()
	w := contracts.HAWriter{ID: hex.EncodeToString(nonce[:]), ServerID: id, PrimaryID: p.ID, SeedID: p.SeedID,
		DCSID: p.DCSID, WorkspaceID: p.WorkspaceID, ManifestSHA256: p.ManifestSHA256, SystemID: p.SystemID,
		Seat: seat, NodeID: server.Members[seat[0]-'A'].NodeID, Port: 5432, State: "starting", CreatedAt: now, UpdatedAt: now}
	req, ids, err := s.writerRequest(ctx, w, "probe")
	if err != nil {
		return zero, false, err
	}
	if err = s.Agent.ApplyHAWriter(ctx, req); err != nil {
		if errors.Is(err, nodes.ErrHAWriterUnsupported) {
			return zero, false, err
		}
		return zero, false, ErrWriterFailed
	}
	if err = s.Store.BeginHAWriter(ctx, w, ids); err != nil {
		return zero, false, err
	}
	req.Action = "start"
	if s.Agent.ApplyHAWriter(ctx, req) == nil && s.checkWriter(ctx, w) == nil {
		next := w
		next.State, next.UpdatedAt = "running", time.Now().UTC()
		if s.Store.UpdateHAWriter(ctx, w, next) == nil {
			return next, true, nil
		}
	}
	if s.stopWriter(context.WithoutCancel(ctx), w) != nil {
		return zero, false, ErrWriterCleanup
	}
	return zero, false, ErrWriterFailed
}

// Compare the same switch record on both sides of the Agent observation.
// A proxy never becomes a source of authority for choosing a leader.
func (s Reservations) checkWriter(ctx context.Context, w contracts.HAWriter) error {
	before, err := s.currentSwitch(ctx, w.PrimaryID)
	if err != nil || before.State == "switching" {
		return ErrWriterChanged
	}
	req, _, err := s.writerRequest(ctx, w, "check")
	if err != nil || s.Agent.ApplyHAWriter(ctx, req) != nil {
		return ErrWriterChanged
	}
	if after, err := s.currentSwitch(ctx, w.PrimaryID); err != nil || after != before {
		return ErrWriterChanged
	}
	return nil
}

func (s Reservations) VerifyWriter(ctx context.Context, id string) (contracts.HAWriter, error) {
	var zero contracts.HAWriter
	w, err := s.Store.HAWriter(ctx, id)
	if err != nil {
		return zero, err
	}
	if w.State != "running" {
		return zero, store.ErrHAConflict
	}
	if err = s.checkWriter(ctx, w); err != nil {
		return zero, err
	}
	if current, err := s.Store.HAWriter(ctx, id); err != nil || current != w {
		return zero, ErrWriterChanged
	}
	return w, nil
}

func (s Reservations) StopWriter(ctx context.Context, id string) error {
	b, err := s.Store.HAWriter(ctx, id)
	if err != nil {
		return err
	}
	return s.stopWriter(ctx, b)
}

func (s Reservations) stopWriter(ctx context.Context, b contracts.HAWriter) error {
	if b.State == "stopped" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 105*time.Second)
	defer cancel()
	if b.State != "stopping" {
		next := b
		next.State, next.UpdatedAt = "stopping", time.Now().UTC()
		if err := s.Store.UpdateHAWriter(ctx, b, next); err != nil {
			if b.State == "running" && errors.Is(err, store.ErrHAConflict) {
				return store.ErrHAConflict
			}
			return ErrWriterCleanup
		}
		b = next
	}
	req, _, err := s.writerRequest(ctx, b, "stop")
	if err != nil || s.Agent.ApplyHAWriter(ctx, req) != nil {
		return ErrWriterCleanup
	}
	next := b
	next.State, next.UpdatedAt = "stopped", time.Now().UTC()
	if s.Store.UpdateHAWriter(ctx, b, next) != nil {
		return ErrWriterCleanup
	}
	return nil
}

func (s Reservations) ReconcileWriters(ctx context.Context, now time.Time) error {
	rows, err := s.Store.HAWriters(ctx)
	if err != nil {
		return err
	}
	for _, b := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if b.State == "stopping" || b.State == "starting" && !now.Before(b.CreatedAt.Add(writerTimeout)) {
			if s.stopWriter(ctx, b) != nil {
				err = ErrWriterCleanup
			}
		}
	}
	return err
}
