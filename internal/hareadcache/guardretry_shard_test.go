package hareadcache

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
)

func TestCatalogShardPrimary(t *testing.T) {
	const guard = `{"code":"PT503","message":"Replica read unavailable"}`
	for _, tc := range []struct {
		name, body, retry           string
		ready                       bool
		primaryStatus, wantReplicas int
	}{
		{"lag", guard, "0", true, 200, 2},
		{"empty", "", "", true, 200, 1},
		{"primary unavailable", guard, "", true, 503, 2},
		{"overload", "", "1", true, 0, 1},
		{"unclassified", "upstream refused", "", true, 0, 1},
		{"lost watch", "", "", false, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPolicyFixture()
				r := policyRequest(p)
				r.RequestURI = ""
				r.URL.Scheme = "http"
				r.URL.Host = "gw:8080"
				r.Host = r.URL.Host
				token := r.Header.Get("Authorization")
				var replicas, primaries int
				current := &url.URL{Scheme: "http", Host: "rest-a-1:3000"}
				c := &Proxy{ready: tc.ready, p6: true, policy: p, ShardPrimary: current}
				c.pool = &ReadPool{home: r.Host, gateways: []readGateway{{host: "gw:8080"}}}
				c.pool.next = limitOrigin(func(out *http.Request) (*http.Response, error) {
					if out.URL.Host == current.Host {
						primaries++
						if out.Host != current.Host || out.URL.Path != "/sbi_products" || out.URL.RawQuery != policyPage || out.Header.Get("X-SBI-Read-Consistency") != "" || out.Header.Get("Authorization") != token {
							t.Fatal("lost identity or incorrect primary path")
						}
						return &http.Response{StatusCode: tc.primaryStatus, Body: http.NoBody}, nil
					}
					replicas++
					if out.URL.Host != "gw:8080" || out.URL.Path != "/rest/v1/sbi_products" || out.Header.Get("X-SBI-Read-Consistency") != "eventual" {
						t.Fatal("unexpected replica request")
					}
					h := http.Header{}
					if tc.retry != "" {
						h.Set("Retry-After", tc.retry)
					}
					return &http.Response{StatusCode: 503, Header: h, ContentLength: int64(len(tc.body)), Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				})
				c.limits = NewLimits(1, 1)
				c.transport = c.limits.Wrap(c.pool)
				res, err := c.catalogFetch(r)
				if err != nil {
					t.Fatal(err)
				}
				res.Body.Close()
				want, expected := 0, 503
				if tc.primaryStatus != 0 {
					want, expected = 1, tc.primaryStatus
				}
				stats := c.limits.Stats()["read"]
				if replicas != tc.wantReplicas || primaries != want || res.StatusCode != expected || stats.Active != 0 || int(stats.Admitted) != replicas+primaries || r.Header.Get("X-SBI-Read-Consistency") != "eventual" {
					t.Fatalf("replicas=%d primaries=%d status=%d stats=%+v", replicas, primaries, res.StatusCode, stats)
				}
			})
		})
	}
}
