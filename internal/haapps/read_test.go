package haapps

import (
	"net/url"
	"slices"
	"strings"
	"testing"
)

func TestReadReplicaConnection(t *testing.T) {
	q := request(t)
	r := Runner{ReadReplicas: true}
	for _, seat := range []string{"A", "B", "C"} {
		q.DCS.Workspace.Seat = seat
		ro := r.member(q, "rest-ro", 1)
		writer := r.member(q, "rest", 1)
		if ro.label == writer.label || ro.alias != "rest-ro-"+strings.ToLower(seat)+"-1" || ro.path != "http://127.0.0.1:3001/live" {
			t.Fatal("reader identity or probe")
		}
		env, args := ro.create(q)
		uri, err := url.Parse(strings.TrimPrefix(env[0], "PGRST_DB_URI="))
		if err != nil || uri.Host != "pg-"+strings.ToLower(seat)+":5432" || uri.Query().Get("sslmode") != "verify-full" || uri.Query().Get("sslrootcert") != caPath || uri.Query().Get("options") != "-c default_transaction_read_only=on" {
			t.Fatal("expected a local read-only TLS session")
		}
		for _, v := range []string{"GHCRTS=-N2 -A4m -qg", "PGRST_DB_CHANNEL_ENABLED=false", "PGRST_DB_CONFIG=false", "PGRST_DB_TX_END=rollback", "PGRST_DB_PRE_REQUEST=sbi_read_guard.require_fresh_replica", "--restart=unless-stopped"} {
			if !slices.Contains(args, v) {
				t.Fatalf("missing %s", v)
			}
		}
		if strings.Contains(strings.Join(args, " "), q.Password) || strings.Contains(strings.Join(args, " "), q.JWTSecret) {
			t.Fatal("secret in docker arguments")
		}
		env, args = writer.create(q)
		if !slices.Contains(args, "GHCRTS=-N2 -A4m -qg") {
			t.Fatal("missing writer runtime budget")
		}
		if !strings.Contains(env[0], "@writer-a:5432,writer-b:5432/") || !strings.Contains(env[0], "target_session_attrs=read-write") || strings.Contains(strings.Join(args, " "), "PGRST_DB_PRE_REQUEST") {
			t.Fatal("writer altered by reader feature")
		}
	}
}
