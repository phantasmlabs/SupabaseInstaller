package main

import (
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A native multi-metric HPA can grow on just one surviving metric. Emit
// exactly one target-normalized value, only for a complete, UID-pinned set.
var pressureRoles = map[string]string{"sbi_rest_pressure": "rest", "sbi_functions_pressure": "functions"}
var decimal = regexp.MustCompile(`^([0-9]{1,15}(?:[.][0-9]{1,9})?)([num]?)$`)

type cpuSample struct {
	Metadata   struct{ Name, Namespace, UID string }
	Timestamp  time.Time
	Window     string
	Containers []struct {
		Name  string
		Usage struct{ CPU string }
	}
}

type inputs struct {
	CPU, Demand float64
	Oldest      time.Time
	Rows        []object
}

func quantity(raw string) (float64, bool) {
	parts := decimal.FindStringSubmatch(raw)
	if parts == nil {
		return 0, false
	}
	v, e := strconv.ParseFloat(parts[1], 64)
	v *= map[string]float64{"": 1, "m": .001, "u": .000001, "n": .000000001}[parts[2]]
	return v, e == nil && v >= 0 && v <= 1e9
}

func (s *sampler) pressureInputs(pods []resource, next snapshot) map[string]inputs {
	result := map[string]inputs{}
	var metrics struct {
		Metadata struct{ Continue string }
		Items    []cpuSample
	}
	selector := url.QueryEscape("app.kubernetes.io/instance=" + project + ",app.kubernetes.io/managed-by=supabase-manager")
	if s.get("/apis/metrics.k8s.io/v1beta1/namespaces/"+ns+"/pods?labelSelector="+selector, &metrics) != nil || metrics.Metadata.Continue != "" {
		return result
	}
	usage := map[string]cpuSample{}
	for _, item := range metrics.Items {
		if _, ok := usage[item.Metadata.Name]; ok || item.Metadata.Namespace != ns {
			return result
		}
		usage[item.Metadata.Name] = item
	}
	// PodMetrics may omit UID. In that case the full measurement window
	// must belong to the same live Pod generation on both sides of the read.
	var current struct {
		Metadata struct{ Continue string }
		Items    []resource
	}
	if s.get("/api/v1/namespaces/"+ns+"/pods?labelSelector="+selector, &current) != nil || current.Metadata.Continue != "" {
		return result
	}
	for raw, role := range roles {
		rows := next.Rows[raw]
		if len(rows) == 0 || !samePopulation(role, pods, current.Items) {
			continue
		}
		var dep struct {
			Metadata struct {
				UID, Namespace, Name, DeletionTimestamp string
				Generation                              int64
			}
			Spec   struct{ Replicas int }
			Status struct {
				Replicas, ReadyReplicas, UpdatedReplicas int
				ObservedGeneration                       int64
			}
		}
		name := project + "-" + role
		if s.get("/apis/apps/v1/namespaces/"+ns+"/deployments/"+name, &dep) != nil ||
			dep.Metadata.UID == "" || dep.Metadata.UID != deploymentUID(role) || dep.Metadata.Namespace != ns || dep.Metadata.Name != name ||
			dep.Metadata.DeletionTimestamp != "" || dep.Metadata.Generation < 1 || dep.Metadata.Generation != dep.Status.ObservedGeneration ||
			dep.Spec.Replicas != len(rows) || dep.Status.Replicas != len(rows) || dep.Status.ReadyReplicas != len(rows) || dep.Status.UpdatedReplicas != len(rows) {
			continue
		}
		if sample, ok := pressureSample(next.At, role, pods, rows, usage); ok {
			result[role] = sample
		}
	}
	return result
}

func samePopulation(role string, before, after []resource) bool {
	pins := map[string]resource{}
	for _, p := range before {
		if p.Metadata.Labels["app.kubernetes.io/component"] != role {
			continue
		}
		if _, ok := pins[p.Metadata.Name]; ok || p.Metadata.Namespace != ns || p.Metadata.UID == "" || !p.ready() || p.owner("ReplicaSet") == "" {
			return false
		}
		pins[p.Metadata.Name] = p
	}
	if len(pins) == 0 {
		return false
	}
	for _, p := range after {
		if p.Metadata.Labels["app.kubernetes.io/component"] != role {
			continue
		}
		old, ok := pins[p.Metadata.Name]
		if !ok || p.Metadata.UID != old.Metadata.UID || p.Metadata.Namespace != ns || p.owner("ReplicaSet") != old.owner("ReplicaSet") ||
			!p.ready() || p.Status.PodIP != old.Status.PodIP || p.Spec.NodeName != old.Spec.NodeName ||
			len(p.Spec.Containers) != 1 || len(old.Spec.Containers) != 1 || p.Spec.Containers[0] != old.Spec.Containers[0] {
			return false
		}
		delete(pins, p.Metadata.Name)
	}
	return len(pins) == 0
}

func pressureSample(now time.Time, role string, pods []resource, rows []object, usage map[string]cpuSample) (inputs, bool) {
	bad := inputs{}
	if len(rows) == 0 {
		return bad, false
	}
	owned := map[string]resource{}
	for _, pod := range pods {
		if pod.Metadata.Labels["app.kubernetes.io/component"] != role {
			continue
		}
		if _, ok := owned[pod.Metadata.Name]; ok || !pod.ready() || pod.Metadata.Namespace != ns || pod.Metadata.UID == "" {
			return bad, false
		}
		owned[pod.Metadata.Name] = pod
	}
	if len(owned) != len(rows) {
		return bad, false
	}
	var used, requested, demand float64
	oldest := now
	for _, row := range rows {
		ref, ok := row["describedObject"].(object)
		if !ok {
			return bad, false
		}
		name, _ := ref["name"].(string)
		pod, found := owned[name]
		sample, seen := usage[name]
		window, err := time.ParseDuration(sample.Window)
		if !found || !seen || ref["uid"] != pod.Metadata.UID || sample.Metadata.Name != name || sample.Metadata.Namespace != ns ||
			ref["namespace"] != ns || ref["kind"] != "Pod" || ref["apiVersion"] != "v1" ||
			sample.Metadata.UID != "" && sample.Metadata.UID != pod.Metadata.UID || len(sample.Containers) != 1 || len(pod.Spec.Containers) != 1 ||
			sample.Containers[0].Name != role || pod.Spec.Containers[0].Name != role || pod.Metadata.CreationTimestamp.IsZero() ||
			err != nil || window <= 0 || window > 60*time.Second || sample.Timestamp.Add(-window).Before(pod.Metadata.CreationTimestamp) ||
			now.Sub(sample.Timestamp) > 60*time.Second || sample.Timestamp.Sub(now) > 5*time.Second {
			return bad, false
		}
		delete(owned, name)
		if sample.Timestamp.Before(oldest) {
			oldest = sample.Timestamp
		}
		value, _ := row["value"].(string)
		hit, a := quantity(value)
		cpu, b := quantity(sample.Containers[0].Usage.CPU)
		req, c := quantity(pod.Spec.Containers[0].Resources.Requests.CPU)
		if !a || !b || !c || req <= 0 {
			return bad, false
		}
		used += cpu
		requested += req
		demand += hit
	}
	return inputs{CPU: 100 * used / requested, Demand: demand / float64(len(rows)), Oldest: oldest, Rows: rows}, true
}

func pressureSelector(selector string) (int, int, bool) {
	values := map[string]int{}
	for _, field := range strings.Split(selector, ",") {
		k, v, ok := strings.Cut(field, "=")
		n, e := strconv.Atoi(v)
		if !ok || e != nil || n < 1 || strconv.Itoa(n) != v || values[k] != 0 {
			return 0, 0, false
		}
		values[k] = n
	}
	cpu, demand := values["cpu-target"], values["demand-target"]
	return cpu, demand, len(values) == 2 && 30 <= cpu && cpu <= 90 && demand > 0 && demand <= 100000
}

func (p inputs) metric(metric string, cpu, demand int, now time.Time) []object {
	if p.Oldest.IsZero() || now.Sub(p.Oldest) > 60*time.Second || p.Oldest.Sub(now) > 5*time.Second || cpu <= 0 || demand <= 0 {
		return nil
	}
	// Apply the maximum to the aggregate ratios, not each Pod individually.
	// Repeating the result makes AverageValue correct even with uneven routing.
	pressure := math.Max(p.CPU/float64(cpu), p.Demand/float64(demand))
	if pressure < 0 || pressure > 1e9 || math.IsNaN(pressure) {
		return nil
	}
	value := fmt.Sprintf("%.0fm", math.Ceil(pressure*100000))
	labels := map[string]string{"cpu-target": strconv.Itoa(cpu), "demand-target": strconv.Itoa(demand)}
	var rows []object
	for _, row := range p.Rows {
		rows = append(rows, object{"metricName": metric, "describedObject": row["describedObject"], "timestamp": p.Oldest.UTC().Format(time.RFC3339Nano), "value": value, "selector": object{"matchLabels": labels}})
	}
	return rows
}
