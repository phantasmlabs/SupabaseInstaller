// Package capacity replays a fixed workload against a disposable standalone
// project. Only the test harness supplies a loopback port and an anonymous key.
package capacity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	SeedRows = 10000
	Requests = 30000
	Read     = "orderRead"
	Write    = "orderCreate"
	Settings = "authSettings"
)

// A write is always a new order. Its value can also be checked independently
// in PostgreSQL. Reads only address the original dataset.
type Order struct {
	ID    int `json:"id"`
	Cents int `json:"total_cents"`
}

type Action struct {
	Kind string
	Order
}

func Next(i int) Action {
	var id int
	kind := Read
	switch i % 10 {
	case 8:
		return Action{Kind: Settings}
	case 9:
		kind = Write
		id = SeedRows + 1 + i/10
	default:
		id = 1 + (i*7919)%SeedRows
	}
	return Action{kind, Order{id, id * 37 % 100000}}
}

type Probe struct {
	Client *http.Client
	Port   int
	Anon   string
}

// Do never retries writes or records headers, URLs, response bodies or secrets.
func (p Probe) Do(ctx context.Context, a Action) string {
	base := "http://127.0.0.1:" + strconv.Itoa(p.Port)
	path := "/rest/v1/manager_capacity_orders"
	method, status := http.MethodGet, http.StatusOK
	var body io.Reader
	switch a.Kind {
	case Settings:
		path = "/auth/v1/settings"
	case Read:
		path += "?select=id,total_cents&id=eq." + strconv.Itoa(a.ID)
	case Write:
		method, status = http.MethodPost, http.StatusCreated
		data, _ := json.Marshal(a.Order)
		body = bytes.NewReader(data)
	default:
		return "invalid_action"
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return "request"
	}
	req.Header.Set("apikey", p.Anon)
	req.Header.Set("Authorization", "Bearer "+p.Anon)
	if a.Kind == Write {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Prefer", "return=representation")
	}
	res, err := p.Client.Do(req)
	if err != nil {
		return "transport"
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	if err != nil || len(data) > 65536 {
		return "body"
	}
	if res.StatusCode != status {
		return fmt.Sprintf("http_%d", res.StatusCode)
	}
	if a.Kind == Settings {
		var settings struct {
			External map[string]bool `json:"external"`
		}
		if json.Unmarshal(data, &settings) != nil || len(settings.External) == 0 {
			return "settings_mismatch"
		}
		return ""
	}
	var orders []Order
	if json.Unmarshal(data, &orders) != nil || orders == nil {
		return "order_mismatch"
	}
	// Row zero exists but must be hidden by the fixture's RLS policy.
	if a.Kind == Read && a.ID == 0 && len(orders) == 0 {
		return ""
	}
	if a.ID == 0 || len(orders) != 1 || orders[0] != a.Order {
		return "order_mismatch"
	}
	return ""
}

type Stats struct {
	Requests int     `json:"requests"`
	Failures int     `json:"failures"`
	P50      float64 `json:"p50Ms"`
	P95      float64 `json:"p95Ms"`
	P99      float64 `json:"p99Ms"`
}

type Stage struct {
	Workers       int     `json:"workers"`
	Seconds       float64 `json:"seconds"`
	SuccessfulRPS float64 `json:"successfulRps"`
	ErrorRate     float64 `json:"errorRate"`
	Stats
	ByAction map[string]Stats `json:"byAction"`
	Errors   map[string]int   `json:"errors,omitempty"`
}

type observation struct {
	kind, failure string
	elapsed       time.Duration
}

func summarize(samples []observation) Stats {
	stat := Stats{Requests: len(samples)}
	times := make([]time.Duration, len(samples))
	for i, sample := range samples {
		times[i] = sample.elapsed
		if sample.failure != "" {
			stat.Failures++
		}
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	percentile := func(n int) float64 {
		index := (len(times)*n+99)/100 - 1
		return float64(times[index].Microseconds()) / 1000
	}
	stat.P50, stat.P95, stat.P99 = percentile(50), percentile(95), percentile(99)
	return stat
}

// Run is a closed-loop test with one in-flight request per worker. start
// advances between stages, keeping writes unique even across concurrency levels.
func (p Probe) Run(ctx context.Context, workers, start int) Stage {
	samples := make([]observation, Requests)
	var cursor atomic.Int64
	var wg sync.WaitGroup
	begin := time.Now()
	for range workers {
		wg.Go(func() {
			for {
				i := int(cursor.Add(1)) - 1
				if i >= len(samples) {
					return
				}
				action := Next(start + i)
				now := time.Now()
				failure := p.Do(ctx, action)
				samples[i] = observation{action.Kind, failure, time.Since(now)}
			}
		})
	}
	wg.Wait()
	seconds := time.Since(begin).Seconds()
	stage := Stage{Workers: workers, Seconds: seconds, Stats: summarize(samples), ByAction: map[string]Stats{}, Errors: map[string]int{}}
	groups := map[string][]observation{}
	for _, sample := range samples {
		groups[sample.kind] = append(groups[sample.kind], sample)
		if sample.failure != "" {
			stage.Errors[sample.failure]++
		}
	}
	for kind, group := range groups {
		stage.ByAction[kind] = summarize(group)
	}
	stage.SuccessfulRPS = math.Round(float64(Requests-stage.Failures)/seconds*100) / 100
	stage.ErrorRate = float64(stage.Failures) / Requests
	return stage
}
