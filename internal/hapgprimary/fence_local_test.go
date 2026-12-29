package hapgprimary

import (
	"crypto/ed25519"
	"strings"
	"testing"
)

func TestLocalFenceShutdownLSN(t *testing.T) {
	const control = "0/14EA6A0"
	const record = "rmgr: XLOG        len (rec/tot):    114/   114, tx:          0, lsn: 0/014EA6A0, prev 0/014EA628, desc: CHECKPOINT_SHUTDOWN redo 0/14EA6A0; tli 1; prev tli 1; fpw true; shutdown"
	const tail = "pg_waldump: error: error in WAL record at 0/14EA6A0: invalid record length at 0/14EA718: expected at least 24, got 0"
	raw := control + "\n" + record + "\n" + tail
	for _, out := range []string{raw, control + "\n" + tail + "\n" + record} {
		if n, e := shutdownLSN([]byte(out), 1); e != nil || n != 0x14EA718 {
			t.Fatal(n, e)
		}
	}
	for _, bad := range []string{raw + "\nextra", record, strings.Replace(raw, "114", "117", 1), strings.Replace(raw, control, "0/14EA698", 1), strings.Replace(raw, "tli 1", "tli 2", 1), strings.Replace(raw, "got 0", "got 2", 1), strings.Replace(raw, "14EA718", "14EA720", 1), strings.Replace(raw, "SHUTDOWN", "ONLINE", 1)} {
		if _, e := shutdownLSN([]byte(bad), 1); e == nil {
			t.Fatal("invalid shutdown accepted", bad)
		}
	}
}

func TestLocalFenceHistory(t *testing.T) {
	p := LeaderTerm{Scope: "sbi-ha-" + strings.Repeat("a", 32), Seat: "A", SystemID: "123", Cluster: 1, Lease: 12, Revision: 10, Timeline: 1}
	c := p
	c.Revision, c.Timeline, c.Lease, c.Seat = 25, 2, 31, "B"
	q := IsolationChallenge{Previous: p, DeletedAt: 15, Candidate: "B"}
	f := &LocalFence{dcs: EtcdVacancyObserver{Previous: p}}
	row := func(s string, term LeaderTerm) dcsRead {
		return dcsRead{Count: 1, KVs: []dcsKV{{Value: []byte(s), Created: term.Revision, Lease: term.Lease}}}
	}
	var current dcsRead
	var aba, paused, maintenance, compacted bool
	rev := int64(20)
	read := func(ops []dcsOp) (int64, []dcsRead, error) {
		if ops[0].Range.Revision == 0 {
			cfg := "{}"
			if paused {
				cfg = `{"pause":true}`
			}
			rows := []dcsRead{current, row(p.SystemID, p), row(cfg, p), {}, {}}
			if maintenance {
				rows[3] = row("active", p)
			}
			return rev, rows, nil
		}
		if compacted {
			return 0, nil, ErrLeadershipUnknown
		}
		rows := make([]dcsRead, len(ops))
		for i, op := range ops {
			at := op.Range.Revision
			if at < 15 || aba && at == 18 {
				rows[i] = row("pg-a", p)
			}
			if at >= 25 {
				rows[i] = row("pg-b", c)
			}
		}
		return rev, rows, nil
	}
	check := func(want bool) {
		t.Helper()
		if got := f.fenceHistory(q, read); got != want {
			t.Fatalf("history got %v want %v", got, want)
		}
	}
	check(true)
	aba = true
	check(false)
	q.Current = c
	rev = 10000
	current = row("pg-b", c)
	check(false)
	aba = false
	compacted = true
	check(false)
	compacted = false
	check(true)
	compacted = true
	check(true)
	paused = true
	check(false)
	paused = false
	maintenance = true
	check(false)
	maintenance = false
	q.DeletedAt++
	check(false)
	q.DeletedAt--
	current.KVs[0].Lease++
	check(false)
	current.KVs[0].Lease--
	current.KVs[0].Created++
	check(false)
	current = dcsRead{}
	q.Current = LeaderTerm{}
	check(false)
}

func TestLocalFenceWitness(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &LocalFence{signer: priv}
	f.Witness()[0] ^= 1
	if !pub.Equal(f.Witness()) {
		t.Fatal("witness key mutated")
	}
	if _, sig, err := f.Probe(t.Context(), IsolationChallenge{}); err == nil || sig != nil {
		t.Fatal("unarmed fence signed")
	}
}
