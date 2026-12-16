package hapreflight

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hatruststore"
	"supabase-manager/internal/nodeapi"
)

type postgresProgress interface {
	PostgresCheckpoint(context.Context, string) (store.PostgresCheckpoint, error)
	ClaimPostgresReload(context.Context, contracts.HATrustRotation, store.PostgresCheckpoint, int) (store.PostgresCheckpoint, error)
	FinishPostgresReload(context.Context, string, store.PostgresCheckpoint, bool) error
}

type postgresReloader interface {
	ReloadPostgresSeat(context.Context, nodeapi.PostgresReloadRequest) error
}

// PostgresReloadPlan is safe to show to the local operators. The hashes bind
// each seat's reload.json to its exact canonical RPC, including the two IDs,
// node generation and overlap digest. A blank hash means no RPC on that seat.
type PostgresReloadPlan struct {
	CurrentID, NextID string
	Checkpoint        store.PostgresCheckpoint
	Goal              int
	SHA256            [3]string
}

type sqlStep struct {
	request   nodeapi.PostgresReloadRequest
	position  int
	direction int
}

// PlanPostgresReload previews at most one phase. Goals 0/3/6/9 represent the
// original trust, dual roots, new leaves, and retirement of the old roots.
func (s Reservations) PlanPostgresReload(ctx context.Context, currentID, nextID string, goal int) (PostgresReloadPlan, error) {
	plan, _, _, err := s.planPostgresReload(ctx, currentID, nextID, goal, false)
	return plan, err
}

func (s Reservations) PlanJointReload(ctx context.Context, currentID, nextID string, goal int) (PostgresReloadPlan, error) {
	plan, _, _, err := s.planPostgresReload(ctx, currentID, nextID, goal, true)
	return plan, err
}

func (s Reservations) planPostgresReload(ctx context.Context, currentID, nextID string, goal int, joint bool) (PostgresReloadPlan, contracts.HATrustRotation, []sqlStep, error) {
	var empty PostgresReloadPlan
	var none contracts.HATrustRotation
	db, ok := s.Store.(postgresProgress)
	if !ok {
		return empty, none, nil, nodes.ErrHAPostgresReloadUnsupported
	}
	if goal < 0 || goal > 9 || goal%3 != 0 {
		return empty, none, nil, store.ErrHAConflict
	}
	pair, err := s.VerifyTrustRotation(ctx, currentID)
	if err != nil {
		return empty, none, nil, err
	}
	if pair.Next.ID != nextID {
		return empty, none, nil, ErrTrustChanged
	}
	cur, err := s.Store.HATrust(ctx, currentID)
	if err != nil {
		return empty, none, nil, err
	}
	server, err := s.Store.HAServer(ctx, cur.ServerID)
	if err != nil {
		return empty, none, nil, err
	}
	p, err := db.PostgresCheckpoint(ctx, nextID)
	if err != nil {
		return empty, none, nil, err
	}
	if p.Joint != joint && (p.Verified != 0 || p.Pending != 0) {
		return empty, none, nil, store.ErrHAConflict
	}
	p.Joint = joint
	direction := 1
	if goal < p.Verified {
		direction = -1
	}
	if p.Verified < 0 || p.Verified > 9 || goal-p.Verified > 3 || p.Verified-goal > 3 || p.Pending != 0 && (p.Pending != direction || goal == p.Verified) {
		return empty, none, nil, store.ErrHAConflict
	}
	plan := PostgresReloadPlan{CurrentID: currentID, NextID: nextID, Checkpoint: p, Goal: goal}
	phases := [...]hatruststore.ReloadPhase{hatruststore.CurrentOnly, hatruststore.CurrentOverlap, hatruststore.NextOverlap, hatruststore.NextOnly}
	var steps []sqlStep
	for pos := p.Verified; pos != goal; pos += direction {
		index := min(pos, pos+direction)
		i := index % 3
		from, to := phases[index/3], phases[index/3+1]
		if direction < 0 {
			from, to = to, from
		}
		q := nodeapi.PostgresReloadRequest{Joint: joint, Pair: contracts.HATrustRotationRequest{Current: trustRequest(cur, server, i, "check"), Next: trustRequest(pair.Next, server, i, "check"), Action: "check", Digest: pair.Digests[i]}, From: from, To: to}
		if !q.Pair.ValidAt(time.Now()) {
			return empty, none, nil, ErrTrustChanged
		}
		body, err := json.Marshal(q)
		if err != nil {
			return empty, none, nil, err
		}
		plan.SHA256[i] = fmt.Sprintf("%x", sha256.Sum256(body))
		steps = append(steps, sqlStep{q, pos, direction})
	}
	return plan, pair, steps, nil
}

// ApplyPostgresReload executes the reviewed prefix serially. Ambiguous
// responses stop the walk. The next preview includes the same step so that
// the Agent can confirm the destination via a fresh SQL TLS handshake.
func (s Reservations) ApplyPostgresReload(ctx context.Context, reviewed PostgresReloadPlan) error {
	agent, ok := s.Agent.(postgresReloader)
	if !ok {
		return nodes.ErrHAPostgresReloadUnsupported
	}
	plan, pair, steps, err := s.planPostgresReload(ctx, reviewed.CurrentID, reviewed.NextID, reviewed.Goal, reviewed.Checkpoint.Joint)
	if err != nil {
		return err
	}
	if plan != reviewed {
		return ErrTrustChanged
	}
	db := s.Store.(postgresProgress)
	p := plan.Checkpoint
	for _, step := range steps {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p.Verified != step.position {
			return ErrTrustChanged
		}
		claim, err := db.ClaimPostgresReload(ctx, pair, p, step.direction)
		if err != nil {
			return err
		}
		rpc, cancel := context.WithTimeout(ctx, trustTimeout)
		err = agent.ReloadPostgresSeat(rpc, step.request)
		if err == nil {
			checked, e := s.VerifyTrustRotation(rpc, pair.CurrentID)
			if e != nil || checked != pair || rpc.Err() != nil {
				err = ErrTrustChanged
			}
		}
		cancel()
		finish, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		e := db.FinishPostgresReload(finish, pair.Next.ID, claim, err == nil)
		done()
		if e != nil {
			return e
		}
		if err != nil {
			return err
		}
		p = store.PostgresCheckpoint{Joint: claim.Joint, Verified: step.position + step.direction, Revision: claim.Revision + 1}
	}
	return nil
}
