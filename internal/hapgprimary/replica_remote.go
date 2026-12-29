package hapgprimary

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

// RemoteReplicaPeer identifies a single pre-enrolled standby, never a
// general Docker endpoint. Witness and Fence are required on the server.
// The controller cannot supply a runner, endpoint, witness or configuration.
type RemoteReplicaPeer struct {
	TLS     RemoteFencePeer
	Request contracts.HASwitchRequest
	Witness ed25519.PublicKey
	Fence   IsolationProbe
	// OnRejoin opts the promoted sampler into staging one offline shadow
	// on a fresh local volume. The callback must not block. It never grants
	// membership, writer access, or permission to start the former host.
	Export   *RejoinTransfer          `json:"-"`
	OnRejoin func(LocalRejoin, error) `json:"-"`
}

// RemoteReplicaPin becomes unusable when the standby service restarts.
type RemoteReplicaPin struct {
	peer    RemoteReplicaPeer
	session [32]byte
	floor   uint64
}

const replicaPath = "/internal/v1/ha/replica"

type replicaCall struct {
	Action                  string
	Binding, Session, Nonce [32]byte
	Until                   int64
	Claim                   PromotionClaim
}
type replicaResult struct {
	Session, Nonce [32]byte
	Progress       ReplicaProgress
	Leader         LeaderTerm
}

func (p RemoteReplicaPeer) binding() [32]byte {
	raw, _ := json.Marshal(struct {
		Previous LeaderTerm
		Request  contracts.HASwitchRequest
	}{p.TLS.Previous, p.Request})
	return sha256.Sum256(raw)
}
func (p RemoteReplicaPeer) valid() bool {
	q, prev := p.Request, p.TLS.Previous
	w := q.DCS.Workspace
	return prev.valid() && q.Action == "inspect" && q.Leader == prev.Seat && w.Seat != prev.Seat && q.SystemID == prev.SystemID && w.Scope == prev.Scope && q.ValidAt(time.Now()) && time.Now().Before(p.TLS.ExpiresAt)
}

func (p RemoteReplicaPeer) call(ctx context.Context, session [32]byte, action string, claim PromotionClaim) (replicaResult, error) {
	var zero replicaResult
	cfg, err := p.TLS.tlsConfig(false)
	if err != nil || !p.valid() || ctx.Err() != nil {
		return zero, ErrCandidate
	}
	ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
	defer cancel()
	until, _ := ctx.Deadline()
	q := replicaCall{Binding: p.binding(), Session: session, Action: action, Claim: claim, Until: until.UnixNano()}
	rand.Read(q.Nonce[:])
	raw, _ := json.Marshal(q)
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+p.TLS.Address.String()+replicaPath, bytes.NewReader(raw))
	if e != nil {
		return zero, ErrCandidate
	}
	req.Header.Set("Content-Type", "application/json")
	tr := &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 4096}
	resp, e := tr.RoundTrip(req)
	if e != nil {
		return zero, ErrCandidate
	}
	defer resp.Body.Close()
	var out replicaResult
	if resp.StatusCode != http.StatusOK || !readFenceMessage(resp.Body, &out) || out.Nonce != q.Nonce || out.Session == [32]byte{} || (action != "pin" && out.Session != session) || ctx.Err() != nil || !p.valid() {
		return zero, ErrCandidate
	}
	return out, nil
}

func (p RemoteReplicaPeer) accepts(r ReplicaProgress) bool {
	return r.Source == p.TLS.Previous && r.Seat == p.Request.DCS.Workspace.Seat && r.ReadOnlyRecovery && r.Eligible && !r.Synchronous && r.ReplayLSN > 0 && r.ReplayTimeline == r.Source.Timeline
}

