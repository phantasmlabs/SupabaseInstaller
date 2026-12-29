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
	s := &sampler{current: snapshot{At: time.Now(), Rows: map[string][]object{"sbi_rest_rps": {{"value": "1"}}}}}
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

func TestDemandPeerAggregation(t *testing.T) {
	const ip = "10.42.0.7"
	proxy := func(uid string, total, active int64) report {
		return report{uid, map[string]map[string]counters{
			"rest": {ip: {Total: total}}, "functions": {ip: {Active: active}},
		}}
	}
	pair := []report{proxy("a", 106, 1), proxy("b", 202, 2)}
	s := &sampler{prev: map[string]int64{"a/p": 100, "b/p": 200}}
	check := func(rows []report, role, want string) {
		t.Helper()
		got, ok := s.combine(rows, role, "p", ip, 4, map[string]int64{})
		if got != want || ok != (want != "") {
			t.Fatalf("got %q %v, want %q", got, ok, want)
		}
	}
	check(pair, "functions", "3")
	check(pair, "rest", "2000m")
	check(pair[:1], "functions", "1")
	check(pair[:1], "rest", "1500m")
	check([]report{pair[0], proxy("c", 999, 1)}, "rest", "")
	check([]report{pair[0], proxy("b", 199, 1)}, "rest", "")
	delete(pair[1].Hosts["functions"], ip)
	check(pair, "functions", "")
}

func TestDemandRejectsReplacedPeer(t *testing.T) {
	t.Setenv("POD_UID", "own")
	t.Setenv("METER_UID", "expected")
	var pod resource
	pod.Metadata.Labels = map[string]string{"app.kubernetes.io/component": "demand"}
	pod.Metadata.UID = "other"
	if _, err := (&sampler{}).reports([]resource{pod}, map[string]string{}); err == nil {
		t.Fatal("foreign pod accepted")
	}
}
