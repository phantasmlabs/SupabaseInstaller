package nodeapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"supabase-manager/internal/hatruststore"
)

func (j jointReload) voters(local string) (map[uint64]string, error) {
	if len(j.Voters) != 2 || j.Voters[0].Address == j.Voters[1].Address {
		return nil, errReloadPin
	}
	expected := map[uint64]string{j.Member: "dcs-" + strings.ToLower(local)}
	names := map[string]bool{local: true}
	for _, v := range j.Voters {
		a := v.Address.Addr()
		if v.ID == 0 || expected[v.ID] != "" || names[v.Seat] || (v.Seat != "A" && v.Seat != "B" && v.Seat != "C") ||
			!a.Is4() || !a.IsPrivate() || v.Address.Port() == 0 {
			return nil, errReloadPin
		}
		names[v.Seat] = true
		expected[v.ID] = "dcs-" + strings.ToLower(v.Seat)
	}
	return expected, nil
}

func (j jointReload) probe(ctx context.Context, seat hatruststore.PostgresSeat, q PostgresReloadRequest) (func(context.Context) error, error) {
	expected, err := j.voters(q.Pair.Current.Seat)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	var cert tls.Certificate
	// Resolve before ReloadEtcd takes the trust lock. Other members can be
	// on either adjacent phase. Use the source client until the seat advances.
	err = hatruststore.WithReloadFiles(ctx, seat.Root, q.Pair, q.From, func(files map[string][]byte) error {
		if !roots.AppendCertsFromPEM(files["server-ca.crt"]) {
			return errReloadPin
		}
		var e error
		cert, e = tls.X509KeyPair(files["client.crt"], files["client.key"])
		return e
	})
	if err != nil {
		return nil, err
	}
	return func(c context.Context) error {
		for _, v := range j.Voters {
			tr := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}, RootCAs: roots, ServerName: expected[v.ID]}}
			for _, path := range []string{"/v3/kv/range", "/v3/cluster/member/list"} {
				body := "{}"
				if path == "/v3/kv/range" {
					body = `{"key":"Lw==","count_only":true}`
				}
				deadline, cancel := context.WithTimeout(c, 2*time.Second)
				req, e := http.NewRequestWithContext(deadline, "POST", "https://"+v.Address.String()+path, strings.NewReader(body))
				if e != nil {
					cancel()
					return errReloadPin
				}
				req.Header.Set("Content-Type", "application/json")
				res, e := tr.RoundTrip(req)
				if e != nil {
					cancel()
					return errReloadPin
				}
				data, e := io.ReadAll(io.LimitReader(res.Body, 16385))
				res.Body.Close()
				cancel()
				if e != nil || len(data) > 16384 || res.StatusCode != 200 || !validVoter(data, j.Cluster, v.ID, expected, path == "/v3/cluster/member/list") {
					return errReloadPin
				}
			}
		}
		return nil
	}, nil
}

func validVoter(data []byte, cluster, member uint64, expected map[uint64]string, list bool) bool {
	var r struct {
		Header struct {
			Cluster  uint64 `json:"cluster_id,string"`
			Member   uint64 `json:"member_id,string"`
			Revision uint64 `json:"revision,string"`
		} `json:"header"`
		Members []struct {
			ID      uint64 `json:"ID,string"`
			Name    string `json:"name"`
			Learner bool   `json:"isLearner"`
		} `json:"members"`
	}
	if json.Unmarshal(data, &r) != nil || r.Header.Cluster != cluster || r.Header.Member != member || r.Header.Revision == 0 {
		return false
	}
	if !list {
		return true
	}
	seen := map[uint64]bool{}
	for _, m := range r.Members {
		if m.Learner || m.Name == "" || expected[m.ID] != m.Name || seen[m.ID] {
			return false
		}
		seen[m.ID] = true
	}
	return len(seen) == 3
}
