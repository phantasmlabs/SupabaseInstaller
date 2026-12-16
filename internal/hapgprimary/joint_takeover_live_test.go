//go:build integration

package hapgprimary

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"supabase-manager/internal/hapki"
	"time"
)

// The offline container has no Docker socket. These adapters use three local
// PG17 postmasters instead of Patroni's Docker exec transport.
func jointSQL(ctx context.Context, port, query string) (string, error) {
	raw, e := exec.CommandContext(ctx, "psql", "-XAtqw", "-h", "127.0.0.1", "-p", port, "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", query).CombinedOutput()
	if e != nil {
		return "", fmt.Errorf("postgres %s: %w %s", port, e, raw)
	}
	return strings.TrimSpace(string(raw)), nil
}

func jointTakeover(t *testing.T, scope string, roots *x509.CertPool, pair tls.Certificate, ca []byte, initialize func(string) LeaderTerm, revoke func(), client *http.Client) {
	linked := os.Getenv("SBI_LINKED_REALTIME") == "1"
	ctx, cancel := context.WithTimeout(t.Context(), 175*time.Second)
	defer cancel()
	cmd := func(args ...string) {
		out, e := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput()
		if e != nil {
			t.Fatal(args[0], e, string(out))
		}
	}
	sql := func(port, q string) string { v, e := jointSQL(ctx, port, q); vacancyMust(t, e); return v }
	wait := func(port, q string) {
		for end := time.Now().Add(12 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			if sql(port, q) == "t" {
				return
			}
			if time.Now().After(end) {
				t.Fatal("timeout", q)
			}
		}
	}
	cmd("initdb", "--no-locale", "-A", "trust", "-D", "/tmp/old")
	var certs [3]map[string][]byte
	if linked {
		var err error
		certs, err = hapki.IssuePostgres(scope, time.Now())
		vacancyMust(t, err)
		for i, seat := range certs {
			for name, data := range seat {
				vacancyMust(t, os.WriteFile(fmt.Sprintf("/tmp/%d-%s", 5401+i, name), data, 0600))
			}
		}
		hba, e := os.ReadFile("/tmp/old/pg_hba.conf")
		vacancyMust(t, e)
		rules := "hostssl postgres ha_realtime,lab_client 127.0.0.1/32 scram-sha-256\nhost all ha_realtime,lab_client all reject\n"
		vacancyMust(t, os.WriteFile("/tmp/old/pg_hba.conf", append([]byte(rules), hba...), 0600))
	}
	start := func(dir, port string) {
		extra := ""
		if linked {
			extra = " -c listen_addresses=127.0.0.1 -c wal_level=logical -c ssl=on -c ssl_cert_file=/tmp/" + port + "-pg-server.crt -c ssl_key_file=/tmp/" + port + "-pg-server.key"
		}
		cmd("pg_ctl", "-D", dir, "-l", dir+".log", "-o", "-k /tmp -p "+port+" -c shared_buffers=24MB -c autovacuum=off -c wal_level=replica"+extra, "-w", "start")
	}
	start("/tmp/old", "5401")
	sql("5401", "CREATE TABLE receipts(id int primary key)")
	if linked {
		cmd("psql", "-h", "127.0.0.1", "-p", "5401", "-d", "postgres", "-Xq", "-v", "ON_ERROR_STOP=1", "-f", "/tmp/bootstrap.sql")
	}
	for i, port := range []string{"5402", "5403"} {
		dir := "/tmp/" + port
		upstream := []string{"5401", "5402"}[i]
		cmd("pg_basebackup", "-h", "127.0.0.1", "-p", "5401", "-D", dir, "-X", "stream", "-c", "fast")
		vacancyMust(t, os.WriteFile(dir+"/standby.signal", nil, 0600))
		cfg := fmt.Sprintf("primary_conninfo = 'host=127.0.0.1 port=%s user=postgres application_name=pg-%s'\n", upstream, []string{"b", "c"}[i])
		if i == 0 {
			cfg += "synchronous_standby_names = '\"pg-c\"'\n"
		}
		vacancyMust(t, os.WriteFile(dir+"/postgresql.auto.conf", []byte(cfg), 0600))
		start(dir, port)
	}
	sql("5401", `ALTER SYSTEM SET synchronous_standby_names = '"pg-b"'`)
	sql("5401", "SELECT pg_reload_conf()")
	wait("5401", "SELECT EXISTS (SELECT FROM pg_stat_replication WHERE application_name='pg-b' AND sync_state='sync')")
	sql("5401", "INSERT INTO receipts VALUES (1)")
	id := sql("5401", "SELECT system_identifier FROM pg_control_system()")
	prev := initialize(id)
	crash := linked && os.Getenv("SBI_JOINT_FAULT") == "crash"
	partition := linked && os.Getenv("SBI_JOINT_FAULT") == "partition"
	renewal := client
	var renewed atomic.Bool
	if partition {
		tr := client.Transport.(*http.Transport).Clone()
		tr.DisableKeepAlives = true
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, "dcs-link-a:2379")
		}
		renewal = &http.Client{Transport: tr, Timeout: 2 * time.Second}
		defer renewal.CloseIdleConnections()
	}
	expectedRefusals := int32(1)
	if crash {
		expectedRefusals = 0
	}
	if crash || partition {
		// The fixture only renews while the original postmaster is running.
		// On crash no lease key is deleted or explicitly revoked.
		go func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if _, err := os.Stat("/tmp/old/postmaster.pid"); err != nil {
						return
					}
					var result struct {
						Result struct {
							TTL int64 `json:"TTL,string"`
						}
					}
					if err := jointRPC(ctx, renewal, "lease/keepalive", map[string]string{"ID": strconv.FormatInt(prev.Lease, 10)}, &result); err != nil || result.Result.TTL < 1 {
						if partition && renewed.Load() {
							return // network loss stops renewal, never revoke the old lease
						}
						cancel()
						return
					}
					renewed.Store(true)
				}
			}
		}()
	}
	pub, key, e := ed25519.GenerateKey(nil)
	vacancyMust(t, e)
	var dirs [2]string
	for i := range dirs {
		dirs[i] = t.TempDir()
		vacancyMust(t, os.Chmod(dirs[i], 0700))
	}
	var agents [2]WriterGrantPeer
	if linked {
		agents = startJointIngress(t, client, prev, pub, [2]string{filepath.Join(dirs[0], "writer-grant.json"), filepath.Join(dirs[1], "writer-grant.json")}, pair, ca)
		awaitJointSignal(t, ctx, "subscribed")
	}
	flush, e := strconv.ParseUint(sql("5401", "SELECT pg_wal_lsn_diff(pg_current_wal_flush_lsn(),'0/0')"), 10, 64)
	vacancyMust(t, e)
	for _, port := range []string{"5402", "5403"} {
		wait(port, fmt.Sprintf("SELECT pg_is_in_recovery() AND pg_wal_lsn_diff(pg_last_wal_replay_lsn(),'0/0') >= %d AND EXISTS (SELECT FROM receipts WHERE id=1)", flush))
	}
	o := EtcdVacancyObserver{Previous: prev, StrictSync: true, Member: "dcs-b", Roots: roots, Client: pair}
	wpub, wkey, e := ed25519.GenerateKey(nil)
	vacancyMust(t, e)
	target := PowerTarget{Previous: prev, Host: "host-A", Volume: "volume-A"}
	fence := startJointWitness(t, o, target, wkey, flush, ca)
	own := func(_ context.Context, fn func() error) error { return fn() }
	var armed, promotions, refusals atomic.Int32
	controller := DistributedTakeover{DCS: o, Fence: fence, Witness: wpub, WithOwnership: own, Alert: func(e error) {
		if crash || FailoverReason(e) != "isolation_unverified" || refusals.Add(1) != 1 || promotions.Load() != 0 {
			t.Fatalf("unexpected alert %s: %v", FailoverReason(e), e)
		}
		for _, dir := range dirs {
			if _, err := os.Stat(filepath.Join(dir, "writer-grant.json")); !os.IsNotExist(err) {
				t.Fatal("premature writer grant")
			}
		}
		if sql("5401", "SELECT NOT pg_is_in_recovery() AND NOT current_setting('transaction_read_only')::boolean") != "t" {
			t.Fatal("expected writable old primary")
		}
		t.Log("lease loss with writable A: isolation refused, no promotion or writer grant")
		if linked {
			awaitJointSignal(t, ctx, "old-closed")
		}
		cmd("pg_ctl", "-D", "/tmp/old", "-m", "immediate", "-w", "stop")
	}, OnArmed: func() {
		if armed.Add(1) != 1 {
			t.Fatal("unexpected rearm")
		}

		if partition {
			if !renewed.Load() || !jointLease(ctx, renewal, prev) {
				t.Fatal("A did not renew through partition link")
			}
			vacancyMust(t, os.WriteFile("/tmp/armed", []byte("ready"), 0600))
			awaitJointSignal(t, ctx, "isolated")
			if jointLease(ctx, renewal, prev) || !jointLease(ctx, client, prev) {
				t.Fatal("expected isolated A with live original lease")
			}
			awaitJointSignal(t, ctx, "old-closed")
			if !jointLease(ctx, client, prev) {
				t.Fatal("A did not close before the original lease expired")
			}
			t.Log("A lost DCS connectivity while B still observed live lease; SQL and Realtime closed before TTL")
			return
		}
		if crash {
			cmd("pg_ctl", "-D", "/tmp/old", "-m", "immediate", "-w", "stop")
			if !jointLease(ctx, client, prev) {
				t.Fatal("old lease was not live immediately after crash")
			}
			t.Log("A stopped with live lease, waiting for natural etcd expiry")
			return
		}
		revoke()
		t.Log("leader lease revoked after both replica pins")
	}}
	seats := [2]string{"B", "C"}
	requests := requestsForTerm(t, "A", seats)
	for i, port := range []string{"5402", "5403"} {
		requests[i].SystemID = id
		l, s, c, _ := remotePair(t, prev)
		controller.Standbys[i] = RemoteReplicaPeer{TLS: c, Request: requests[i]}
		server := RemoteReplicaPeer{TLS: s, Request: requests[i], Witness: wpub}
		server.Fence, e = fence.Probe(wpub)
		vacancyMust(t, e)
		sample := func(run context.Context, initial bool) (ReplicaProgress, error) {
			q := "SELECT pg_wal_lsn_diff(pg_last_wal_replay_lsn(),'0/0') FROM pg_control_system(),pg_control_checkpoint() WHERE pg_is_in_recovery() AND current_setting('transaction_read_only')='on' AND timeline_id=1 AND system_identifier::text='" + id + "'"
			if initial {
				q += " AND EXISTS (SELECT FROM pg_stat_wal_receiver WHERE status='streaming')"
			}
			v, err := jointSQL(run, port, q)
			if err != nil {
				return ReplicaProgress{}, err
			}
			pos, err := strconv.ParseUint(v, 10, 64)
			return ReplicaProgress{Seat: seats[i], Source: prev, ReplayTimeline: 1, ReplayLSN: pos, Eligible: true, ReadOnlyRecovery: true}, err
		}
		var term LeaderTerm
		ops := replicaOps{sample: sample, promote: func(run context.Context, claim PromotionClaim) error {
			if i != 0 || !claim.Candidate.Synchronous || promotions.Add(1) != 1 {
				return ErrCandidate
			}
			local, err := sample(run, false)
			if err != nil {
				return err
			}
			tr := o.transport()
			defer tr.CloseIdleConnections()
			if _, err = server.verifyReplicaGrant(run, o, claim, local, func(ops []dcsOp) (int64, []dcsRead, error) { return o.read(run, tr, ops) }); err != nil {
				return err
			}
			if linked {
				term, err = jointPatroni(run, client, prev, claim, pair, ca)
				return err
			}
			if v, err := jointSQL(run, port, "SELECT pg_promote(true,5)"); err != nil || v != "t" {
				return ErrCandidate
			}
			term, err = jointAcquire(run, client, prev)
			return err
		}, observe: func(run context.Context) (LeaderObservation, error) {
			at := time.Now()
			v, err := jointSQL(run, port, `SELECT NOT pg_is_in_recovery() AND pg_walfile_name(pg_current_wal_lsn()) LIKE '00000002%' AND EXISTS (SELECT FROM pg_stat_replication WHERE application_name='pg-c' AND sync_state='sync')`)
			if err != nil || v != "t" || !jointLease(run, client, term) {
				return LeaderObservation{}, ErrLeadershipUnknown
			}
			return LeaderObservation{started: at, term: term, strict: true}, nil
		}}
		go server.serve(ctx, l, own, ops)
		if linked {
			controller.Writers[i] = agents[i]
			continue
		}
		wl, ws, wc, _ := remotePair(t, prev)
		w := requests[i].DCS.Workspace
		receiver := WriterGrantPeer{TLS: ws, Seat: w.Seat, Manifest: w.ManifestSHA256, Generation: w.Generation, Strict: true, Key: pub}

		go receiver.Serve(ctx, wl, dirs[i])
		controller.Writers[i] = receiver
		controller.Writers[i].TLS = wc
	}
	run, stop := context.WithTimeout(ctx, 55*time.Second)
	defer stop()
	path := func(i int) string { return filepath.Join(dirs[i], "writer-grant.json") }
	go func() {
		for run.Err() == nil {
			check := path(0)
			if linked {
				check = "/tmp/resubscribed"
			}
			if _, e := os.Stat(check); e == nil {
				stop()
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
	}()
	proof, err := controller.RunResident(run, key)
	raw, readErr := os.ReadFile(path(0))
	var g WriterGrant
	if !errors.Is(err, context.Canceled) || readErr != nil || json.Unmarshal(raw, &g) != nil || g.Verify(pub, time.Now()) != nil || !g.Strict || g.Proof != proof || proof.Previous != prev || proof.Current.Seat != "B" || proof.FlushLSN < flush || (!linked && proof.FlushLSN != flush) || !jointLease(ctx, client, proof.Current) || promotions.Load() != 1 || refusals.Load() != expectedRefusals {
		t.Fatal("grant", err, readErr, proof)
	}
	if _, err = os.Stat(path(1)); !os.IsNotExist(err) {
		t.Fatal("unexpected second grant")
	}
	sql("5402", "INSERT INTO receipts VALUES (2)")
	wait("5403", "SELECT pg_is_in_recovery() AND array_agg(id ORDER BY id)=ARRAY[1,2] FROM receipts")
	if _, err = jointSQL(ctx, "5401", "SELECT 1"); err == nil {
		t.Fatal("old primary returned")
	}
	if linked {
		wait("5403", "SELECT pg_is_in_recovery() AND array_agg(id ORDER BY id)=ARRAY[10,11,15,20,21] FROM public.events")
		if partition {
			if !jointLease(ctx, renewal, proof.Current) {
				t.Fatal("restored A path did not observe B")
			}
			t.Log("restored A path observed B lease with A ingress still closed")
		}
		awaitJointSignal(t, ctx, "expired")
		jointPatroniAlive(t, ctx, proof.Current)
		if !jointLease(ctx, client, proof.Current) || sql("5402", "SELECT NOT pg_is_in_recovery()") != "t" || g.Verify(pub, time.Now()) == nil {
			t.Fatal("expected expired grant on still-live B")
		}
		t.Log("verified grant expiry while B still owns lease")
	}
	t.Logf("verified A -> B timeline %d, flush %d, one signed admission and C replayed both rows", proof.Current.Timeline, proof.FlushLSN)
}

// Use a create-only transaction so a concurrent claimant cannot be overwritten.
func jointRPC(ctx context.Context, c *http.Client, path string, in, out any) error {
	data, e := json.Marshal(in)
	if e != nil {
		return e
	}
	req, e := http.NewRequestWithContext(ctx, "POST", "https://dcs-b:2379/v3/"+path, bytes.NewReader(data))
	if e != nil {
		return e
	}
	req.Header.Set("Content-Type", "application/json")
	resp, e := c.Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return ErrCandidate
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func jointAcquire(ctx context.Context, c *http.Client, prev LeaderTerm) (LeaderTerm, error) {
	var lease struct {
		ID int64 `json:"ID,string"`
	}
	var reply dcsReply
	key := []byte("/service/" + prev.Scope + "/leader")
	if jointRPC(ctx, c, "lease/grant", map[string]string{"TTL": "60"}, &lease) != nil || lease.ID == 0 {
		return LeaderTerm{}, ErrCandidate
	}
	txn := map[string]any{"compare": []any{map[string]any{"key": key, "target": "VERSION", "result": "EQUAL", "version": "0"}}, "success": []any{map[string]any{"request_put": map[string]any{"key": key, "value": []byte("pg-b"), "lease": strconv.FormatInt(lease.ID, 10)}}}}
	if jointRPC(ctx, c, "kv/txn", txn, &reply) != nil || !reply.Succeeded || reply.Header.Cluster != prev.Cluster {
		return LeaderTerm{}, ErrCandidate
	}
	prev.Lease = lease.ID
	prev.Revision = reply.Header.Revision
	prev.Seat = "B"
	prev.Timeline++
	return prev, nil
}

func jointLease(ctx context.Context, c *http.Client, term LeaderTerm) bool {
	var r dcsRead
	if jointRPC(ctx, c, "kv/range", map[string][]byte{"key": []byte("/service/" + term.Scope + "/leader")}, &r) != nil || len(r.KVs) != 1 {
		return false
	}
	v := r.KVs[0]
	return string(v.Value) == "pg-"+strings.ToLower(term.Seat) && v.Lease == term.Lease && v.Modified == term.Revision
}
