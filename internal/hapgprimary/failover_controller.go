package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

// LocalFailover watches one previously authenticated term in a co-located
// lab. Replicas must be pinned while that writer is still healthy. Only a
// trusted local operator can wire the ownership lock, witness and driver.
// Only the explicitly authorized RunPatroni driver can change lab tags.
type LocalFailover struct {
	patroni         *LocalFailover
	DCS             EtcdVacancyObserver
	Replicas        [2]ReplicaPin
	Witness         ed25519.PublicKey
	Fence           IsolationProbe
	WithOwnership   WriterPinCheck
	ClaimAndPromote func(context.Context, PromotionClaim) error
	Alert           func(error)
}

var errReservationNotSent = errors.New("vacancy changed before reservation")

var ErrReconcilePromotion = errors.New("promotion attempt requires independent reconciliation")

// The marker is shared by all contenders for this exact previous term. It
// has no lease: losing an agent, its reply or its local state must not
// permit another promotion. Never modify Patroni's own keys. If the header
// isn't exactly one revision past the last observation, leave the marker
// in place and require reconciliation, including after a leader ABA.
func (o EtcdVacancyObserver) reserve(ctx context.Context, q PromotionClaim) (int64, error) {
	p := o.Previous
	if !o.valid() || q.Candidate.Source != p || q.DeletedAt <= p.Revision || q.ReadRevision < q.DeletedAt || q.ReadRevision == math.MaxInt64 || ctx.Err() != nil {
		return 0, ErrLeadershipUnknown
	}
	marker := []byte("/supabase-manager/failover/" + p.Scope + "/" + strconv.FormatInt(p.Revision, 10))
	prefix := "/service/" + p.Scope + "/"
	cmp := []map[string]any{}
	for _, k := range [][]byte{marker, []byte(prefix + "leader"), []byte(prefix + "maintenance"), []byte(prefix + "failover")} {
		cmp = append(cmp, map[string]any{"key": k, "target": "VERSION", "result": "EQUAL", "version": "0"})
	}
	cmp = append(cmp, map[string]any{"key": []byte(prefix + "initialize"), "target": "VALUE", "result": "EQUAL", "value": []byte(p.SystemID)})
	value := []byte(q.Candidate.Seat + ":" + strconv.FormatInt(q.DeletedAt, 10))
	txn := map[string]any{"compare": cmp, "success": []any{map[string]any{"request_put": map[string]any{"key": marker, "value": value}}}}
	tr := o.transport()
	defer tr.CloseIdleConnections()
	// Select a responsive peer before the single irreversible request.
	v, peer, err := o.rangeAt(ctx, tr, []dcsOp{{dcsRange{Key: []byte(prefix + "leader")}}})
	if err != nil || v.Header.Revision != q.ReadRevision || len(v.Responses) != 1 || v.Responses[0].Range == nil || v.Responses[0].Range.More || v.Responses[0].Range.Count != 0 || len(v.Responses[0].Range.KVs) != 0 {
		return 0, errReservationNotSent
	}
	o.Member = peer
	reply, err := o.transaction(ctx, tr, txn)
	if err != nil || reply.Header.Revision != q.ReadRevision+1 || len(reply.Responses) != 1 || reply.Responses[0].Put == nil || ctx.Err() != nil {
		return 0, ErrReconcilePromotion
	}
	return reply.Header.Revision, nil
}

// A missing key only triggers a full election check. It never proves that
// the former writer is fenced. Any different live term ends this watch.
func (o EtcdVacancyObserver) vacant(ctx context.Context) (bool, error) {
	tr := o.transport()
	defer tr.CloseIdleConnections()
	p := o.Previous
	_, rows, err := o.read(ctx, tr, []dcsOp{{dcsRange{Key: []byte("/service/" + p.Scope + "/leader")}}})
	if err != nil {
		return false, err
	}
	if rows[0].Count == 0 {
		return true, nil
	}
	kv := rows[0].KVs[0]
	if kv.Created != p.Revision || kv.Lease != p.Lease || string(kv.Value) != "pg-"+strings.ToLower(p.Seat) {
		return false, ErrReconcilePromotion
	}
	return false, nil
}

func (c LocalFailover) Run(ctx context.Context) (HandoffEvidence, error) {
	a, b := c.Replicas[0], c.Replicas[1]
	dcs, err := c.DCS.WithReplicas(a, b)
	if err != nil || !dcs.valid() || c.Alert == nil || c.ClaimAndPromote == nil || c.WithOwnership == nil || c.Fence == nil || len(c.Witness) != ed25519.PublicKeySize {
		return HandoffEvidence{}, ErrLeadershipUnknown
	}
	return c.runBound(ctx, dcs)
}

