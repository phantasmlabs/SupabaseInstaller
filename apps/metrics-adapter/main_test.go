package main

import (
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestDemandBoundSelectorAndFreshness(t *testing.T) {
	oldNS, oldProject := ns, project
	defer func() { ns, project = oldNS, oldProject }()
	ns, project = "lab", "shop"
	s := &sampler{current: snapshot{time.Now(), map[string][]object{"sbi_rest_rps": {{"value": "1"}}}}}
	query := "/apis/" + group + "/namespaces/lab/pods/*/sbi_rest_rps?labelSelector="
	sel := url.QueryEscape("app.kubernetes.io/instance=shop,app.kubernetes.io/component=rest,app.kubernetes.io/managed-by=supabase-manager")
	check := func(path string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Fatalf("status %d want %d", w.Code, want)
		}
	}
	check(query+sel, 200)
	check(query+sel+"x", 400)
	check(query, 400)
	check(query+sel+"&metricLabelSelector=other", 404)
	s.current.At = time.Now().Add(-time.Minute)
	check(query+sel, 503)
}
