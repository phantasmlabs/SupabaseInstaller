package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type probe func(*http.Request) (*http.Response, error)

func (p probe) RoundTrip(r *http.Request) (*http.Response, error) { return p(r) }
func TestQuorumRequiresDistinctMembersOfOneCluster(t *testing.T) {
	for _, failure := range []string{"", "duplicate", "split", "offline", "malformed"} {
		n := 0
		client := &http.Client{Transport: probe(func(r *http.Request) (*http.Response, error) {
			n++
			if r.Method != "POST" || r.URL.Scheme != "https" || r.URL.Host != fmt.Sprintf("dcs-%c:2379", 'a'+n-1) || r.URL.Path != "/v3/kv/range" {
				t.Fatal("unexpected endpoint")
			}
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), "serializable") {
				t.Fatal("stale read requested")
			}
			cluster, member, status := 55, n, 200
			if n == 3 {
				switch failure {
				case "duplicate":
					member = 1
				case "split":
					cluster++
				case "offline":
					status = 503
				}
			}
			body := fmt.Sprintf(`{"header":{"member_id":"%d","cluster_id":"%d","revision":"1"}}`, member, cluster)
			if failure == "malformed" {
				body = "{}"
			}
			return &http.Response{Body: io.NopCloser(strings.NewReader(body)), StatusCode: status}, nil
		})}
		if quorum(t.Context(), client, "fixture") != (failure == "") {
			t.Fatal("wrong result", failure)
		}
	}
}
