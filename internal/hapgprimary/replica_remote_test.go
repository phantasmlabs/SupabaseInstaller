package hapgprimary

import (
	"context"
	"crypto/ed25519"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func remoteReplicaFixture(t *testing.T) (RemoteReplicaPeer, ReplicaProgress, PromotionClaim, LeaderTerm) {
	t.Helper()
	_, req, _, prev, _, _, _ := rewindFixture(t)
	req.Leader, req.Target = "A", "A"
	prev.Seat = "A"
	next := prev
	next.Seat = "B"
	next.Timeline++
	next.Revision += 5
	next.Lease++
	peer := RemoteReplicaPeer{TLS: RemoteFencePeer{Previous: prev}, Request: req}
	progress := ReplicaProgress{Seat: "B", Source: prev, ReplayTimeline: prev.Timeline, ReplayLSN: 451, Eligible: true, ReadOnlyRecovery: true}
	claim := PromotionClaim{Candidate: progress, DeletedAt: prev.Revision + 2, ReadRevision: prev.Revision + 4}
	claim.Candidate.Synchronous = true
	return peer, progress, claim, next
}

func TestRemoteReplicaMTLS(t *testing.T) {
	server, progress, claim, next := remoteReplicaFixture(t)
	l, s, c, other := remotePair(t, progress.Source)
	server.TLS = s
	client := server
	client.TLS = c
	var promotions atomic.Int64
	var blocked atomic.Bool
	own := func(_ context.Context, fn func() error) error {
		if blocked.Load() {
			return ErrCandidate
		}
		return fn()
	}
	started := make(chan LeaderTerm, 1)
	var rejoined atomic.Int64
	stopped := make(chan struct{})
	ops := replicaOps{
		afterObservation: func(ctx context.Context, term LeaderTerm) {
			if rejoined.Add(1) != 1 {
				return
			}
			started <- term
			<-ctx.Done()
			close(stopped)
		},
		sample: func(context.Context, bool) (ReplicaProgress, error) { return progress, nil },
		promote: func(_ context.Context, got PromotionClaim) error {
			if got != claim {
				return ErrCandidate
			}
			promotions.Add(1)
			return nil
		},
		observe: func(context.Context) (LeaderObservation, error) {
			return LeaderObservation{term: next, strict: true, started: time.Now()}, nil
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- server.serve(ctx, l, own, ops) }()
	for _, mutate := range []func(*RemoteReplicaPeer){
		func(b *RemoteReplicaPeer) { b.Request.Epoch++ },
		func(b *RemoteReplicaPeer) { b.TLS.Identity = other },
		func(b *RemoteReplicaPeer) { b.TLS.PeerSHA256[0] ^= 1 },
		func(b *RemoteReplicaPeer) { b.TLS.Previous.Lease++ },
	} {
		bad := client
		mutate(&bad)
		if _, e := bad.Pin(ctx); e == nil {
			t.Fatal("foreign enrollment accepted")
		}
	}
	pin, e := client.Pin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	stale := pin
	pin, e = client.Pin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := stale.Sample(ctx); e == nil {
		t.Fatal("foreign session")
	}
	blocked.Store(true)
	if _, e := pin.Sample(ctx); e == nil {
		t.Fatal("sampled during maintenance")
	}
	blocked.Store(false)
	if _, e := pin.Observe(ctx); e == nil {
		t.Fatal("unpromoted leader")
	}
	if _, e := pin.Sample(ctx); e != nil {
		t.Fatal(e)
	}
	if e := pin.Promote(ctx, claim); e == nil {
		t.Fatal("single observation")
	}
	if v, e := pin.Sample(ctx); e != nil || v != progress {
		t.Fatal(v, e)
	}
	changed := claim
	changed.Candidate.ReplayLSN++
	if e := pin.Promote(ctx, changed); e == nil {
		t.Fatal("changed WAL")
	}
	if e := pin.Promote(ctx, claim); e != nil {
		t.Fatal(e)
	}
	if e := pin.Promote(ctx, claim); e == nil || promotions.Load() != 1 {
		t.Fatal("replayed promotion")
	}
	if _, e := pin.Sample(ctx); e == nil {
		t.Fatal("sampled promoted replica")
	}
	if rejoined.Load() != 0 {
		t.Fatal("scheduled before leader observation")
	}
	if v, e := pin.Observe(ctx); e != nil || v.term != next {
		t.Fatal(v, e)
	}
	select {
	case term := <-started:
		if term != next {
			t.Fatal(term)
		}
	case <-ctx.Done():
		t.Fatal("no automatic recovery")
	}
	if v, e := pin.Observe(ctx); e != nil || v.term != next {
		t.Fatal("blocked grant refresh", e)
	}
	cancel()
	<-done
	select {
	case <-stopped:
	default:
		t.Fatal("worker outlived sampler")
	}
	if rejoined.Load() != 1 {
		t.Fatal("duplicate clone")
	}
}

func TestRemoteReplicaReservation(t *testing.T) {
	for _, mode := range []string{"success", "missing", "revision", "leased", "seat", "assignment", "maintenance", "stale", "bad signature", "behind", "compacted"} {
		t.Run(mode, func(t *testing.T) {
			p, local, q, _ := remoteReplicaFixture(t)
			prev := local.Source
			pub, key, _ := ed25519.GenerateKey(nil)
			p.Witness = pub
			p.Fence = func(ctx context.Context, a IsolationChallenge) (uint64, []byte, error) {
				if a.Previous != prev || a.Candidate != "B" || a.DeletedAt != q.DeletedAt || a.Nonce == [32]byte{} {
					t.Fatal("invalid challenge")
				}
				if mode == "bad signature" {
					a.Nonce[0] ^= 1
				}
				n := local.ReplayLSN
				if mode == "behind" {
					n++
				}
				return n, ed25519.Sign(key, a.SigningBytes(n)), nil
			}
			read := func(ops []dcsOp) (int64, []dcsRead, error) {
				rows := make([]dcsRead, len(ops))
				for i, op := range ops {
					path := string(op.Range.Key)
					kv := dcsKV{Key: op.Range.Key, Created: prev.Revision, Modified: prev.Revision}
					switch {
					case strings.HasSuffix(path, "/leader"):
						if op.Range.Revision == 0 || op.Range.Revision >= q.DeletedAt {
							continue
						}
						if mode == "compacted" {
							return 0, nil, ErrCandidate
						}
						kv.Value = []byte("pg-a")
						kv.Lease = prev.Lease
					case strings.HasSuffix(path, "/initialize"):
						kv.Value = []byte(prev.SystemID)
					case strings.HasSuffix(path, "/config"):
						kv.Value = []byte(`{"synchronous_mode":true,"synchronous_mode_strict":true,"synchronous_node_count":1}`)
					case strings.HasSuffix(path, "/sync"):
						kv.Value = []byte(`{"leader":"pg-a","sync_standby":"pg-b"}`)
						if mode == "assignment" {
							kv.Value = []byte(`{"leader":"pg-a","sync_standby":"pg-c"}`)
						}
					case strings.HasPrefix(path, "/supabase-manager/failover/"):
						if mode == "missing" {
							continue
						}
						kv.Created, kv.Modified = q.ReadRevision, q.ReadRevision
						kv.Value = []byte("B:14")
						switch mode {
						case "revision":
							kv.Modified++
						case "leased":
							kv.Lease = 9
						case "seat":
							kv.Value = []byte("C:14")
						}
					case mode == "maintenance" && strings.HasSuffix(path, "/maintenance"):
						kv.Value = []byte("on")
					default:
						continue
					}
					rows[i] = dcsRead{Count: 1, KVs: []dcsKV{kv}}
				}
				return q.ReadRevision, rows, nil
			}
			if mode == "stale" {
				q.Candidate.ReplayLSN--
			}
			_, err := p.verifyReplicaGrant(t.Context(), EtcdVacancyObserver{Previous: prev}, q, local, read)
			if (mode == "success") != (err == nil) {
				t.Fatal(err)
			}
		})
	}
}
