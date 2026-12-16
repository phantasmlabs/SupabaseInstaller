package socialstate

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/social"
)

type Ledger interface {
	social.Grants
	Close() error
	Sweep(context.Context) error
}

var unavailable = errors.New("grant quorum unavailable")

type quorum struct {
	endpoints []string
	client    *http.Client
	cipher    *secrets.Cipher
	prefix    string
	preferred atomic.Uint32
	admission chan struct{}
}

func Configured(path string, c *secrets.Cipher) (Ledger, error) {
	endpoints, epoch := os.Getenv("SOCIAL_ETCD_ENDPOINTS"), os.Getenv("SOCIAL_GRANT_EPOCH")
	if endpoints == "" && epoch == "" {
		return Open(path, c)
	}
	return openQuorum(endpoints, epoch, "/run/grant-tls", c)
}

func openQuorum(endpoints, epoch, dir string, c *secrets.Cipher) (*quorum, error) {
	raw, e := hex.DecodeString(epoch)
	if e != nil || len(raw) != 16 || c == nil {
		return nil, unavailable
	}
	hosts := strings.Split(endpoints, ",")
	seen := map[string]bool{}
	for _, v := range hosts {
		u, err := url.Parse(v)
		if err != nil || u.Hostname() == "" || u.Port() != "2379" || v != "https://"+u.Host || seen[u.Host] {
			return nil, unavailable
		}
		seen[u.Host] = true
	}
	if len(hosts) != 3 {
		return nil, unavailable
	}
	ca, err := os.ReadFile(filepath.Join(dir, "server-ca.crt"))
	pool := x509.NewCertPool()
	if err != nil || !pool.AppendCertsFromPEM(ca) {
		return nil, unavailable
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key"))
	if err != nil {
		return nil, unavailable
	}
	t := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, Certificates: []tls.Certificate{cert}}, IdleConnTimeout: 30 * time.Second}
	client := &http.Client{Transport: t, Timeout: 650 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &quorum{admission: make(chan struct{}, 1), endpoints: hosts, client: client, cipher: c, prefix: "/sbi/grants/" + epoch + "/"}, nil
}

func (q *quorum) Close() error { q.client.CloseIdleConnections(); return nil }

// Leases remove expired entries even while both Manager workers are offline.
func (q *quorum) Sweep(context.Context) error { return nil }

type obj = map[string]any

func (q *quorum) rpc(ctx context.Context, path string, in, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return unavailable
	}
	start := int(q.preferred.Load())
	for j := range q.endpoints {
		i := (start + j) % len(q.endpoints)
		req, err := http.NewRequestWithContext(ctx, "POST", q.endpoints[i]+"/v3/"+path, bytes.NewReader(data))
		if err != nil {
			return unavailable
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := q.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return unavailable
			}
			continue
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 128<<10))
		res.Body.Close()
		if err != nil || res.StatusCode != 200 {
			continue
		}
		var check struct {
			Header *struct {
				Revision string `json:"revision"`
			} `json:"header"`
		}
		if json.Unmarshal(body, &check) != nil || check.Header == nil || json.Unmarshal(body, out) != nil {
			return unavailable
		}
		q.preferred.Store(uint32(i))
		return nil
	}
	return unavailable
}

func (q *quorum) Ready(ctx context.Context) bool {
	return q.rpc(ctx, "kv/range", obj{"key": []byte(q.prefix + "guard")}, &struct{}{}) == nil
}

type payload struct {
	Expires int64
	Value   string
}

func (q *quorum) Issue(ctx context.Context, scope, value string, ttl time.Duration) (string, error) {
	if ttl != time.Minute && ttl != 5*time.Minute {
		return "", unavailable
	}
	key := rand.Text()
	path := q.prefix + "data/" + digest(scope) + "/" + digest(key)
	raw, _ := json.Marshal(payload{time.Now().Add(ttl).UnixMilli(), value})
	env, err := q.cipher.Encrypt(scope, path, raw)
	if err != nil {
		return "", err
	}
	blob, _ := json.Marshal(env)
	var lease struct{ ID string }
	select {
	case q.admission <- struct{}{}:
		defer func() { <-q.admission }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	count := func(prefix string) obj {
		return obj{"request_range": obj{"key": []byte(prefix + "/"), "range_end": []byte(prefix + "0"), "count_only": true}}
	}
	guard := []byte(q.prefix + "guard")
	for attempt := 0; attempt < 12; attempt++ {
		var result struct {
			Header    struct{ Revision string }
			Responses []struct {
				Range struct {
					Count int `json:"count,string"`
				} `json:"response_range"`
			}
		}
		err = q.rpc(ctx, "kv/txn", obj{"success": []obj{count(q.prefix + "data"), count(q.prefix + "data/" + digest(scope))}}, &result)
		if err != nil || len(result.Responses) != 2 {
			return "", unavailable
		}
		if result.Responses[0].Range.Count >= 10000 || result.Responses[1].Range.Count >= 2500 {
			return "", nil
		}
		if lease.ID == "" {
			if q.rpc(ctx, "lease/grant", obj{"TTL": int(ttl.Seconds())}, &lease) != nil || lease.ID == "" {
				return "", unavailable
			}
		}
		rev, err := strconv.ParseInt(result.Header.Revision, 10, 64)
		if err != nil || rev < 1 {
			return "", unavailable
		}
		// Serialize capacity admission across leaders. A lost response cannot put
		// the same key back after consumption: every successful put moves guard.
		txn := obj{"compare": []obj{
			{"key": guard, "target": "MOD", "result": "LESS", "mod_revision": strconv.FormatInt(rev+1, 10)},
			{"key": []byte(path), "target": "CREATE", "result": "EQUAL", "create_revision": "0"}},
			"success": []obj{{"request_put": obj{"key": guard, "value": []byte("1")}}, {"request_put": obj{"key": []byte(path), "value": blob, "lease": lease.ID}}}}
		var written struct{ Succeeded bool }
		if q.rpc(ctx, "kv/txn", txn, &written) != nil {
			return "", unavailable
		}
		if written.Succeeded {
			return key, nil
		}
	}
	return "", unavailable
}

func (q *quorum) Take(ctx context.Context, scope, key string) (string, error) {
	path := q.prefix + "data/" + digest(scope) + "/" + digest(key)
	var result struct {
		Prev []struct{ Value []byte } `json:"prev_kvs"`
	}
	// Delete and fetch in one linearizable operation. Losing the reply can
	// invalidate a login but must never authorize two callers.
	if q.rpc(ctx, "kv/deleterange", obj{"key": []byte(path), "prev_kv": true}, &result) != nil {
		return "", unavailable
	}
	if len(result.Prev) == 0 {
		return "", nil
	}
	var env secrets.Envelope
	if len(result.Prev) != 1 || json.Unmarshal(result.Prev[0].Value, &env) != nil {
		return "", unavailable
	}
	raw, err := q.cipher.Decrypt(scope, path, env)
	var p payload
	if err != nil || json.Unmarshal(raw, &p) != nil {
		return "", unavailable
	}
	if time.Now().UnixMilli() >= p.Expires {
		return "", nil
	}
	return p.Value, nil
}
