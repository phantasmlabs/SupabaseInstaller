package haapps

import (
	"strings"
	"testing"
)

func TestSupavisorReconcilesExistingIdentity(t *testing.T) {
	tail := supavisorScript
	for _, step := range []string{"verify: :verify_peer", "Repo.transaction", "pg_advisory_xact_lock", "db_host: ^host", "upstream_verify: :peer", "db_user_alias: \"authenticator\"", "is_manager: true", "Tenants.update_tenant", "Tenants.update_user", "id: ^tenant_id, users: [%{id: ^user_id, db_password: ^password}", "upstream_tls_ca=$3", "File.write!"} {
		_, after, found := strings.Cut(tail, step)
		if !found {
			t.Fatalf("missing or unordered reconciliation guard %q", step)
		}
		tail = after
	}
}
