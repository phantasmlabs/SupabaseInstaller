package capacity

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMixAndAcknowledgedIDs(t *testing.T) {
	lastID := SeedRows
	for round := range 3 {
		counts := map[string]int{}
		for i := range Requests {
			a := Next(round*Requests + i)
			counts[a.Kind]++
			switch a.Kind {
			case Write:
				lastID++
				if a.ID != lastID {
					t.Fatalf("write id %d, want %d", a.ID, lastID)
				}
			case Read:
				if a.ID < 1 || a.ID > SeedRows {
					t.Fatalf("read outside of fixture: %d", a.ID)
				}
			}
		}
		if counts[Read] != 24000 || counts[Settings] != 3000 || counts[Write] != 3000 {
			t.Fatalf("workload changed: %v", counts)
		}
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProbeRejectsWrongContentAndStatusWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		a          Action
		code       int
		body, want string
	}{
		{Next(0), 200, `[{"id":1,"total_cents":37}]`, ""},
		{Next(0), 200, `[{"id":1,"total_cents":38}]`, "order_mismatch"},
		{Next(0), 200, `[]`, "order_mismatch"},
		{Action{Kind: Read}, 200, `[]`, ""},
		{Action{Kind: Read}, 200, `null`, "order_mismatch"},
		{Action{Kind: Read}, 200, `[{"id":0,"total_cents":0}]`, "order_mismatch"},
		{Next(8), 200, `{"external":{"google":false}}`, ""},
		{Next(8), 200, `{}`, "settings_mismatch"},
		{Next(9), 201, `[{"id":10001,"total_cents":70037}]`, ""},
		{Next(9), 503, "", "http_503"},
	} {
		calls := 0
		p := Probe{Client: &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Host != "127.0.0.1:8088" || r.Header.Get("apikey") != "anon" || r.Header.Get("Authorization") != "Bearer anon" {
				t.Fatal("unexpected request")
			}
			if tc.a.Kind == Write && (r.Method != "POST" || r.Header.Get("Prefer") != "return=representation") {
				t.Fatal("wrong write request")
			}
			return &http.Response{StatusCode: tc.code, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})}, Port: 8088, Anon: "anon"}
		if got := p.Do(context.Background(), tc.a); got != tc.want || calls != 1 {
			t.Fatalf("got %s, want %s, calls %d", got, tc.want, calls)
		}
	}
}

func TestPercentilesIncludeFailuresAndUseNearestRank(t *testing.T) {
	var observations []observation
	for i := 100; i > 0; i-- {
		o := observation{elapsed: time.Duration(i) * time.Millisecond}
		if i > 98 {
			o.failure = "transport"
		}
		observations = append(observations, o)
	}
	if got := summarize(observations); got != (Stats{100, 2, 50, 95, 99}) {
		t.Fatalf("stats %+v", got)
	}
	p := Probe{Client: &http.Client{Transport: transport(func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("unreachable") })}}
	stage := p.Run(t.Context(), 16, 0)
	if stage.Failures != Requests || stage.ErrorRate != 1 || stage.SuccessfulRPS != 0 || stage.Errors["transport"] != Requests || stage.ByAction[Write].Failures != 3000 {
		t.Fatalf("failed stage %+v", stage)
	}
}
