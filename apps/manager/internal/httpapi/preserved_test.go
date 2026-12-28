package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPreservedRoutes(t *testing.T) {
	h := preservedGuard(map[string]bool{"p_1": true}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for _, u := range []string{"p_1", "p_1/", "p_1/restart", "%70_1/functions/test", "p_1/backups", "p_1/configuration/auth", "p_1/secrets/password/reveal", "p_1/workspace/cleanup", "p_10/start"} {
		for _, method := range []string{"GET", "DELETE", "PATCH", "POST"} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(method, "/api/projects/"+u, nil))
			want := http.StatusLocked
			if u == "p_10/start" {
				want = 204
			}
			if w.Code != want {
				t.Fatalf("%s %s got %d", method, u, w.Code)
			}
		}
	}
}

func TestRecoveryRouting(t *testing.T) {
	mux := http.NewServeMux()
	registerRecovery(mux, "")
	h := preservedGuard(map[string]bool{"archived": true}, mux)
	for path, want := range map[string]int{"/api/recovery/archived": 423, "/api/recovery/%61rchived": 423, "/api/recovery/ha.k3s-old": 404, "/api/recovery/local": 200} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != want {
			t.Errorf("%s got %d, want %d", path, w.Code, want)
		}
	}
}
