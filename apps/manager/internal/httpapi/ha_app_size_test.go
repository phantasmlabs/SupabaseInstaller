package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"supabase-manager/internal/contracts"
)

func TestAppReplicaRoute(t *testing.T) {
	mux := http.NewServeMux()
	const id = "1234567890abcdef1234567890abcdef"
	calls := 0
	registerDelivery(http.NewServeMux(), mux, http.NotFoundHandler(), func(http.ResponseWriter, *http.Request) bool { return false }, deliveryEndpoints[contracts.HAApp]{
		collection: "apps", resource: "apps/{seat}", allowSeatA: true,
		createSeat: func(context.Context, string, string) (contracts.HAApp, bool, error) { panic("default install") },
		createSized: func(_ context.Context, server, seat string, rest, functions int) (contracts.HAApp, bool, error) {
			calls++
			if server != id || seat != "A" || rest != 2 || functions != 1 {
				t.Fatal(server, seat, rest, functions)
			}
			return contracts.HAApp{Rest: rest, Functions: functions}, true, nil
		},
	})
	for _, tc := range []struct {
		body, suffix string
		status       int
	}{
		{`{"rest":2,"functions":1}`, "", 201},
		{`{"rest":2,"functions":1}`, "?extra=1", 400},
		{`{"rest":2,"functions":1,"functions":3}`, "", 400},
		{`{"rest":2,"functions":1,"extra":1}`, "", 400},
		{`{"rest":101,"functions":1}`, "", 400},
		{`{"rest":1}`, "", 400},
	} {
		r := httptest.NewRequest("POST", "/api/ha/servers/"+id+"/apps/A/replicas"+tc.suffix, strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatal(tc, w.Code, w.Body.String())
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}
