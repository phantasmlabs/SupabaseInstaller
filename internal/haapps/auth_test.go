package haapps

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPrivateAuthReplica(t *testing.T) {
	q := request(t)
	q.Auth, q.AuthPool = 2, 8
	r := Runner{Root: t.TempDir()}
	m := r.member(q, "auth", 1)
	m.image = authImage
	env, args := m.create(q)
	if m.entry != authEntry || m.path != "http://127.0.0.1:9999/health" || m.alias != "auth-a-1" ||
		!slices.Equal(m.mounts, []mount{{"bind", filepath.Join(r.Root, ".ha-trust-a", q.DCS.Trust.ID, "postgres", "pg-ca.crt"), caPath, true}}) {
		t.Fatal("unexpected Auth identity, health or CA mount")
	}
	if len(env) != 2 || env[0] != "HA_AUTH_PASSWORD="+q.Password ||
		!strings.Contains(authStartup, "sslmode=verify-full&sslrootcert=/etc/pg-ca.crt&target_session_attrs=read-write") ||
		env[1] != "GOTRUE_JWT_SECRET="+q.JWTSecret {
		t.Fatal("invalid Auth credentials or writer TLS parameters")
	}
	for _, v := range []string{"HA_AUTH_PASSWORD", "HA_AUTH_WRITERS=writer-a writer-b", "GOTRUE_JWT_SECRET", "GOTRUE_DB_MAX_POOL_SIZE=8", "GOTRUE_API_PORT=9999", "GOTRUE_JWT_ISSUER=http://managed-gateway:8080/auth/v1", "--read-only", "--log-driver=none"} {
		if !slices.Contains(args, v) {
			t.Fatalf("missing %s", v)
		}
	}
	line := strings.Join(args, " ")
	if strings.Contains(line, q.Password) || strings.Contains(line, q.JWTSecret) || strings.Contains(line, "--publish") || strings.Contains(line, "PGRST_") || strings.Contains(line, "HA_EDGE_") {
		t.Fatal("unexpected Auth CLI arguments")
	}
	q.Password, q.JWTSecret = "", ""
	if r.member(q, "auth", 1).label != m.label || r.member(q, "auth", 2).label == m.label {
		t.Fatal("Auth ownership must be stable without credentials and unique per replica")
	}
	q.AuthPool++
	if r.member(q, "auth", 1).label == m.label {
		t.Fatal("pool drift ignored")
	}
}

func TestHAAuthSocialOrigins(t *testing.T) {
	q := request(t)
	q.Auth, q.AuthPool = 2, 8
	r := Runner{Root: t.TempDir()}
	private := r.member(q, "auth", 1)
	q.AuthAPI, q.AuthSite = "https://api.example.test", "https://app.example.test"
	public := r.member(q, "auth", 1)
	q.AuthEgress = "login.example.test:192.0.2.10"
	edge := r.member(q, "auth", 1)
	_, configured := edge.create(q)
	if edge.label == public.label || !slices.Contains(configured, "HTTPS_PROXY=http://social-edge:3128") || !slices.Contains(configured, q.AuthEgress) {
		t.Fatal("missing controlled egress")
	}
	q.AuthEgress = ""
	_, args := public.create(q)
	if private.label == public.label || !slices.Contains(args, "API_EXTERNAL_URL=https://api.example.test/auth/v1") || !slices.Contains(args, "GOTRUE_SITE_URL=https://app.example.test") || !slices.Contains(args, "GOTRUE_JWT_ISSUER=http://managed-gateway:8080/auth/v1") {
		t.Fatal("callback must be pinned without changing the internal issuer")
	}
}

func TestManualLinkingOptIn(t *testing.T) {
	q := request(t)
	q.Auth, q.AuthPool = 2, 8
	q.AuthAPI, q.AuthSite = "https://api.example.test", "https://app.example.test"
	r := Runner{Root: t.TempDir()}
	before := r.member(q, "auth", 1)
	_, args := before.create(q)
	if slices.Contains(args, "GOTRUE_SECURITY_MANUAL_LINKING_ENABLED=true") {
		t.Fatal("enabled by default")
	}
	q.AuthManualLinking = true
	after := r.member(q, "auth", 1)
	_, args = after.create(q)
	if before.label == after.label || !slices.Contains(args, "GOTRUE_SECURITY_MANUAL_LINKING_ENABLED=true") || !slices.Contains(args, "GOTRUE_URI_ALLOW_LIST=https://app.example.test/auth/callback,https://app.example.test/auth/link/callback") {
		t.Fatal("missing configuration or ownership change")
	}
}
