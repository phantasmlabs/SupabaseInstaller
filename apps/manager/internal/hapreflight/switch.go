package hapreflight

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type SwitchStore interface {
	HASwitches(context.Context) ([]contracts.HASwitch, error)
	ClaimHASwitch(context.Context, contracts.HASwitch, contracts.HASwitch, [2]string) error
	PendingHASwitches(context.Context) ([]contracts.HASwitch, error)
	ConfirmHASwitch(context.Context, contracts.HASwitch, [2]string) error
	FinishHASwitch(context.Context, contracts.HASwitch, contracts.HASwitch) error
}

var (
	ErrSwitchPending = errors.New("Patroni switchover pending")
	ErrSwitchChanged = errors.New("Patroni roles could not be verified")
)

func (s Reservations) currentSwitch(ctx context.Context, id string) (contracts.HASwitch, error) {
	rows, err := s.Store.HASwitches(ctx)
	if err != nil {
		return contracts.HASwitch{}, err
	}
	for _, h := range rows {
		if h.PrimaryID == id {
			return h, nil
		}
	}
	return contracts.HASwitch{}, nil
}

// The actual topology always comes from the immutable primary and its two
// current standby runs. The HTTP caller can only choose a destination seat.
type switchGroup struct {
	agent    ReservationAgent
	requests [3]contracts.HASwitchRequest
}

func (s Reservations) switchGroup(ctx context.Context, p contracts.HAPrimary, h contracts.HASwitch) (switchGroup, error) {
	var g switchGroup
	if p.State != "running" || p.ID != h.PrimaryID || p.ServerID != h.ServerID || p.SystemID != h.SystemID {
		return g, store.ErrHAConflict
	}
	d, err := s.Store.HADCS(ctx, p.DCSID)
	if err != nil {
		return g, err
	}
	if d.ID != p.DCSID || d.State != "running" || d.ServerID != p.ServerID || d.WorkspaceID != p.WorkspaceID || d.ManifestSHA256 != p.ManifestSHA256 {
		return g, store.ErrHAConflict
	}
	x, err := s.dcsInputs(ctx, d)
	if err != nil {
		return g, err
	}
	// Reserve time for a return to A before leaving it. Recovery of an
	// existing operation remains possible for the whole certificate lifetime.
	minimumExpiry := time.Now()
	if h.CreatedAt.IsZero() {
		minimumExpiry = minimumExpiry.Add(10 * time.Minute)
	}
	if x.server.State != "prepared" || !x.trust.ExpiresAt.After(minimumExpiry) {
		return g, store.ErrHAConflict
	}
	ids, err := s.replicaRuns(ctx, p, x.server)
	if err != nil {
		return g, err
	}
	g.agent = s.Agent
	for i := range g.requests {
		g.requests[i] = contracts.HASwitchRequest{ID: h.ID, Epoch: h.UpdatedAt.UnixNano(), PrimaryID: p.ID, SeedID: p.SeedID, SystemID: p.SystemID,
			DCS: contracts.HADCSRequest{ID: d.ID, Action: "check", Workspace: workspaceRequest(x.server, x.allocation, x.workspace, i, "check"), Trust: trustRequest(x.trust, x.server, i, "check")}}
	}
	g.requests[1].StandbyID, g.requests[2].StandbyID = ids[0], ids[1]
	return g, nil
}

// Bind each operation to the two exact replica runs on the same manifest.
func (s Reservations) replicaRuns(ctx context.Context, p contracts.HAPrimary, server contracts.HAServer) ([2]string, error) {
	var ids [2]string
	rows, err := s.Store.HAStandbys(ctx)
	if err != nil {
		return ids, err
	}
	for _, b := range rows {
		if b.PrimaryID != p.ID {
			continue
		}
		if b.State != "running" || b.SeedID != p.SeedID || b.SystemID != p.SystemID || b.ServerID != p.ServerID || b.DCSID != p.DCSID || b.ManifestSHA256 != p.ManifestSHA256 || b.WorkspaceID != p.WorkspaceID || b.Seat != "B" && b.Seat != "C" {
			return ids, store.ErrHAConflict
		}
		i := b.Seat[0] - 'A'
		if ids[i-1] != "" || server.Members[i].NodeID != b.NodeID {
			return ids, store.ErrHAConflict
		}
		ids[i-1] = b.ID
	}
	if ids[0] == "" || ids[1] == "" {
		return ids, store.ErrHAConflict
	}
	return ids, nil
}

