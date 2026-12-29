package hapgprimary

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestPrivateWriterAccessOptIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		r := Runner{WriterAccess: enabled}
		raw, err := r.config(sample(t))
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Postgresql struct {
				Parameters struct {
					HBA string `json:"hba_file"`
				}
			}
		}
		if json.Unmarshal(raw, &cfg) != nil {
			t.Fatal("invalid config")
		}
		file := "pg_hba.conf"
		if enabled {
			file = "writer_hba.conf"
		}
		if cfg.Postgresql.Parameters.HBA != runtimeDir+"/"+file {
			t.Fatal("wrong access policy")
		}
		for _, load := range []string{loadScript, standbyLoad} {
			script := r.load(load)
			for _, role := range []string{"postgres supabase_auth_admin", "postgres supabase_storage_admin", "_supabase ha_pool_meta", "postgres ha_job_scheduler", "postgres ha_realtime"} {
				if strings.Contains(script, "hostssl "+role+" all scram-sha-256") != enabled || strings.Contains(script, "hostssl all "+strings.Fields(role)[1]+" all") {
					t.Fatal("unexpected application SQL scope", role)
				}
			}
			if strings.Contains(script, "hostssl postgres sbi_order_reader samenet scram-sha-256") != enabled ||
				strings.Contains(script, "hostssl postgres sbi_batch_writer samenet scram-sha-256") != enabled ||
				strings.Contains(script, "hostssl postgres sbi_cache_watcher samenet scram-sha-256") != enabled ||
				strings.Contains(script, "sbi_cache_watcher all") {
				t.Fatal("unexpected cache watcher scope")
			}
			if !strings.HasSuffix(script, load) || strings.Contains(script, "hostssl postgres authenticator all scram-sha-256") != enabled ||
				strings.Contains(script, "hostssl all supabase_admin all") || strings.Contains(script, "hostssl all authenticator all") {
				t.Fatal("unexpected private SQL access")
			}
		}
	}
}

func TestWriterWireProtocol(t *testing.T) {
	now := time.Now()
	for _, seat := range []string{"A", "B", "C"} {
		p := standbyRequest(t, seat)
		q := contracts.HAWriterRequest{ID: strings.Repeat("8", 32), Action: "start", PrimaryID: p.PrimaryID, SeedID: p.SeedID, SystemID: p.SystemID, DCS: p.DCS, Leader: "C"}
		if seat != "A" {
			q.StandbyID = p.ID
		}
		raw, _ := json.Marshal(q)
		if _, ok := contracts.DecodeHAWriterRequest(raw, now); ok != (seat != "C") {
			t.Fatal("wrong placement", seat)
		}
		if seat == "C" {
			continue
		}
		if _, ok := contracts.DecodeHAWriterRequest(append(raw, ' '), now); ok {
			t.Fatal("accepted trailing input")
		}
		for _, mutate := range []func(*contracts.HAWriterRequest){
			func(q *contracts.HAWriterRequest) { q.Leader = "" },
			func(q *contracts.HAWriterRequest) { q.ID = q.SeedID },
			func(q *contracts.HAWriterRequest) { q.StandbyID = q.ID },
			func(q *contracts.HAWriterRequest) { q.Action = "stop" },
			func(q *contracts.HAWriterRequest) {
				q.DCS.Trust.ExpiresAt = now.Add(9 * time.Minute).Truncate(time.Second)
			},
		} {
			bad := q
			mutate(&bad)
			if bad.ValidAt(now) {
				t.Fatal("invalid start accepted", seat)
			}
		}
		q.Leader, q.Action, q.DCS.Action = "", "stop", "stop"
		q.DCS.Trust.ExpiresAt = now.Add(-time.Minute).Truncate(time.Second)
		if !q.ValidAt(now) {
			t.Fatal("cannot clean up after expiry")
		}
	}
}