// Pin requires the original writer and a streaming standby to be live.
func (p RemoteReplicaPeer) Pin(ctx context.Context) (RemoteReplicaPin, error) {
	out, e := p.call(ctx, [32]byte{}, "pin", PromotionClaim{})
	if e != nil || !p.accepts(out.Progress) {
		return RemoteReplicaPin{}, ErrCandidate
	}
	return RemoteReplicaPin{peer: p, session: out.Session, floor: out.Progress.ReplayLSN}, nil
}
func (p RemoteReplicaPin) Sample(ctx context.Context) (ReplicaProgress, error) {
	out, e := p.peer.call(ctx, p.session, "sample", PromotionClaim{})
	if e != nil || !p.peer.accepts(out.Progress) || out.Progress.ReplayLSN < p.floor {
		return ReplicaProgress{}, ErrCandidate
	}
	return out.Progress, nil
}
func (p RemoteReplicaPin) Promote(ctx context.Context, q PromotionClaim) error {
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > leaderLifetime || !p.peer.acceptClaim(q) || q.Candidate.ReplayLSN < p.floor {
		return ErrCandidate
	}
	if _, err := p.peer.call(ctx, p.session, "promote", q); err != nil {
		return ErrReconcilePromotion
	}
	return nil
}
func (p RemoteReplicaPeer) acceptClaim(q PromotionClaim) bool {
	r := q.Candidate
	if r.Synchronous != (p.Request.DCS.Workspace.Replication == "strict_sync") {
		return false
	}
	r.Synchronous = false
	return p.accepts(r) && q.DeletedAt > r.Source.Revision && q.ReadRevision > q.DeletedAt
}
func (p RemoteReplicaPin) Observe(ctx context.Context) (LeaderObservation, error) {
	started := time.Now()
	out, e := p.peer.call(ctx, p.session, "observe", PromotionClaim{})
	t, prev := out.Leader, p.peer.TLS.Previous
	if e != nil || !t.valid() || t.Seat != p.peer.Request.DCS.Workspace.Seat || t.Scope != prev.Scope || t.SystemID != prev.SystemID || t.Cluster != prev.Cluster || t.Timeline <= prev.Timeline || t.Lease == prev.Lease || t.Revision <= prev.Revision {
		return LeaderObservation{}, ErrLeadershipUnknown
	}
	return LeaderObservation{term: t, started: started, strict: p.peer.Request.DCS.Workspace.Replication == "strict_sync"}, nil
}

// verifyReplicaGrant re-reads the immutable, non-leased reservation, original
// vacancy and synchronous assignment independently of the controller.
func (p RemoteReplicaPeer) verifyReplicaGrant(ctx context.Context, dcs EtcdVacancyObserver, q PromotionClaim, local ReplicaProgress, read func([]dcsOp) (int64, []dcsRead, error)) (uint64, error) {
	if !p.acceptClaim(q) || !p.accepts(local) || dcs.Previous != p.TLS.Previous || p.Fence == nil || len(p.Witness) != ed25519.PublicKeySize {
		return 0, ErrCandidate
	}
	dcs.StrictSync = p.Request.DCS.Workspace.Replication == "strict_sync"
	dcs.Sample = func(context.Context) ([2]ReplicaProgress, error) { return [2]ReplicaProgress{local, {}}, nil }
	v, e := dcs.observe(ctx, read)
	if e != nil || v.DeletedAt != q.DeletedAt || v.ReadRevision < q.ReadRevision || v.Replicas[0] != q.Candidate || !v.ElectionAllowed {
		return 0, ErrCandidate
	}
	prev := dcs.Previous
	key := "/supabase-manager/failover/" + prev.Scope + "/" + strconv.FormatInt(prev.Revision, 10)
	rev, rows, e := read([]dcsOp{{dcsRange{Key: []byte(key)}}})
	if e != nil || rev < v.ReadRevision || len(rows) != 1 || rows[0].Count != 1 || len(rows[0].KVs) != 1 {
		return 0, ErrCandidate
	}
	grant := rows[0].KVs[0]
	if grant.Lease != 0 || grant.Created != q.ReadRevision || grant.Modified != grant.Created || string(grant.Value) != local.Seat+":"+strconv.FormatInt(q.DeletedAt, 10) {
		return 0, ErrCandidate
	}
	d := PromotionDecision{candidate: q.Candidate, vacancy: q.DeletedAt, key: p.Witness, probe: p.Fence}
	flush, e := d.isolation(ctx, LeaderTerm{})
	if e != nil || flush < local.ReplayLSN || flush-local.ReplayLSN > haconfig.MaxFailoverLagBytes || dcs.StrictSync && flush != local.ReplayLSN {
		return 0, ErrOldWriter
	}
	return flush, nil
}

// The original A container can become a streaming standby after a planned
// switchover. Bind its live Patroni membership before the leader disappears.
// A replacement container remains under LocalRejoin's separate veto.
type managedMembership struct {
	lease, created int64
}

func (m *managedMembership) check(row dcsRead, initial bool) bool {
	if row.More || row.Count != 1 || len(row.KVs) != 1 {
		return false
	}
	kv := row.KVs[0]
	var status struct {
		Role string
		Tags struct{ Nofailover, Nosync, Noloadbalance bool }
	}
	if kv.Lease <= 0 || kv.Created <= 0 || json.Unmarshal(kv.Value, &status) != nil || status.Role != "replica" || !status.Tags.Nofailover || status.Tags.Nosync || status.Tags.Noloadbalance {
		return false
	}
	next := managedMembership{kv.Lease, kv.Created}
	if *m == (managedMembership{}) && initial {
		*m = next
	}
	return *m == next
}