func (c LocalFailover) runBound(ctx context.Context, dcs EtcdVacancyObserver) (HandoffEvidence, error) {
	policy := FailoverPolicy{Previous: dcs.Previous, Replication: c.Replicas[0].request.DCS.Workspace.Replication, Witness: append(ed25519.PublicKey(nil), c.Witness...), Fence: c.Fence, Observe: dcs.Observe}
	observe := func(ctx context.Context, seat string) (LeaderObservation, error) {
		for _, pin := range c.Replicas {
			if pin.request.DCS.Workspace.Seat != seat {
				continue
			}
			q := pin.request
			q.Action, q.Leader, q.Target = "ready", seat, seat
			return pin.runner.observeLeader(ctx, q, func(ctx context.Context, in []byte, args ...string) ([]byte, error) {
				if len(args) >= 3 && args[0] == "container" && args[1] == "exec" && args[2] != pin.container {
					return nil, ErrLeadershipUnknown
				}
				return docker(ctx, in, args...)
			})
		}
		return LeaderObservation{}, ErrCandidate
	}
	return c.watch(ctx, policy, dcs.vacant, dcs.reserve, observe, time.Second)
}

func (c LocalFailover) watch(ctx context.Context, p FailoverPolicy, vacant func(context.Context) (bool, error), reserve func(context.Context, PromotionClaim) (int64, error), observe func(context.Context, string) (LeaderObservation, error), interval time.Duration) (HandoffEvidence, error) {
	for {
		if ctx.Err() != nil {
			return HandoffEvidence{}, ctx.Err()
		}
		sample, cancel := context.WithTimeout(ctx, leaderLifetime)
		empty, err := vacant(sample)
		cancel()
		if err == nil && empty {
			var proof HandoffEvidence
			var attempted bool
			var revision int64
			reason := "ownership"
			executor := PromotionExecutor{ClaimAndPromote: func(ctx context.Context, q PromotionClaim) error {
				if attempted {
					return ErrReconcilePromotion
				}
				attempted = true
				reason = "reservation_uncertain"
				rev, e := reserve(ctx, q)
				// Retry only a failed read before any mutation was submitted.
				if e == errReservationNotSent && rev == 0 {
					attempted = false
					reason = "reservation_changed"
					return e
				}
				if e != nil || ctx.Err() != nil || rev <= q.ReadRevision {
					return ErrReconcilePromotion
				}
				revision, q.ReadRevision = rev, rev
				reason = "promotion_uncertain"
				if e = c.ClaimAndPromote(ctx, q); e != nil {
					return e
				}
				reason = "leader_unverified"
				return nil
			}, ObservePromoted: observe}
			err = c.WithOwnership(ctx, func() error {
				reason = ""
				var e error
				proof, e = p.ExecutePromotion(ctx, executor)
				if e == nil && proof.Current.Revision > revision && proof.OldWriterIsolated {
					reason = "ownership"
				} else if errors.Is(e, ErrOldWriter) {
					reason = "isolation_unverified"
				}
				return e
			})
			if attempted {
				if err == nil && ctx.Err() == nil && proof.Current.Revision > revision && proof.OldWriterIsolated {
					return proof, nil
				}
				// Shutdown cannot cancel an already dispatched reservation or
				// promotion. Report the ambiguity even when ctx is now done.
				err = failoverFailure{reason, ErrReconcilePromotion}
				c.Alert(err)
				return HandoffEvidence{}, err
			} else if reason == "reservation_changed" || reason == "ownership" {
				if errors.Is(err, ErrReconcilePromotion) {
					err = failoverFailure{reason, ErrReconcilePromotion}
				} else {
					err = failoverFailure{reason, ErrLeadershipUnknown}
				}
			} else if err == nil {
				err = ErrLeadershipUnknown
			}
		}
		if ctx.Err() != nil {
			return HandoffEvidence{}, ctx.Err()
		}
		if err != nil {
			c.Alert(err)
			if errors.Is(err, ErrReconcilePromotion) {
				return HandoffEvidence{}, err
			}
		}
		select {
		case <-ctx.Done():
			return HandoffEvidence{}, ctx.Err()
		case <-time.After(interval):
		}
	}
}
