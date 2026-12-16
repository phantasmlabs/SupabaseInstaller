//go:build integration

package hapgprimary

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// jointPatroni uses the production embedded one-shot hook and the offline
// Patroni daemon. There is no SQL promotion or direct leader-key fallback.
func jointPatroni(ctx context.Context, client *http.Client, prev LeaderTerm, claim PromotionClaim, pair tls.Certificate, ca []byte) (LeaderTerm, error) {
	var zero LeaderTerm
	deadline, ok := ctx.Deadline()
	p := claim.Candidate
	if !ok || time.Until(deadline) > leaderLifetime || ctx.Err() != nil || p.Seat != "B" || !p.Synchronous || p.Source != prev || claim.ReadRevision <= claim.DeletedAt || claim.DeletedAt <= prev.Revision || len(pair.Certificate) == 0 {
		return zero, ErrCandidate
	}
	bootText, err := jointSQL(ctx, "5402", "SELECT (extract(epoch FROM pg_postmaster_start_time()) * 1000000)::bigint")
	if err != nil {
		return zero, err
	}
	boot, err := strconv.ParseInt(bootText, 10, 64)
	if err != nil || boot <= 0 {
		return zero, ErrCandidate
	}
	ticket, err := json.Marshal(map[string]any{
		"seat": p.Seat, "previous": prev.Revision, "deleted": claim.DeletedAt,
		"reserved": claim.ReadRevision, "cluster": prev.Cluster, "scope": prev.Scope,
		"system": prev.SystemID, "timeline": prev.Timeline, "boot": boot,
		"lsn": p.ReplayLSN, "strict": true, "until": deadline.UnixNano(),
	})
	if err != nil {
		return zero, err
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		return zero, err
	}
	const base = "/run/supabase-ha/"
	for name, raw := range map[string][]byte{
		"tls/client.key":    pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}),
		"tls/client.crt":    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}),
		"tls/server-ca.crt": ca,
		"election.json":     ticket,
		"election.py":       []byte(localGuard),
	} {
		f, err := os.OpenFile(base+name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return zero, err
		}
		_, err = f.Write(raw)
		if closeErr := f.Close(); err != nil || closeErr != nil {
			return zero, ErrCandidate
		}
	}
	cmd := exec.CommandContext(ctx, "python3", "-B", "/tmp/joint_patroni.py")
	cmd.Stdin = bytes.NewBufferString(replicaQuery)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil || output.String() != "promoted\n" {
		fmt.Fprintln(os.Stderr, "Patroni driver failed", err)
		return zero, ErrReconcilePromotion
	}
	var r dcsRead
	if jointRPC(ctx, client, "kv/range", map[string][]byte{"key": []byte("/service/" + prev.Scope + "/leader")}, &r) != nil || len(r.KVs) != 1 {
		fmt.Fprintln(os.Stderr, "Patroni key-read failed")
		return zero, ErrReconcilePromotion
	}
	kv := r.KVs[0]
	if string(kv.Value) != "pg-b" || kv.Lease == 0 || kv.Created <= claim.ReadRevision || kv.Modified != kv.Created {
		fmt.Fprintln(os.Stderr, "Patroni lease mismatch")
		return zero, ErrReconcilePromotion
	}
	timeline, err := jointSQL(ctx, "5402", "SELECT left(pg_walfile_name(pg_current_wal_lsn()),8) WHERE NOT pg_is_in_recovery()")
	if err != nil {
		fmt.Fprintln(os.Stderr, "Patroni pg query failed")
		return zero, ErrReconcilePromotion
	}
	current, err := strconv.ParseUint(timeline, 16, 32)
	if err != nil || current <= uint64(prev.Timeline) {
		fmt.Fprintln(os.Stderr, "Patroni timeline failed")
		return zero, ErrReconcilePromotion
	}
	fmt.Fprintf(os.Stderr, "Patroni pre_promote approved reservation %d before timeline %d; one-shot replay refused\n", claim.ReadRevision, current)
	prev.Seat, prev.Lease, prev.Revision, prev.Timeline = "B", kv.Lease, kv.Created, uint32(current)
	return prev, nil
}

// Verify the original daemon still serves the same primary and has completed
// another DCS cycle since promotion, even after application writes are fenced.
func jointPatroniAlive(t *testing.T, ctx context.Context, term LeaderTerm) {
	t.Helper()
	run, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(run, "python3", "-B", "/tmp/joint_patroni.py", "--verify-running", strconv.FormatUint(uint64(term.Timeline), 10))
	b, err := cmd.CombinedOutput()
	if err != nil || !bytes.HasPrefix(b, []byte("Patroni daemon pid=")) {
		t.Fatal("Patroni daemon check failed", err, string(b))
	}
	t.Log(strings.TrimSpace(string(b)))
}
