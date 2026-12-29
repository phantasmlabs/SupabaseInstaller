package hapreflight

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

type DCSStore interface {
	BeginHADCS(context.Context, contracts.HADCS) error
	UpdateHADCS(context.Context, contracts.HADCS, contracts.HADCS) error
	HADCS(context.Context, string) (contracts.HADCS, error)
	HADCSs(context.Context) ([]contracts.HADCS, error)
}

var (
	ErrDCSFailed  = errors.New("etcd startup failed")
	ErrDCSChanged = errors.New("etcd quorum unavailable")
	ErrDCSCleanup = errors.New("etcd shutdown pending")
)

const dcsTimeout = 90 * time.Second

type dcsInputs struct {
	server     contracts.HAServer
	allocation contracts.HAAllocation
	workspace  contracts.HAWorkspace
	trust      contracts.HATrust
}

func (s Reservations) dcsInputs(ctx context.Context, d contracts.HADCS) (dcsInputs, error) {
	var x dcsInputs
	var err error
	if x.server, err = s.Store.HAServer(ctx, d.ServerID); err != nil {
		return x, err
	}
	if x.allocation, err = s.Store.HAAllocation(ctx, d.ServerID); err != nil {
		return x, err
	}
	if x.workspace, err = s.Store.HAWorkspace(ctx, d.WorkspaceID); err != nil {
		return x, err
	}
	if x.trust, err = s.Store.HATrust(ctx, d.TrustID); err != nil {
		return x, err
	}
	if x.server.ManifestSHA256 != d.ManifestSHA256 || x.workspace.ServerID != d.ServerID || x.trust.ServerID != d.ServerID || x.workspace.ManifestSHA256 != d.ManifestSHA256 || x.trust.ManifestSHA256 != d.ManifestSHA256 {
		return x, store.ErrHAConflict
	}
	return x, nil
}

// Launch together: no member can elect a leader on its own. On shutdown
// include unacknowledged starts and only skip confirmed stops.
func (s Reservations) dcsRound(ctx context.Context, x dcsInputs, d contracts.HADCS, action string) (contracts.HADCS, error) {
	var wg sync.WaitGroup
	var errs [3]error
	for i, m := range d.Members {
		if action == "stop" && m.State == "stopped" {
			continue
		}
		wg.Go(func() {
			req := contracts.HADCSRequest{ID: d.ID, Action: action, Workspace: workspaceRequest(x.server, x.allocation, x.workspace, i, "check"), Trust: trustRequest(x.trust, x.server, i, "check")}
			errs[i] = s.Agent.ApplyHADCS(ctx, req)
		})
	}
	wg.Wait()
	var result error
	for i, err := range errs {
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		switch action {
		case "start":
			d.Members[i].State = "started"
		case "stop":
			d.Members[i].State = "stopped"
		}
	}
	return d, result
}

