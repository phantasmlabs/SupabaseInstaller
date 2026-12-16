package hapgprimary

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLocalFailoverWatch(t *testing.T) {
	for _, mode := range []string{"success", "occupied", "changed term", "lost reservation", "lost promotion", "stale promoted term", "maintenance", "no fence", "unknown observation", "ownership lost"} {
		t.Run(mode, func(t *testing.T) {
			f := election(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			polls, reservations, calls, alerts := 0, 0, 0, 0
			locked := false
			c := LocalFailover{
				WithOwnership: func(ctx context.Context, fn func() error) error {
					if mode == "maintenance" {
						return ErrLeadershipUnknown
					}
					locked = true
					defer func() { locked = false }()
					err := fn()
					if mode == "ownership lost" {
						return ErrCandidate
					}
					return err
				},
				Alert: func(err error) {
					if locked || err == nil {
						t.Fatal("invalid alert")
					}
					alerts++
					want := map[string]string{
						"maintenance": "ownership", "ownership lost": "ownership", "changed term": "reconcile_required",
						"lost reservation": "reservation_uncertain", "lost promotion": "promotion_uncertain",
						"no fence": "isolation_unverified", "unknown observation": "dcs_unverified", "stale promoted term": "leader_unverified",
					}
					if got := FailoverReason(err); got != want[mode] {
						t.Fatalf("alert %q, want %q", got, want[mode])
					}
					if mode == "maintenance" || mode == "no fence" || mode == "unknown observation" {
						cancel()
					}
				},
				ClaimAndPromote: func(ctx context.Context, q PromotionClaim) error {
					if !locked || reservations != 1 || q.ReadRevision != 110 || q.Candidate.Seat != "B" {
						t.Fatal("unguarded promotion")
					}
					calls++
					if mode == "lost promotion" {
						return ErrLeadershipUnknown
					}
					return nil
				},
			}
			if mode == "no fence" {
				f.policy.Fence = nil
			}
			vacancy := func(context.Context) (bool, error) {
				polls++
				if polls > 2 {
					t.Fatal("unexpected retry")
				}
				if mode == "occupied" {
					cancel()
					return false, nil
				}
				if mode == "changed term" {
					return false, ErrReconcilePromotion
				}
				if mode == "unknown observation" {
					return false, ErrLeadershipUnknown
				}
				return polls > 1, nil
			}
			reserve := func(_ context.Context, q PromotionClaim) (int64, error) {
				if !locked || len(f.signed) != 1 || q.ReadRevision != 109 || q.DeletedAt != 105 {
					t.Fatal("invalid reservation")
				}
				reservations++
				if mode == "lost reservation" {
					return 0, ErrLeadershipUnknown
				}
				return q.ReadRevision + 1, nil
			}
			observe := func(_ context.Context, seat string) (LeaderObservation, error) {
				if !locked || calls != 1 || seat != "B" {
					t.Fatal("invalid confirmation")
				}
				o := f.leader()
				if mode != "stale promoted term" {
					o.term.Revision++
				}
				return o, nil
			}
			proof, err := c.watch(ctx, f.policy, vacancy, reserve, observe, time.Millisecond)
			if mode == "success" {
				if err != nil || alerts != 0 || calls != 1 || reservations != 1 || proof.Current.Seat != "B" || len(f.signed) != 2 {
					t.Fatal(err, proof)
				}
				return
			}
			if err == nil || proof != (HandoffEvidence{}) || calls > 1 || reservations > 1 {
				t.Fatal("unsafe outcome", err, proof)
			}
			if mode == "occupied" {
				if alerts != 0 || reservations != 0 {
					t.Fatal("healthy term disturbed")
				}
				return
			}
			if alerts != 1 {
				t.Fatal("missing alert", alerts)
			}
			switch mode {
			case "no fence", "unknown observation", "maintenance", "changed term":
				if reservations != 0 || calls != 0 {
					t.Fatal("unsafe attempt")
				}
			case "lost reservation":
				if calls != 0 || reservations != 1 || !errors.Is(err, ErrReconcilePromotion) {
					t.Fatal("retried reservation")
				}
			default:
				if calls != 1 || reservations != 1 || !errors.Is(err, ErrReconcilePromotion) {
					t.Fatal("retried promotion")
				}
			}
		})
	}
}

func TestFailoverCannotRunUnconfigured(t *testing.T) {
	if _, err := (LocalFailover{}).Run(t.Context()); err == nil {
		t.Fatal("accepted unconfigured controller")
	}
}

func TestRetryOnlyBeforeReservationDispatch(t *testing.T) {
	f := election(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	reads, promotions, alerts := 0, 0, 0
	c := LocalFailover{
		WithOwnership:   func(ctx context.Context, fn func() error) error { return fn() },
		ClaimAndPromote: func(context.Context, PromotionClaim) error { promotions++; return nil },
		Alert: func(err error) {
			if FailoverReason(err) != "reservation_changed" {
				t.Fatal(err)
			}
			alerts++
		},
	}
	h, err := c.watch(ctx, f.policy, func(context.Context) (bool, error) { return true, nil }, func(_ context.Context, q PromotionClaim) (int64, error) {
		reads++
		if reads == 1 {
			return 0, errReservationNotSent
		}
		return q.ReadRevision + 1, nil
	}, func(context.Context, string) (LeaderObservation, error) {
		o := f.leader()
		o.term.Revision++
		return o, nil
	}, time.Millisecond)
	if err != nil || reads != 2 || promotions != 1 || alerts != 1 || len(f.signed) != 3 || h.Current.Seat != "B" {
		t.Fatal(err, reads, promotions, alerts, h)
	}
}

func TestCancellationAfterReservationDispatch(t *testing.T) {
	for _, stage := range []string{"reservation_uncertain", "promotion_uncertain", "leader_unverified"} {
		t.Run(stage, func(t *testing.T) {
			f := election(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			alerts, attempts, promotions := 0, 0, 0
			c := LocalFailover{
				WithOwnership: func(ctx context.Context, fn func() error) error { return fn() },
				Alert: func(e error) {
					alerts++
					if !errors.Is(e, ErrReconcilePromotion) || FailoverReason(e) != stage {
						t.Fatal(e)
					}
				},
				ClaimAndPromote: func(context.Context, PromotionClaim) error {
					promotions++
					if stage == "promotion_uncertain" {
						cancel()
						return context.Canceled
					}
					return nil
				},
			}
			h, e := c.watch(ctx, f.policy, func(context.Context) (bool, error) { return true, nil }, func(_ context.Context, q PromotionClaim) (int64, error) {
				attempts++
				if stage == "reservation_uncertain" {
					cancel()
					return 0, context.Canceled
				}
				return q.ReadRevision + 1, nil
			}, func(context.Context, string) (LeaderObservation, error) {
				cancel()
				return LeaderObservation{}, context.Canceled
			}, time.Millisecond)
			wantPromotions := 1
			if stage == "reservation_uncertain" {
				wantPromotions = 0
			}
			if !errors.Is(e, ErrReconcilePromotion) || FailoverReason(e) != stage || h != (HandoffEvidence{}) || attempts != 1 || alerts != 1 || promotions != wantPromotions {
				t.Fatal(h, e, attempts, alerts, promotions)
			}
		})
	}
}