func (m *managedMembership) verify(ctx context.Context, dcs EtcdVacancyObserver, initial bool) bool {
	tr := dcs.transport()
	defer tr.CloseIdleConnections()
	_, rows, e := dcs.read(ctx, tr, []dcsOp{{dcsRange{Key: []byte("/service/" + dcs.Previous.Scope + "/members/pg-a")}}})
	return e == nil && len(rows) == 1 && m.check(rows[0], initial)
}

type replicaOps struct {
	sample           func(context.Context, bool) (ReplicaProgress, error)
	promote          func(context.Context, PromotionClaim) error
	observe          func(context.Context) (LeaderObservation, error)
	afterObservation func(context.Context, LeaderTerm)
}

func (p RemoteReplicaPeer) Serve(ctx context.Context, l *net.TCPListener, pin ReplicaPin, dcs EtcdVacancyObserver, own WriterPinCheck) error {
	if !dcs.valid() || p.TLS.Previous != dcs.Previous || pin.previous != dcs.Previous || pin.eligible || pin.boot <= 0 || !dockerID.MatchString(pin.container) || p.Fence == nil || len(p.Witness) != ed25519.PublicKeySize || (RemoteReplicaPeer{TLS: p.TLS, Request: pin.request}).binding() != p.binding() {
		if l != nil {
			l.Close()
		}
		return ErrCandidate
	}
	p.Witness = bytes.Clone(p.Witness)
	var member managedMembership
	originalA := pin.runner.Replacement == nil && pin.request.DCS.Workspace.Seat == "A"
	sample := func(ctx context.Context, initial bool) (ReplicaProgress, error) {
		if originalA && !member.verify(ctx, dcs, initial) {
			return ReplicaProgress{}, ErrCandidate
		}
		next, e := pin.lockedReplica(ctx, initial)
		if e != nil || next.boot != pin.boot || next.container != pin.container || next.replay < pin.replay || originalA && !member.verify(ctx, dcs, false) {
			return ReplicaProgress{}, ErrCandidate
		}
		pin = next
		progress := next.progress()
		progress.Eligible = true
		return progress, nil
	}
	var claim PromotionClaim
	var flush uint64
	ops := replicaOps{sample: sample, promote: func(ctx context.Context, q PromotionClaim) error {
		local, e := sample(ctx, false)
		if e != nil {
			return e
		}
		tr := dcs.transport()
		defer tr.CloseIdleConnections()
		wal, err := p.verifyReplicaGrant(ctx, dcs, q, local, func(ops []dcsOp) (int64, []dcsRead, error) { return dcs.read(ctx, tr, ops) })
		if err != nil {
			return err
		}
		var replacement *localSeat
		if a := pin.runner.Replacement; a != nil {
			replacement = &localSeat{candidate: &pin, lease: a.Lease, created: a.Created, boot: a.Boot, revision: a.Standby.Leader.Revision}
		}
		if err := pin.promoteBound(ctx, q, docker, replacement, member); err != nil {
			return err
		}
		claim, flush = q, wal
		return nil
	}, observe: func(ctx context.Context) (LeaderObservation, error) {
		q := pin.request
		q.Action, q.Leader, q.Target = "ready", q.DCS.Workspace.Seat, q.DCS.Workspace.Seat
		return pin.runner.observeLeader(ctx, q, func(ctx context.Context, in []byte, args ...string) ([]byte, error) {
			if len(args) >= 3 && args[0] == "container" && args[1] == "exec" && args[2] != pin.container {
				return nil, ErrLeadershipUnknown
			}
			return docker(ctx, in, args...)
		})
	}}
	if p.OnRejoin != nil {
		ops.afterObservation = func(life context.Context, term LeaderTerm) {
			shadow, err := p.stageRejoin(life, pin, own, claim, flush, term)
			p.OnRejoin(shadow, err)
			if err == nil && p.Export != nil {
				if e := p.publishShadow(life, pin, own, claim, flush, term, shadow); e != nil && life.Err() == nil {
					p.OnRejoin(shadow, e)
				}
			}
		}
	}
	return p.serve(ctx, l, own, ops)
}

