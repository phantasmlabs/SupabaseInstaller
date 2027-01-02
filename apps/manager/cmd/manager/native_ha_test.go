package main

import (
	"path/filepath"
	"testing"

	"supabase-manager/apps/manager/internal/store"
)

func TestNativeHASelection(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		seed string
		want bool
	}{
		{"fresh cluster", nil, "", false},
		{"K3s project", map[string]string{"MANAGER_PROJECT_ONLY": "1", "HA_ELASTIC_SNAPSHOT": "/run/sample", "HA_APP_SERVICES": "off"}, "", false},
		{"explicit", map[string]string{"SBI_NATIVE_HA": "1"}, "", false},
		{"existing policy", map[string]string{"HA_AUTOSCALE_SERVER": "existing"}, "", false},
		{"existing services", map[string]string{"HA_APP_SERVICES": "auth,storage"}, "", false},
		{"stale trust and social", map[string]string{"HA_AUTO_PREPARE_TRUST": "1", "HA_SOCIAL_SERVER_ID": "old"}, "", false},
		{"pending reservation", nil, `INSERT INTO ha_reservations VALUES ('00000000000000000000000000000001','{}','{}',1,900000000001)`, true},
		{"recovery only", map[string]string{"SBI_NATIVE_HA": "0"}, `INSERT INTO ha_recoveries(project_id,system_id,attempt,manifest_sha256,controller,witness,public_key,term,revision) VALUES ('p','1','t','hash','c','w',zeroblob(32),'term',1)`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if tc.seed != "" {
				if _, err = s.DB().Exec(tc.seed); err != nil {
					t.Fatal(err)
				}
			}
			got, _, err := nativeHAConfig(s.DB(), func(key string) string { return tc.env[key] })
			if err != nil || got != tc.want {
				t.Fatalf("native HA = %v, want %v, err=%v", got, tc.want, err)
			}
		})
	}
}

func TestNativeHAConfigIsolation(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	env := map[string]string{"SBI_NATIVE_HA": "0", "HA_AUTOSCALE_REST_RPS": "invalid", "HA_AUTOSCALE_FUNCTIONS_RPS": "100"}
	get := func(key string) string { return env[key] }
	enabled, policy, err := nativeHAConfig(s.DB(), func(key string) string {
		if key == "HA_AUTOSCALE_REST_RPS" || key == "HA_AUTOSCALE_FUNCTIONS_RPS" {
			t.Fatalf("inactive native HA read %s", key)
		}
		return get(key)
	})
	if enabled || err != nil || policy.Server != "" || policy.Rest != 0 || policy.Functions != 0 {
		t.Fatalf("inactive configuration: %v %+v %v", enabled, policy, err)
	}
	if _, err := s.DB().Exec(`INSERT INTO ha_reservations VALUES ('00000000000000000000000000000001','{}','{}',1,900000000001)`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := nativeHAConfig(s.DB(), get); err == nil {
		t.Fatal("active native HA accepted invalid configuration")
	}
	env["SBI_NATIVE_HA"] = "0"
	env["HA_AUTOSCALE_SERVER"] = "00000000000000000000000000000001"
	env["HA_EDGE_DIR"] = t.TempDir()
	env["HA_AUTOSCALE_REST_RPS"] = "42"
	enabled, policy, err = nativeHAConfig(s.DB(), get)
	if !enabled || err != nil || policy.Rest != 42 || policy.Functions != 100 || policy.Server != env["HA_AUTOSCALE_SERVER"] {
		t.Fatalf("legacy configuration: %v %+v %v", enabled, policy, err)
	}
	delete(env, "HA_AUTOSCALE_SERVER")
	if _, _, err := nativeHAConfig(s.DB(), get); err == nil {
		t.Fatal("existing native installation accepted nonzero targets without a server")
	}
}
