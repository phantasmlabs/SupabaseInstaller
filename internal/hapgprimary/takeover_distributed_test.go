package hapgprimary

import (
	"context"
	"strings"
	"supabase-manager/internal/contracts"
	"testing"
	"time"
)

type standbyStub struct {
	sample  func(context.Context) (ReplicaProgress, error)
	promote func(PromotionClaim) error
	observe func() (LeaderObservation, error)
}

func (s standbyStub) Sample(ctx context.Context) (ReplicaProgress, error) { return s.sample(ctx) }
func (s standbyStub) Promote(_ context.Context, q PromotionClaim) error   { return s.promote(q) }
func (s standbyStub) Observe(context.Context) (LeaderObservation, error)  { return s.observe() }

func distributedRequests(t *testing.T) [2]contracts.HASwitchRequest {
	t.Helper()
	return requestsForTerm(t, "A", [2]string{"B", "C"})
}
func requestsForTerm(t *testing.T, leader string, seats [2]string) [2]contracts.HASwitchRequest {
	t.Helper()
	var out [2]contracts.HASwitchRequest
	for i, seat := range seats {
		p := standbyRequest(t, seat)
		w := &p.DCS.Workspace
		w.Placements[2].WriterPort = 6202
		files, e := w.Files()
		if e != nil {
			t.Fatal(e)
		}
		w.SHA256 = contracts.HAWorkspaceDigest(files)
		out[i] = contracts.HASwitchRequest{DCS: p.DCS, ID: strings.Repeat("8", 32), Epoch: time.Now().UnixNano(), PrimaryID: p.PrimaryID, StandbyID: p.ID, SeedID: p.SeedID, SystemID: "123", Action: "inspect", Leader: leader, Target: leader}
		if seat == "A" {
			out[i].StandbyID = ""
		}
		if !out[i].ValidAt(time.Now()) {
			t.Fatal("bad request fixture")
		}
	}
	return out
}

func TestDistributedSampling(t *testing.T) {
	for _, mode := range []string{"ok", "crossed", "changed lease", "lost peer", "writable", "tagged"} {
		t.Run(mode, func(t *testing.T) {
			p := standbyPair{requests: distributedRequests(t)}
			f := election(t)
			entered := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			for i, r := range f.before.Replicas {
				r.Source.Scope = p.requests[i].DCS.Workspace.Scope
				p.endpoints[i] = standbyStub{sample: func(ctx context.Context) (ReplicaProgress, error) {
					close(entered[i])
					select {
					case <-entered[1-i]:
					case <-ctx.Done():
						return ReplicaProgress{}, ctx.Err()
					}
					if i == 1 {
						switch mode {
						case "crossed":
							r.Seat = "B"
						case "changed lease":
							r.Source.Lease++
						case "lost peer":
							return ReplicaProgress{}, ErrCandidate
						case "writable":
							r.ReadOnlyRecovery = false
						case "tagged":
							r.Eligible = false
						}
					}
					return r, nil
				}}
			}
			got, e := p.sample(ctx)
			if mode == "ok" {
				if e != nil || got[0].Seat != "B" || got[1].Seat != "C" || got[0].Synchronous {
					t.Fatal(e, got)
				}
			} else if e == nil || got != [2]ReplicaProgress{} {
				t.Fatal("untrusted sample", got)
			}
		})
	}
}

func TestManagedMembership(t *testing.T) {
	kv := dcsKV{Created: 80, Lease: 31, Value: []byte(`{"role":"replica","tags":{"nofailover":true}}`)}
	row := dcsRead{Count: 1, KVs: []dcsKV{kv}}
	var m managedMembership
	if m.check(row, false) || !m.check(row, true) || !m.check(row, false) {
		t.Fatal("membership binding")
	}
	for _, change := range []func(*dcsKV){
		func(k *dcsKV) { k.Created++ }, func(k *dcsKV) { k.Lease++ },
		func(k *dcsKV) { k.Value = []byte(`{"role":"primary","tags":{"nofailover":true}}`) },
		func(k *dcsKV) { k.Value = []byte(`{"role":"replica","tags":{"nofailover":true,"nosync":true}}`) },
		func(k *dcsKV) { k.Value = []byte(`{"role":"replica","tags":{"nofailover":true,"noloadbalance":true}}`) },
	} {
		row.KVs[0] = kv
		change(&row.KVs[0])
		if m.check(row, true) || m.check(row, false) {
			t.Fatal("accepted changed membership")
		}
	}
}
func TestManagedReplicaPromotion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second*5)
	defer cancel()
	for _, leader := range []string{"B", "C"} {
		term := election(t).policy.Previous
		term.Seat = leader
		other := "C"
		if leader == "C" {
			other = "B"
		}
		for _, request := range requestsForTerm(t, leader, [2]string{"A", other}) {
			seat := request.DCS.Workspace.Seat
			term.Scope = request.DCS.Workspace.Scope
			pin := ReplicaPin{request: request, previous: term, container: strings.Repeat("a", 64), boot: 10, replay: lastFlush}
			claim := PromotionClaim{Candidate: pin.progress(), DeletedAt: 105, ReadRevision: 110}
			claim.Candidate.Synchronous, claim.Candidate.Eligible = true, true
			calls := 0
			run := func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
				calls++
				if args[7] != "pg-"+strings.ToLower(seat) || strings.Contains(args[6], `"managed":true`) != (seat == "A") {
					t.Fatal("wrong candidate")
				}
				return []byte("promoted\n"), nil
			}
			var member managedMembership
			if seat == "A" {
				member = managedMembership{lease: 31, created: 80}
				for _, bad := range []managedMembership{{}, {31, 105}, {0, 80}} {
					if pin.promoteBound(ctx, claim, run, nil, bad) == nil {
						t.Fatal("missing membership accepted")
					}
				}
			}
			if pin.promoteBound(ctx, claim, run, nil, member) != nil || calls != 1 {
				t.Fatal("promotion failed", leader, seat)
			}
		}
	}
}