func (p RemoteReplicaPeer) serve(ctx context.Context, l *net.TCPListener, own WriterPinCheck, ops replicaOps) error {
	if l == nil {
		return ErrCandidate
	}
	defer l.Close()
	cfg, e := p.TLS.tlsConfig(true)
	if e != nil || !p.valid() || own == nil || l.Addr().(*net.TCPAddr).AddrPort() != p.TLS.Address || ctx.Err() != nil {
		return ErrCandidate
	}
	life, cancel := context.WithDeadline(ctx, p.TLS.ExpiresAt)
	defer cancel()
	var session [32]byte
	var mu sync.Mutex
	var recovery sync.WaitGroup
	var once sync.Once
	var pinned, attempted, promoted bool
	var prior, latest time.Time
	var progress ReplicaProgress
	var reserved int64
	server := &http.Server{TLSConfig: cfg, ReadTimeout: leaderLifetime, WriteTimeout: leaderLifetime, MaxHeaderBytes: 4096, BaseContext: func(net.Listener) context.Context { return life }}
	server.SetKeepAlivesEnabled(false)
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		peer, e := netip.ParseAddrPort(r.RemoteAddr)
		var q replicaCall
		if e != nil || !privateTCP(peer) || r.TLS == nil || r.Method != http.MethodPost || r.RequestURI != replicaPath || r.Host != p.TLS.Address.String() || r.Header.Get("Content-Type") != "application/json" || !readFenceMessage(r.Body, &q) || q.Binding != p.binding() || q.Nonce == [32]byte{} || q.Action != "promote" && q.Claim != (PromotionClaim{}) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		until := time.Unix(0, q.Until)
		// The client cannot extend local authority. Clamp a slightly fast
		// client clock instead of rejecting every healthy standby scan.
		if limit := time.Now().Add(leaderLifetime); until.After(limit) {
			until = limit
		}
		if trust := p.Request.DCS.Trust.ExpiresAt; trust.Before(until) {
			until = trust
		}
		request, stop := context.WithDeadline(r.Context(), until)
		defer stop()
		mu.Lock()
		defer mu.Unlock()
		if life.Err() != nil || request.Err() != nil || !p.valid() || q.Action == "pin" && q.Session != [32]byte{} || q.Action != "pin" && (!pinned || q.Session != session) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		result := replicaResult{Nonce: q.Nonce, Session: session}
		completed := false
		err := own(request, func() error {
			if request.Err() != nil || !p.valid() {
				return ErrCandidate
			}
			switch q.Action {
			case "pin", "sample":
				if attempted {
					return ErrCandidate
				}
				initial := q.Action == "pin"
				started := time.Now()
				next, e := ops.sample(request, initial)
				if e != nil || !p.accepts(next) || next.ReplayLSN < progress.ReplayLSN {
					return ErrCandidate
				}
				if initial {
					// Re-enrollment invalidates every previous controller session.
					rand.Read(session[:])
					result.Session = session
					pinned = true
					prior, latest = time.Time{}, time.Time{}
				} else {
					prior, latest = latest, started
				}
				progress = next
				result.Progress = next
			case "promote":
				claim := q.Claim
				expected := progress
				expected.Synchronous = claim.Candidate.Synchronous
				if attempted || prior.IsZero() || !time.Now().Before(prior.Add(leaderLifetime)) || !p.acceptClaim(claim) || claim.Candidate != expected {
					return ErrCandidate
				}
				attempted = true
				run, end := context.WithDeadline(request, prior.Add(leaderLifetime))
				defer end()
				if err := ops.promote(run, claim); err != nil || run.Err() != nil {
					return ErrReconcilePromotion
				}
				reserved = claim.ReadRevision
			case "observe":
				if !promoted {
					return ErrCandidate
				}
				o, e := ops.observe(request)
				if e != nil || o.strict != (p.Request.DCS.Workspace.Replication == "strict_sync") || o.term.Revision <= reserved || o.ready(o.term, nil, time.Now()) != nil {
					return ErrLeadershipUnknown
				}
				result.Leader = o.term
			default:
				return ErrCandidate
			}
			completed = true
			return nil
		})
		if err != nil || !completed || request.Err() != nil || !p.valid() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if q.Action == "promote" {
			promoted = true
		}
		raw, _ := json.Marshal(result)
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(raw); err == nil && q.Action == "observe" && ops.afterObservation != nil {
			// No RPC can start a clone directly or request a second copy. The
			// recovery worker is independent of the renewal handler and its mutex.
			once.Do(func() { recovery.Go(func() { ops.afterObservation(life, result.Leader) }) })
		}
	})
	stop := context.AfterFunc(life, func() { server.Close() })
	defer stop()
	err := server.ServeTLS(l, "", "")
	cancel()
	mu.Lock()
	mu.Unlock()
	recovery.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
