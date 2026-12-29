//go:build integration

package hapgprimary

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

// Only lab transport material enters on stdin. SQL, Patroni and etcd are
// observed from within this particular database container, without a socket
// to the Docker host or any way to edit the DCS reservation.
type wholeReplicaTLS struct {
	Address       netip.AddrPort
	ServerName    string
	CA, Cert, Key []byte
	Pin           [32]byte
}

type wholeReplicaConfig struct {
	Previous      LeaderTerm
	Request       contracts.HASwitchRequest
	Witness       ed25519.PublicKey
	Server, Fence wholeReplicaTLS
}

func (c wholeReplicaTLS) peer(previous LeaderTerm, expires time.Time) (RemoteFencePeer, error) {
	pair, err := tls.X509KeyPair(c.Cert, c.Key)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(c.CA) {
		return RemoteFencePeer{}, ErrCandidate
	}
	return RemoteFencePeer{Address: c.Address, ServerName: c.ServerName, Roots: roots, Identity: pair, PeerSHA256: c.Pin, Previous: previous, ExpiresAt: expires}, nil
}

func wholeReplicaSQL(ctx context.Context, query string) (string, error) {
	out, err := exec.CommandContext(ctx, "psql", "-XAtqw", "-h", "127.0.0.1", "-p", "5432", "-U", "postgres", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", query).Output()
	return strings.TrimSpace(string(out)), err
}

// A single local Patroni reload follows independent verification by the
// replica. Patroni acquires its own native leader lease and runs pre_promote.
const wholeReplicaReload = `
import json, os, runpy, sys
from pathlib import Path
ticket = json.load(sys.stdin)
path = Path("/opt/lab/patroni.json")
cfg = json.loads(path.read_bytes())
if (cfg["name"]!="pg-b" or cfg["scope"]!=ticket["scope"] or cfg["tags"]!={"nofailover":True}
        or cfg["postgresql"]["pre_promote"]!="python3 -I -B /opt/lab/election.py"):
    raise RuntimeError("unexpected local Patroni identity or promotion policy")
runpy.run_path("/opt/lab/election.py")["validate"](ticket,False)
with open("/run/supabase-ha/election.json","x") as f:
    json.dump(ticket,f)
cfg["tags"]["nofailover"]=False
with path.open("r+") as f:
    json.dump(cfg,f)
    f.truncate()
os.kill(1,1)
`

func TestWholeReplica(t *testing.T) {
	if os.Getenv("SBI_WHOLE_REPLICA") != "1" {
		t.Skip("private whole-node sampler only")
	}
	var cfg wholeReplicaConfig
	vacancyMust(t, json.NewDecoder(os.Stdin).Decode(&cfg))
	prev, seat := cfg.Previous, cfg.Request.DCS.Workspace.Seat
	if prev.Seat != "A" || (seat != "B" && seat != "C") || cfg.Request.DCS.Workspace.Replication != "strict_sync" {
		t.Fatal("unexpected term or policy")
	}
	expires := cfg.Request.DCS.Trust.ExpiresAt
	server, e := cfg.Server.peer(prev, expires)
	vacancyMust(t, e)
	peer, e := cfg.Fence.peer(prev, expires)
	vacancyMust(t, e)
	probe, e := peer.Probe(cfg.Witness)
	vacancyMust(t, e)
	replica := RemoteReplicaPeer{TLS: server, Request: cfg.Request, Witness: cfg.Witness, Fence: probe}
	const dir = "/opt/lab/tls/"
	pair, e := tls.LoadX509KeyPair(dir+"client.crt", dir+"client.key")
	vacancyMust(t, e)
	ca, e := os.ReadFile(dir + "server-ca.crt")
	vacancyMust(t, e)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("missing etcd root")
	}
	dcs := EtcdVacancyObserver{Previous: prev, StrictSync: true, Member: "dcs-b", Client: pair, Roots: roots}
	if !dcs.valid() || !replica.valid() {
		t.Fatal("invalid sampler binding")
	}
	var boot string
	sample := func(ctx context.Context, initial bool) (ReplicaProgress, error) {
		// A controller may rebind an established peer during the interval
		// between network loss and lease expiry. Never accept a new boot.
		q := fmt.Sprintf(`SELECT (extract(epoch FROM pg_postmaster_start_time())*1000000)::bigint,
                    pg_wal_lsn_diff(pg_last_wal_replay_lsn(),'0/0')
            FROM pg_control_system(),pg_control_checkpoint() WHERE pg_is_in_recovery()
            AND current_setting('transaction_read_only')='on' AND pg_get_wal_replay_pause_state()='not paused'
            AND timeline_id=%d AND system_identifier::text='%s'`, prev.Timeline, prev.SystemID)
		if boot == "" {
			if !initial {
				return ReplicaProgress{}, ErrCandidate
			}
			q += " AND EXISTS (SELECT FROM pg_stat_wal_receiver WHERE status='streaming' AND sender_host='pg-a')"
		}
		row, err := wholeReplicaSQL(ctx, q)
		id, lsn, ok := strings.Cut(row, "|")
		if err != nil || !ok || id == "" || (boot != "" && boot != id) {
			return ReplicaProgress{}, ErrCandidate
		}
		pos, err := strconv.ParseUint(lsn, 10, 64)
		if err != nil || pos == 0 {
			return ReplicaProgress{}, ErrCandidate
		}
		boot = id
		return ReplicaProgress{Seat: seat, Source: prev, ReplayTimeline: prev.Timeline, ReplayLSN: pos, Eligible: true, ReadOnlyRecovery: true}, nil
	}
	var reservation int64
	observe := func(ctx context.Context) (LeaderObservation, error) {
		at := time.Now()
		tr := dcs.transport()
		defer tr.CloseIdleConnections()
		key := []byte("/service/" + prev.Scope + "/leader")
		read := func() (dcsKV, error) {
			_, rows, err := dcs.read(ctx, tr, []dcsOp{{dcsRange{Key: key}}})
			if err != nil || len(rows) != 1 || len(rows[0].KVs) != 1 {
				return dcsKV{}, ErrLeadershipUnknown
			}
			kv := rows[0].KVs[0]
			if string(kv.Value) != "pg-b" || kv.Created <= reservation || kv.Created != kv.Modified || kv.Lease == 0 || kv.Lease == prev.Lease {
				return dcsKV{}, ErrLeadershipUnknown
			}
			return kv, nil
		}
		before, err := read()
		if err != nil {
			return LeaderObservation{}, err
		}
		timeline, err := wholeReplicaSQL(ctx, fmt.Sprintf(`SELECT left(pg_walfile_name(pg_current_wal_lsn()),8)
            FROM pg_control_system() WHERE NOT pg_is_in_recovery() AND current_setting('transaction_read_only')='off'
            AND system_identifier::text='%s' AND (extract(epoch FROM pg_postmaster_start_time())*1000000)::bigint::text='%s'
            AND EXISTS (SELECT FROM pg_stat_replication WHERE application_name='pg-c' AND state='streaming' AND sync_state='sync')`, prev.SystemID, boot))
		current, e := strconv.ParseUint(timeline, 16, 32)
		if err != nil || e != nil || current <= uint64(prev.Timeline) {
			return LeaderObservation{}, ErrLeadershipUnknown
		}
		after, e := read()
		if e != nil || before.Created != after.Created || before.Lease != after.Lease {
			return LeaderObservation{}, ErrLeadershipUnknown
		}
		term := prev
		term.Seat, term.Timeline, term.Revision, term.Lease = seat, uint32(current), after.Created, after.Lease
		return LeaderObservation{started: at, term: term, strict: true}, nil
	}
	promote := func(ctx context.Context, claim PromotionClaim) error {
		deadline, ok := ctx.Deadline()
		if !ok || seat != "B" || reservation != 0 || !claim.Candidate.Synchronous {
			return ErrCandidate
		}
		local, err := sample(ctx, false)
		if err != nil {
			return err
		}
		tr := dcs.transport()
		defer tr.CloseIdleConnections()
		if _, err = replica.verifyReplicaGrant(ctx, dcs, claim, local, func(ops []dcsOp) (int64, []dcsRead, error) { return dcs.read(ctx, tr, ops) }); err != nil {
			t.Log("reservation or witness check failed", err)
			return err
		}
		reservation = claim.ReadRevision
		ticket, err := json.Marshal(map[string]any{"seat": seat, "scope": prev.Scope, "cluster": prev.Cluster, "system": prev.SystemID,
			"previous": prev.Revision, "timeline": prev.Timeline, "strict": true, "lsn": local.ReplayLSN, "deleted": claim.DeletedAt, "reserved": reservation, "until": deadline.UnixNano()})
		if err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, "python3", "-I", "-B", "-c", wholeReplicaReload)
		cmd.Stdin = bytes.NewReader(ticket)
		cmd.Stderr = os.Stderr
		if err = cmd.Run(); err != nil {
			t.Log("Patroni reload failed", err)
			return ErrReconcilePromotion
		}
		for ctx.Err() == nil {
			if _, err := observe(ctx); err == nil {
				for _, name := range []string{"used", "ready"} {
					value, e := os.ReadFile("/run/supabase-ha/election." + name)
					if e != nil || string(value) != strconv.FormatInt(reservation, 10) {
						return ErrReconcilePromotion
					}
				}
				t.Logf("promotion confirmed for reservation %d", reservation)
				return nil
			}
			select {
			case <-ctx.Done():
			case <-time.After(120 * time.Millisecond):
			}
		}
		t.Log("Patroni did not promote with synchronous C in original grant window")
		return ErrReconcilePromotion
	}
	listener, e := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(server.Address))
	vacancyMust(t, e)
	own := func(ctx context.Context, fn func() error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fn()
	}
	t.Log("replica sampler listening", seat)
	vacancyMust(t, replica.serve(t.Context(), listener, own, replicaOps{sample: sample, promote: promote, observe: observe}))
}
