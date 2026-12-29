package hapreflight

import (
	"context"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestAppBatch(t *testing.T) {
	for _, mode := range []string{"ok", "offline", "selection", "routes", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			var live []contracts.HAApp
			calls := ""
			start := func(_ context.Context, id, seat string) (contracts.HAApp, bool, error) {
				calls += seat
				a := contracts.HAApp{ID: seat, Seat: seat, ServerID: id, PrimaryID: "p", State: "running", RequireJWT: mode != "legacy"}
				if mode == "offline" && seat == "B" {
					return a, false, ErrAppFailed
				}
				live = append(live, a)
				return a, true, nil
			}
			rows, err := runAppBatch(t.Context(), "server", "ABC", true, func() bool { return mode != "selection" || calls == "" }, start, func(context.Context, string) ([]contracts.HAApp, error) {
				if mode == "routes" {
					return live[1:], nil
				}
				return live, nil
			})
			expected := map[string]string{"ok": "ABC", "offline": "AB", "selection": "A", "routes": "ABC", "legacy": "A"}
			if calls != expected[mode] || (mode == "ok") != (err == nil) || (mode == "ok") != (len(rows) == 3) {
				t.Fatal(calls, rows, err)
			}
		})
	}
}

func TestBatchReleasePin(t *testing.T) {
	a := []contracts.HAFunctionRelease{{Name: "hello", SHA256: "first"}}
	if !sameReleases(a, a) || sameReleases(a, nil) || sameReleases(nil, a) || sameReleases(a, []contracts.HAFunctionRelease{{Name: "hello", SHA256: "second"}}) {
		t.Fatal("wrong release accepted")
	}
}
