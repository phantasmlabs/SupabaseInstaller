package hapooler

import (
	"bytes"
	"testing"
)

func TestOperationBoundToScript(t *testing.T) {
	for mode, script := range map[string][]byte{"bootstrap": Script(), "move": MoveScript()} {
		if !bytes.HasPrefix(script, []byte("operation = :"+mode+"\n")) || bytes.Contains(script, []byte("System.get_env(")) {
			t.Fatal("operation or endpoint fallback")
		}
		for _, must := range []string{"pg_advisory_xact_lock", "FOR UPDATE", "HA_POOL_DRAINED", "HA_EXPECT_TENANT_ID", "HA_PREVIOUS_HOST", "HA_PREVIOUS_PORT", "[[^id, ^host, ^port, ^database]] = fetch.()"} {
			if !bytes.Contains(script, []byte(must)) {
				t.Fatalf("missing %s", must)
			}
		}
	}
}

func TestVerifyIsReadOnly(t *testing.T) {
	script := VerifyScript()
	for _, must := range []string{"SET TRANSACTION READ ONLY", "NOT pg_is_in_recovery()", "HA_EXPECT_TENANT_ID", "[[^expected, ^host, ^port, ^database]]", "default_transaction_read_only", "Application.ensure_all_started(:postgrex)"} {
		if !bytes.Contains(script, []byte(must)) {
			t.Fatalf("missing %q", must)
		}
	}
	for _, denied := range []string{"FOR UPDATE", "Tenants.", "Application.ensure_all_started(:supavisor)", "HA_POOL_DRAINED", "pg_advisory"} {
		if bytes.Contains(script, []byte(denied)) {
			t.Fatalf("unexpected %q", denied)
		}
	}
}
