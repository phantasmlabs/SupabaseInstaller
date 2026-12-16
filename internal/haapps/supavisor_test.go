package haapps

import (
	"strings"
	"testing"

	"supabase-manager/internal/hapgseed"
)

func TestSupavisorPrivateRuntime(t *testing.T) {
	q := request(t)
	q.Supavisor, q.SupavisorPool, q.PoolerClients, q.PoolerInternal = 2, 5, 40, 3
	r := Runner{Root: t.TempDir()}
	m := r.member(q, "supavisor", 1)
	env, args := m.create(q)
	line := strings.Join(args, " ")
	meta := hapgseed.PoolMetadataPassword(q.Password, q.DCS.Workspace.ManifestSHA256)
	if m.configErr != nil || strings.Contains(line, q.Password) || strings.Contains(line, meta) || strings.Contains(line, q.JWTSecret) || strings.Contains(line, "--publish") || strings.Contains(line, "supabase_admin") || !strings.Contains(line, "verify: :verify_peer") {
		t.Fatal("invalid pooler startup")
	}
	cfg := strings.Join(env, "\n")
	for _, v := range []string{"DATABASE_URL=ecto://ha_pool_meta:" + meta + "@writer-a:5432/_supabase", "POOLER_TENANT_ID=" + q.DCS.Workspace.ServerID + "-a-1", "POOLER_DEFAULT_POOL_SIZE=5", "POOLER_MAX_CLIENT_CONN=40", "DB_POOL_SIZE=3"} {
		if !strings.Contains(cfg, v) {
			t.Fatal("missing tenant configuration")
		}
	}
	other := r.member(q, "supavisor", 2)
	if other.label == m.label || !strings.Contains(strings.Join(other.env, "\n"), "POSTGRES_HOST=writer-b") {
		t.Fatal("replica collision")
	}
	q.Action, q.Password, q.JWTSecret = "check", "", ""
	check := r.member(q, "supavisor", 1)
	if len(check.env) != 0 || check.label != m.label {
		t.Fatal("check changed identity or exposed service credentials")
	}
	q.PoolerClients++
	if m.label == r.member(q, "supavisor", 1).label {
		t.Fatal("accepted budget change")
	}
}