func (g *switchGroup) call(ctx context.Context, seat, action, leader, target string) error {
	q := g.requests[seat[0]-'A']
	q.Action, q.Leader, q.Target = action, leader, target
	return g.agent.ApplyHASwitch(ctx, q)
}
func (g *switchGroup) check(ctx context.Context, action, leader string) error {
	var wg sync.WaitGroup
	var errs [3]error
	for i, seat := range []string{"A", "B", "C"} {
		wg.Go(func() { errs[i] = g.call(ctx, seat, action, leader, leader) })
	}
	wg.Wait()
	return errors.Join(errs[:]...)
}

func (s Reservations) VerifySwitch(ctx context.Context, id string) (contracts.HASwitch, error) {
	var zero contracts.HASwitch
	h, err := s.currentSwitch(ctx, id)
	if err != nil {
		return zero, err
	}
	if h.State != "active" {
		return zero, store.ErrHAConflict
	}
	p, err := s.Store.HAPrimary(ctx, id)
	if err != nil {
		return zero, err
	}
	g, err := s.switchGroup(ctx, p, h)
	if err != nil {
		return zero, err
	}
	if err = g.check(ctx, "ready", h.Leader); err != nil {
		if errors.Is(err, nodes.ErrHASwitchUnsupported) {
			return zero, nodes.ErrHASwitchUnsupported
		}
		return zero, ErrSwitchChanged
	}
	if current, err := s.currentSwitch(ctx, id); err != nil || current != h {
		return zero, ErrSwitchChanged
	}
	return h, nil
}

