package compose

import (
	"context"
	"os"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestLoginReportUsesFixedQuery(t *testing.T) {
	source, err := os.ReadFile("../../../web/src/features/authentication/social-audit.sql")
	if err != nil || string(source) != loginReportSQL || strings.TrimSuffix(strings.TrimSpace(loginReportSQL), ";") != contracts.LoginSQL() {
		t.Fatal("Web, HA and provisioner reports differ", err)
	}
	for _, raw := range []string{`[{"day_utc":"2026-12-15","provider":"custom:wechat","logins":2,"unique_users":1}]`, `[{"provider":"other"}]`, "null", "invalid"} {
		e := &sequenceExecutor{results: []executorResult{{output: []byte(raw)}}}
		report, err := NewRunner(e).LoginReport(context.Background(), ProjectRef{Slug: "bee"})
		if err == nil && (len(report.Days) != 1 || report.Days[0].Logins != 2) || err != nil && strings.Contains(raw, "wechat") {
			t.Fatalf("unexpected report %v", err)
		}
		if len(e.calls) != 1 || !strings.Contains(strings.Join(e.calls[0], " "), "BEGIN READ ONLY;") {
			t.Fatal("missing read-only transaction")
		}
	}
}
