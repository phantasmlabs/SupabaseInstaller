package haapps

import (
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"strconv"
	"strings"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgseed"
)

const supavisorImage = "supabase/supavisor:2.9.5"

//go:embed supavisor.exs
var supavisorScript string

func (r Runner) configureSupavisor(m *member, q contracts.HAAppRequest, i int) error {
	w := q.DCS.Workspace
	if i < 1 || i > q.Supavisor || q.PoolerInternal < 1 || q.PoolerClients < 1 || q.SupavisorPool < 1 || len(q.Hosts) < 2 {
		return unavailable
	}
	m.bindLabel(fmt.Sprintf("%s\x00%d\x00%d\x00%d\x00%d", supavisorImage, q.Supavisor, q.SupavisorPool, q.PoolerClients, q.PoolerInternal))
	m.entry = "/app/bin/supavisor"
	m.args = []string{"eval", supavisorScript}
	m.path = "http://127.0.0.1:4000/api/health"
	m.mounts = r.postgresMount(q)
	if q.Action != "start" {
		return nil
	}
	derive := func(purpose string) string {
		mac := hmac.New(sha256.New, []byte(q.JWTSecret))
		mac.Write([]byte("ha/supavisor/v1\x00" + w.ManifestSHA256 + "\x00" + purpose))
		return fmt.Sprintf("%x", mac.Sum(nil))
	}
	host := writerHost(q, i)
	m.env = []string{
		"HOME=/tmp", "RELEASE_TMP=/tmp", "ERL_AFLAGS=-proto_dist inet_tcp +S 2:2 +SDcpu 1 +SDio 1",
		"PORT=4000", "REGION=local", "PHX_SERVER=true", "RELEASE_COOKIE=" + derive("cookie"),
		"SECRET_KEY_BASE=" + derive("base"), "VAULT_ENC_KEY=" + derive("vault")[:32],
		"API_JWT_SECRET=" + derive("api"), "METRICS_JWT_SECRET=" + derive("metrics"),
		"DATABASE_URL=ecto://ha_pool_meta:" + hapgseed.PoolMetadataPassword(q.Password, w.ManifestSHA256) + "@" + host + ":5432/_supabase",
		"POSTGRES_HOST=" + host, "POSTGRES_PASSWORD=" + q.Password,
		"POOLER_TENANT_ID=" + w.ServerID + "-" + strings.ToLower(w.Seat) + "-" + strconv.Itoa(i),
		"POOLER_DEFAULT_POOL_SIZE=" + strconv.Itoa(q.SupavisorPool), "POOLER_MAX_CLIENT_CONN=" + strconv.Itoa(q.PoolerClients),
		"DB_POOL_SIZE=" + strconv.Itoa(q.PoolerInternal),
	}
	return nil
}