func (s Reservations) Switch(ctx context.Context, id, target string) (contracts.HASwitch, error) {
	var zero contracts.HASwitch
	if target != "A" && target != "B" && target != "C" {
		return zero, store.ErrHAConflict
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	p, err := s.Store.HAPrimary(ctx, id)
	if err != nil {
		return zero, err
	}
	before, err := s.currentSwitch(ctx, id)
	if err != nil {
		return zero, err
	}
	h := before
	switch before.State {
	case "":
		if target == "A" {
			return zero, store.ErrHAConflict
		}
		var nonce [16]byte
		rand.Read(nonce[:])
		h = contracts.HASwitch{ID: hex.EncodeToString(nonce[:]), ServerID: p.ServerID, PrimaryID: id, SystemID: p.SystemID, Leader: "A", Target: target}
	case "active":
		if target == h.Leader {
			return s.VerifySwitch(ctx, id)
		}
		if target != "A" {
			return zero, store.ErrHAConflict
		}
		h.Target = "A"
	case "switching":
		if target != h.Target && target != h.Leader {
			return zero, store.ErrHAConflict
		}
	default:
		return zero, store.ErrHAConflict
	}
	h.State, h.UpdatedAt = "switching", time.Now().UTC()
	g, err := s.switchGroup(ctx, p, h)
	if err != nil {
		return zero, err
	}
	// Don't pin a fresh operation on an old Agent. Inspect is read-only and
	// does not consume an epoch. Recheck live ownership after obtaining the CAS.
	if before.State != "switching" {
		if err = g.check(ctx, "inspect", h.Leader); err != nil {
			if errors.Is(err, nodes.ErrHASwitchUnsupported) {
				return zero, nodes.ErrHASwitchUnsupported
			}
			return zero, ErrSwitchChanged
		}
	}
	h.UpdatedAt = time.Now().UTC()
	if before.ID == "" {
		h.CreatedAt = h.UpdatedAt
	}
	for i := range g.requests {
		g.requests[i].Epoch = h.UpdatedAt.UnixNano()
	}
	if err = s.Store.ClaimHASwitch(ctx, before, h, [2]string{g.requests[1].StandbyID, g.requests[2].StandbyID}); err != nil {
		return zero, err
	}
	done := false
	defer func() {
		if !done {
			release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = s.Store.FinishHASwitch(release, h, h)
		}
	}()
	if err = g.reconcile(ctx, h, target); err != nil {
		return zero, ErrSwitchPending
	}
	next := h
	next.Leader, next.Target, next.State, next.UpdatedAt = target, target, "active", time.Now().UTC()
	if target == "A" {
		next.State = "closed"
	}
	if err = s.Store.FinishHASwitch(ctx, h, next); err != nil {
		return zero, ErrSwitchPending
	}
	done = true
	return next, nil
}

func (g *switchGroup) reconcile(ctx context.Context, h contracts.HASwitch, target string) error {
	// A retry may follow a successful handoff with a lost reply. Never issue
	// a reverse handoff implicitly: cancellation requires the old leader.
	if err := g.check(ctx, "inspect", h.Leader); err != nil {
		if target == h.Leader || g.check(ctx, "inspect", target) != nil {
			return ErrSwitchPending
		}
	} else if target != h.Leader {
		if err := g.call(ctx, target, "enable", h.Leader, target); err != nil {
			return err
		}
		if g.requests[0].DCS.Workspace.Replication == "strict_sync" {
			for _, seat := range []string{"B", "C"} {
				if seat != target && seat != h.Leader {
					if err := g.call(ctx, seat, "exclude", h.Leader, target); err != nil {
						return err
					}
				}
			}
		}
		// An RPC timeout is ambiguous. Accept only the independently observed
		// live roles, even when the old leader acknowledged the REST request.
		_ = g.call(ctx, h.Leader, "switch", h.Leader, target)
		wait, cancel := context.WithTimeout(ctx, 65*time.Second)
		defer cancel()
		for g.check(wait, "inspect", target) != nil {
			select {
			case <-wait.Done():
				return ErrSwitchPending
			case <-time.After(time.Second):
			}
		}
	}
	for _, seat := range []string{"A", "B", "C"} {
		if seat != target {
			if err := g.call(ctx, seat, "disable", target, target); err != nil {
				return err
			}
		}
	}
	if err := g.call(ctx, target, "enable", target, target); err != nil {
		return err
	}
	return g.check(ctx, "ready", target)
}

// Writer is an instantaneous observation on the internal network. Never
// return a cached endpoint while a handoff or tag cleanup remains pending.
type Writer struct {
	PrimaryID string `json:"primaryId"`
	ServerID  string `json:"serverId"`
	SystemID  string `json:"systemId"`
	Seat      string `json:"seat"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
}

func (s Reservations) Writer(ctx context.Context, id string) (Writer, error) {
	var zero Writer
	h, err := s.currentSwitch(ctx, id)
	if err != nil {
		return zero, err
	}
	w := Writer{PrimaryID: id, Port: 5432}
	switch h.State {
	case "":
		p, err := s.VerifyPrimary(ctx, id)
		if errors.Is(err, ErrPrimaryChanged) {
			return zero, ErrSwitchChanged
		}
		if err != nil {
			return zero, err
		}
		w.ServerID, w.SystemID, w.Seat = p.ServerID, p.SystemID, "A"
	case "active":
		got, err := s.VerifySwitch(ctx, id)
		if err != nil {
			return zero, err
		}
		if got != h {
			return zero, ErrSwitchChanged
		}
		w.ServerID, w.SystemID, w.Seat = h.ServerID, h.SystemID, h.Leader
	default:
		return zero, store.ErrHAConflict
	}
	if current, err := s.currentSwitch(ctx, id); err != nil || current != h {
		return zero, ErrSwitchChanged
	}
	w.Host = "pg-" + strings.ToLower(w.Seat)
	return w, nil
}

// ReconcileSwitches recovers lost completion replies without reissuing
// promotion, tag changes, cancellation or even a new epoch.
func (s Reservations) ReconcileSwitches(ctx context.Context) error {
	rows, err := s.Store.PendingHASwitches(ctx)
	if err != nil {
		return err
	}
	var pending error
	for _, h := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if h.State != "switching" {
			continue
		}
		if err := s.confirmSwitch(ctx, h); err != nil {
			pending = ErrSwitchPending
		}
	}
	return pending
}

func (s Reservations) confirmSwitch(ctx context.Context, h contracts.HASwitch) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	p, err := s.Store.HAPrimary(ctx, h.PrimaryID)
	if err != nil {
		return err
	}
	g, err := s.switchGroup(ctx, p, h)
	if err != nil {
		return err
	}
	if err := g.check(ctx, "confirmed", h.Target); err != nil {
		return err
	}
	return s.Store.ConfirmHASwitch(ctx, h, [2]string{g.requests[1].StandbyID, g.requests[2].StandbyID})
}