func (s Reservations) StartDCS(ctx context.Context, id string) (contracts.HADCS, bool, error) {
	var zero contracts.HADCS
	rows, err := s.Store.HADCSs(ctx)
	if err != nil {
		return zero, false, err
	}
	for _, d := range rows {
		if d.ServerID == id {
			if d.State != "running" {
				return zero, false, store.ErrHAConflict
			}
			checked, err := s.VerifyDCS(ctx, d.ID)
			return checked, false, err
		}
	}
	server, a, report, err := s.observeServer(ctx, id)
	if err != nil {
		return zero, false, err
	}
	x := dcsInputs{server: server, allocation: a}
	work, err := s.Store.HAWorkspaces(ctx)
	if err != nil {
		return zero, false, err
	}
	for _, w := range work {
		if w.ServerID == id && w.State == "ready" {
			x.workspace = w
		}
	}
	certs, err := s.Store.HATrusts(ctx)
	if err != nil {
		return zero, false, err
	}
	for _, t := range certs {
		if t.ServerID == id && t.State == "installed" {
			x.trust = t
		}
	}
	now := time.Now().UTC()
	if x.workspace.ID == "" || !x.trust.ExpiresAt.After(now.Add(10*time.Minute)) {
		return zero, false, store.ErrHAConflict
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	d := contracts.HADCS{ID: hex.EncodeToString(nonce[:]), ServerID: id, WorkspaceID: x.workspace.ID, TrustID: x.trust.ID, ManifestSHA256: server.ManifestSHA256, State: "starting", CreatedAt: now, UpdatedAt: now}
	for i, m := range server.Members {
		d.Members[i] = contracts.HADCSMember{Seat: m.Seat, NodeID: m.NodeID, State: "pending"}
	}
	ctx, cancel := context.WithTimeout(ctx, dcsTimeout)
	defer cancel()
	if _, err = s.dcsRound(ctx, x, d, "probe"); err != nil {
		if errors.Is(err, nodes.ErrHADCSUnsupported) {
			return zero, false, nodes.ErrHADCSUnsupported
		}
		return zero, false, ErrDCSFailed
	}
	if err = s.Store.CheckHAServer(ctx, server, report); err != nil {
		return zero, false, err
	}
	if err = s.Store.BeginHADCS(ctx, d); err != nil {
		return zero, false, err
	}
	next, startErr := s.dcsRound(ctx, x, d, "start")
	next.UpdatedAt = time.Now().UTC()
	if err = s.Store.UpdateHADCS(ctx, d, next); err == nil {
		d = next
		if startErr == nil {
			// Election and peer handshakes may still be in progress.
			ready, done := context.WithTimeout(ctx, 25*time.Second)
			defer done()
			for ready.Err() == nil {
				if _, err = s.dcsRound(ready, x, d, "check"); err == nil {
					next.State = "running"
					next.UpdatedAt = time.Now().UTC()
					if s.Store.UpdateHADCS(ctx, d, next) == nil {
						return next, true, nil
					}
					break
				}
				select {
				case <-ready.Done():
				case <-time.After(time.Second):
				}
			}
		}
	}
	// CAS against the last starting snapshot. Never tear down a concurrently
	// committed running operation on the basis of a timeout.
	if s.stopDCS(context.WithoutCancel(ctx), d) != nil {
		return zero, false, ErrDCSCleanup
	}
	return zero, false, ErrDCSFailed
}

func (s Reservations) VerifyDCS(ctx context.Context, id string) (contracts.HADCS, error) {
	var zero contracts.HADCS
	d, err := s.Store.HADCS(ctx, id)
	if err != nil {
		return zero, err
	}
	if d.State != "running" {
		return zero, store.ErrHAConflict
	}
	x, err := s.dcsInputs(ctx, d)
	if err != nil {
		return zero, err
	}
	if _, err = s.dcsRound(ctx, x, d, "check"); err != nil {
		return zero, ErrDCSChanged
	}
	if current, err := s.Store.HADCS(ctx, id); err != nil || current != d {
		return zero, ErrDCSChanged
	}
	return d, nil
}
func (s Reservations) StopDCS(ctx context.Context, id string) error {
	d, err := s.Store.HADCS(ctx, id)
	if err != nil {
		return err
	}
	return s.stopDCS(ctx, d)
}
func (s Reservations) stopDCS(ctx context.Context, d contracts.HADCS) error {
	if d.State == "stopped" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 26*time.Second)
	defer cancel()
	if d.State != "stopping" {
		next := d
		next.State = "stopping"
		next.UpdatedAt = time.Now().UTC()
		if err := s.Store.UpdateHADCS(ctx, d, next); err != nil {
			// An active Patroni journal pins this quorum before any stop RPC.
			if d.State == "running" && errors.Is(err, store.ErrHAConflict) {
				return store.ErrHAConflict
			}
			return ErrDCSCleanup
		}
		d = next
	}
	x, err := s.dcsInputs(ctx, d)
	if err != nil {
		return ErrDCSCleanup
	}
	next, err := s.dcsRound(ctx, x, d, "stop")
	if err == nil {
		next.State = "stopped"
	}
	if next != d {
		next.UpdatedAt = time.Now().UTC()
		if s.Store.UpdateHADCS(ctx, d, next) != nil {
			return ErrDCSCleanup
		}
	}
	if err != nil {
		return ErrDCSCleanup
	}
	return nil
}
func (s Reservations) ReconcileDCS(ctx context.Context, now time.Time) error {
	rows, err := s.Store.HADCSs(ctx)
	if err != nil {
		return err
	}
	for _, d := range rows {
		if d.State == "stopping" || d.State == "starting" && !now.Before(d.CreatedAt.Add(dcsTimeout)) {
			if s.stopDCS(ctx, d) != nil {
				err = ErrDCSCleanup
			}
		}
	}
	return err
}
