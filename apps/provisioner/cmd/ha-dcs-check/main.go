// An isolated, short-lived client. Verify three distinct members of the same
// quorum using linearizable reads, not just process state or TCP reachability.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

type header struct {
	Cluster  string `json:"cluster_id"`
	Member   string `json:"member_id"`
	Revision string `json:"revision"`
}

func main() {
	if !healthy() {
		os.Exit(1)
	}
}
func healthy() bool {
	scope := os.Getenv("HA_SCOPE")
	if !regexp.MustCompile("^sbi-ha-[a-f0-9]{32}$").MatchString(scope) {
		return false
	}
	const dir = "/run/supabase-ha/tls/"
	cert, err := tls.LoadX509KeyPair(dir+"client.crt", dir+"client.key")
	if err != nil {
		return false
	}
	ca, err := os.ReadFile(dir + "server-ca.crt")
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return false
	}
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: roots, MinVersion: tls.VersionTLS12}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	return quorum(ctx, c, scope)
}
func quorum(ctx context.Context, c *http.Client, scope string) bool {
	key := base64.StdEncoding.EncodeToString([]byte("/service/" + scope + "/leader"))
	seen := map[string]bool{}
	cluster := ""
	for _, host := range []string{"dcs-a", "dcs-b", "dcs-c"} {
		req, err := http.NewRequestWithContext(ctx, "POST", "https://"+host+":2379/v3/kv/range", strings.NewReader(`{"key":"`+key+`","count_only":true}`))
		if err != nil {
			return false
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.Do(req)
		if err != nil {
			return false
		}
		var reply struct {
			Header header `json:"header"`
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 16384))
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || json.Unmarshal(data, &reply) != nil {
			return false
		}
		h := reply.Header
		if h.Member == "" || h.Member == "0" || h.Cluster == "" || h.Cluster == "0" || h.Revision == "" || seen[h.Member] || cluster != "" && cluster != h.Cluster {
			return false
		}
		seen[h.Member] = true
		cluster = h.Cluster
	}
	return true
}
