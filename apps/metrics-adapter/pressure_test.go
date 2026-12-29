package main

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestPressureRequiresBothSignalsOnOnePopulation(t *testing.T) {
	oldNS, oldProject := ns, project
	ns, project = "lab", "shop"
	defer func() { ns, project = oldNS, oldProject }()
	var pod resource
	var cpu cpuSample
	if err := json.Unmarshal([]byte(`{"metadata":{"namespace":"lab","name":"r","uid":"u","labels":{"app.kubernetes.io/component":"rest"},"ownerReferences":[{"kind":"ReplicaSet","controller":true,"uid":"rs"}]},"spec":{"containers":[{"name":"rest","resources":{"requests":{"cpu":"200m"}}}]},"status":{"conditions":[{"type":"Ready","status":"True"}]}}`), &pod); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"metadata":{"namespace":"lab","name":"r"},"window":"15s","containers":[{"name":"rest","usage":{"cpu":"80000000n"}}]}`), &cpu); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	pod.Metadata.CreationTimestamp = now.Add(-time.Minute)
	cpu.Timestamp = now.Add(-time.Second)
	pods := []resource{pod}
	rows := []object{{"describedObject": object{"kind": "Pod", "apiVersion": "v1", "uid": "u", "namespace": "lab", "name": "r"}, "value": "3000m"}}
	sample := func(c cpuSample) (inputs, bool) {
		return pressureSample(now, "rest", pods, rows, map[string]cpuSample{"r": c})
	}
	p, ok := sample(cpu)
	if !ok || p.CPU != 40 || p.Demand != 3 || !samePopulation("rest", pods, pods) {
		t.Fatalf("sample %+v", p)
	}
	replaced := pod
	replaced.Metadata.UID = "new"
	if samePopulation("rest", pods, []resource{replaced}) {
		t.Fatal("accepted replacement")
	}
	for _, mutate := range []func(*cpuSample){
		func(c *cpuSample) { c.Timestamp = now.Add(-time.Minute) },
		func(c *cpuSample) { c.Metadata.UID = "other" },
		func(c *cpuSample) { c.Window = "0s" },
		func(c *cpuSample) { c.Containers = nil },
	} {
		bad := cpu
		mutate(&bad)
		if _, ok := sample(bad); ok {
			t.Fatal("accepted stale/incomplete population")
		}
	}
	if _, ok := pressureSample(now, "rest", pods, nil, nil); ok {
		t.Fatal("absent demand became zero")
	}
	s := sampler{current: snapshot{At: now, Pressure: map[string]inputs{"rest": p}}}
	prefix := "/apis/" + group + "/namespaces/lab/pods/*/sbi_rest_pressure?labelSelector=" + url.QueryEscape("app.kubernetes.io/instance=shop,app.kubernetes.io/component=rest,app.kubernetes.io/managed-by=supabase-manager")
	check := func(sel string, code int, value string) {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", prefix+"&metricLabelSelector="+url.QueryEscape(sel), nil))
		if w.Code != code {
			t.Fatalf("selector %s returned %d", sel, w.Code)
		}
		if code != 200 {
			return
		}
		var v struct {
			Items []struct {
				Value    string
				Selector struct{ MatchLabels map[string]string }
			}
		}
		if json.Unmarshal(w.Body.Bytes(), &v) != nil || len(v.Items) != 1 || v.Items[0].Value != value || len(v.Items[0].Selector.MatchLabels) != 2 {
			t.Fatalf("bad metric %s", w.Body)
		}
	}
	check("cpu-target=80,demand-target=2", 200, "150000m")
	check("demand-target=20,cpu-target=50", 200, "80000m")
	check("cpu-target=50,cpu-target=50", 400, "")
	check("cpu-target=29,demand-target=2", 400, "")
	s.current.Pressure = nil
	check("cpu-target=80,demand-target=2", 503, "")
}
