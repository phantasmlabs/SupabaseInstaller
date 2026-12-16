package haapps

import (
	"slices"
	"testing"
)

func TestPostgRESTRecoveryPolicy(t *testing.T) {
	q := request(t)
	for entry, want := range map[string]string{"postgrest": "unless-stopped", authEntry: "no", "/bin/sh": "no", "/app/bin/supavisor": "no"} {
		m := member{entry: entry}
		_, args := m.create(q)
		if !slices.Contains(args, "--restart="+want) {
			t.Errorf("unexpected restart policy for %s", entry)
		}
	}
}
