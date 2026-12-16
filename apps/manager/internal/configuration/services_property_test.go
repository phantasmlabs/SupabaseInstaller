package configuration

import "testing"

// 339a438. Check all subsets of real and helper services, rotating through each
// gateway spelling. Ignoring helpers must never hide a missing real service.
func TestPropertyServiceVerification(t *testing.T) {
	real := []string{"db", "rest", "auth", "functions", "storage", "realtime", "meta", "studio", "supavisor"}
	helpers := []string{"function-log-collector", "deno-cache", "auth-templates", "db-config", "logflare"}
	for mask := 0; mask < 1<<(len(real)+len(helpers)); mask++ {
		want, actual := []string{"api-gw"}, []string{[]string{"api-gw", "kong", "envoy", "caddy"}[mask%4]}
		for i, s := range real {
			if mask&(1<<i) != 0 {
				want = append(want, s)
				actual = append(actual, s)
			}
		}
		for i, s := range helpers {
			if mask&(1<<(len(real)+i)) != 0 {
				actual = append(actual, s)
			}
		}
		if !sameServices(actual, want) || sameServices(actual[1:], want) {
			t.Fatalf("service mismatch at mask %x", mask)
		}
	}
}
