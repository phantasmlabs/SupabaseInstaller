package hatruststore

import (
	"context"
	"errors"
	"testing"
)

func TestPostgresRotationRecovery(t *testing.T) {
	for _, goal := range []int{0, 9} {
		for start := 0; start <= 9; start++ {
			distance := max(start, goal) - min(start, goal)
			for fail := 0; fail <= distance; fail++ {
				phases := [3]ReloadPhase{pgPhase(start, 0), pgPhase(start, 1), pgPhase(start, 2)}
				calls := 0
				move := func(ctx context.Context, i int, from, to ReloadPhase) error {
					calls++
					if phases[i] != from || ctx.Err() != nil {
						t.Fatal("invalid precondition")
					}
					if fail == calls {
						return errUnavailable
					}
					phases[i] = to
					for _, a := range phases {
						for _, b := range phases {
							if a == CurrentOnly && (b == NextOnly || b == NextOverlap) || a == NextOnly && b == CurrentOverlap {
								t.Fatalf("incompatible: %v", phases)
							}
						}
					}
					return nil
				}
				verify := func(ctx context.Context, n int) bool {
					return phases == [3]ReloadPhase{pgPhase(n, 0), pgPhase(n, 1), pgPhase(n, 2)}
				}
				r, err := walkPostgres(t.Context(), start, goal, move, verify)
				if fail == 0 {
					if err != nil || calls != distance || r.Verified != goal || r.Restored || !verify(t.Context(), goal) {
						t.Fatalf("goal %d: %+v %v", goal, r, err)
					}
				} else if !errors.Is(err, errUnavailable) || !r.Restored || r.Verified != start || !verify(t.Context(), start) || calls != fail*2-1 {
					t.Fatalf("start %d fail %d: %+v %v", start, fail, r, err)
				}
			}
		}
	}
}

func TestPostgresRotationStopsOnUncertainty(t *testing.T) {
	for _, mode := range []string{"unknown", "drift", "cancel", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			r, err := walkPostgres(ctx, 1, 9, func(c context.Context, i int, from, to ReloadPhase) error {
				calls++
				if c.Err() != nil {
					t.Fatal("compensation reused canceled context")
				}
				if calls == 2 {
					if mode == "unknown" {
						return ErrPostgresUnconfirmed
					}
					if mode == "cancel" {
						cancel()
					}
					if mode == "rollback" {
						return errUnavailable
					}
				}
				if mode == "rollback" && calls == 3 {
					return errUnavailable
				}
				return nil
			}, func(c context.Context, n int) bool { return c.Err() == nil && (mode != "drift" || n != 3) })
			if mode == "cancel" {
				if !r.Restored || r.Verified != 1 || err == nil || calls != 4 {
					t.Fatalf("cancellation: %+v %v %d", r, err, calls)
				}
			} else if !errors.Is(err, ErrPostgresUnconfirmed) || r.Restored || calls != map[string]int{"unknown": 2, "drift": 2, "rollback": 3}[mode] {
				t.Fatalf("unsafe continuation %+v %v %d", r, err, calls)
			}
		})
	}
}
