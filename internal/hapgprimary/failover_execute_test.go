package hapgprimary

import (
	"context"
	"errors"
	"testing"
)

func TestFailoverExecution(t *testing.T) {
	for _, mode := range []string{"success", "missing fence", "lost claim", "lost observation", "stale term", "changed fence", "missing observer", "missing executor"} {
		t.Run(mode, func(t *testing.T) {
			f := election(t)
			if mode == "missing fence" {
				f.policy.Fence = nil
			}
			calls := 0
			x := PromotionExecutor{
				ClaimAndPromote: func(ctx context.Context, q PromotionClaim) error {
					calls++
					if q.Candidate != f.after.Replicas[0] || q.DeletedAt != 105 || q.ReadRevision != 109 || len(f.signed) != 1 {
						t.Fatal(q)
					}
					if mode == "lost claim" {
						return errors.New("unknown")
					}
					return nil
				},
				ObservePromoted: func(ctx context.Context, seat string) (LeaderObservation, error) {
					if calls != 1 || seat != "B" || mode == "lost claim" {
						t.Fatal("wrong attempt")
					}
					if mode == "lost observation" {
						return LeaderObservation{}, ErrLeadershipUnknown
					}
					if mode == "changed fence" {
						f.flush++
					}
					o := f.leader()
					if mode == "stale term" {
						o.term.Revision = 108
					}
					return o, nil
				}}
			if mode == "missing observer" {
				x.ObservePromoted = nil
			}
			if mode == "missing executor" {
				x.ClaimAndPromote = nil
			}
			proof, err := f.policy.ExecutePromotion(t.Context(), x)
			if mode == "success" {
				if err != nil || !proof.OldWriterIsolated || len(f.signed) != 2 {
					t.Fatal(err, proof)
				}
			} else if err == nil || proof != (HandoffEvidence{}) {
				t.Fatal("unexpected evidence")
			}
			expected := 1
			if mode == "missing fence" || mode == "missing observer" || mode == "missing executor" {
				expected = 0
			}
			if calls != expected {
				t.Fatal("attempts", calls)
			}
		})
	}
}

func TestFailoverEtcdHistory(t *testing.T) {
	for _, mode := range []string{"ok", "compacted", "lease change", "identity", "new writes", "maintenance", "paused", "missing start", "too old", "reappeared", "scheduled", "extra batch"} {
		t.Run(mode, func(t *testing.T) {
			f := election(t)
			p := f.policy.Previous
			o := EtcdVacancyObserver{Previous: p, Sample: func(context.Context) ([2]ReplicaProgress, error) { return f.before.Replicas, nil }}
			scans := 0
			read := func(ops []dcsOp) (int64, []dcsRead, error) {
				end := int64(108)
				if mode == "too old" {
					end = 5000
				}
				if mode == "extra batch" {
					end = 303
				}
				rows := make([]dcsRead, len(ops))
				put := func(i int, value string) {
					rows[i] = dcsRead{Count: 1, KVs: []dcsKV{{Value: []byte(value), Created: 100, Lease: 18}}}
				}
				if ops[0].Range.Revision == 0 {
					scans++
					put(1, "123")
					put(2, "{}")
					switch mode {
					case "identity":
						put(1, "456")
					case "paused":
						put(2, `{"pause":true}`)
					case "maintenance":
						put(4, "on")
					case "scheduled":
						put(3, "switch")
					case "new writes":
						if scans > 1 {
							end++
						}
					}
				} else {
					if mode == "compacted" {
						return 0, nil, ErrLeadershipUnknown
					}
					for i, op := range ops {
						rev := op.Range.Revision
						if rev < 105 && !(rev == 100 && mode == "missing start") || rev == 106 && mode == "reappeared" {
							put(i, "pg-a")
						}
						if rev == 103 && mode == "lease change" {
							rows[i].KVs[0].Lease++
						}
					}
				}
				return end, rows, nil
			}
			v, err := o.observe(t.Context(), read)
			if mode == "ok" || mode == "extra batch" {
				if err != nil || !v.ElectionAllowed || v.DeletedAt != 105 || v.Previous != p {
					t.Fatal(v, err)
				}
			} else if err == nil || v.ElectionAllowed {
				t.Fatal("unexpected vacancy", v)
			}
		})
	}
}

func TestLongLivedLeaderVacancy(t *testing.T) {
	for _, mode := range []string{"unchanged", "rewritten", "intervening", "compacted"} {
		t.Run(mode, func(t *testing.T) {
			f := election(t)
			p := f.policy.Previous
			o := EtcdVacancyObserver{Previous: p, Sample: func(context.Context) ([2]ReplicaProgress, error) { return f.before.Replicas, nil }}
			read := func(ops []dcsOp) (int64, []dcsRead, error) {
				rows := make([]dcsRead, len(ops))
				put := func(i int, value string, modified int64) {
					rows[i] = dcsRead{Count: 1, KVs: []dcsKV{{Value: []byte(value), Created: p.Revision, Modified: modified, Lease: p.Lease}}}
				}
				if ops[0].Range.Revision == 0 {
					put(1, p.SystemID, 100)
					put(2, "{}", 100)
				} else {
					for i, op := range ops {
						at := op.Range.Revision
						if at < 9990 || mode == "compacted" {
							return 0, nil, ErrLeadershipUnknown
						}
						if at <= 9995 {
							put(i, "pg-a", 100)
							if mode == "rewritten" {
								put(i, "pg-a", 9991)
							}
						}
						if mode == "intervening" && at == 9997 {
							put(i, "pg-c", 9997)
						}
					}
				}
				return 10000, rows, nil
			}
			v, err := o.observe(t.Context(), read)
			if mode == "unchanged" {
				if err != nil || v.DeletedAt != 9996 {
					t.Fatal(v, err)
				}
			} else if err == nil {
				t.Fatal("invalid vacancy accepted")
			}
		})
	}
}
