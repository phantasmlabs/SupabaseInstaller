package hawitness

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json/v2"
	"io"
	"net/http"

	"supabase-manager/internal/hapgprimary"
)

// The management plane must independently inspect the locked device on every
// request. A response is bound to one call, never a cached monitoring sample.
type management struct {
	address   string
	transport *http.Transport
}

func newManagement(endpoint endpoint, client credential) (*management, error) {
	addr, pin, err := endpoint.validate()
	if err != nil || pin == sha256.Sum256(client.pair.Certificate[0]) {
		return nil, invalid
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: client.roots, ServerName: endpoint.ServerName, Certificates: []tls.Certificate{client.pair},
		VerifyConnection: func(s tls.ConnectionState) error {
			if len(s.VerifiedChains) == 0 || sha256.Sum256(s.PeerCertificates[0].Raw) != pin {
				return invalid
			}
			return nil
		}}
	return &management{addr.String(), &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 4096}}, nil
}

type query struct {
	Nonce  string
	Target hapgprimary.PowerTarget
	HoldID string
}

type reply[T any] struct {
	Nonce  string
	Result T
}

func request[T any](ctx context.Context, m *management, operation string, q query) (T, error) {
	var zero T
	q.Nonce = rand.Text()
	body, err := json.Marshal(q)
	if err != nil {
		return zero, invalid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+m.address+"/internal/v1/ha/"+operation, bytes.NewReader(body))
	if err != nil {
		return zero, invalid
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cache-Control", "no-store")
	resp, err := m.transport.RoundTrip(req)
	if err != nil {
		return zero, invalid
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return zero, invalid
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16385))
	var out reply[T]
	if err != nil || len(raw) > 16384 || json.Unmarshal(raw, &out, json.RejectUnknownMembers(true)) != nil || out.Nonce != q.Nonce || ctx.Err() != nil {
		return zero, invalid
	}
	return out.Result, nil
}

func (m *management) Inspect(ctx context.Context, t hapgprimary.PowerTarget) (hapgprimary.PowerState, error) {
	return request[hapgprimary.PowerState](ctx, m, "power-state", query{Target: t})
}

func (m *management) ReadFinalWAL(ctx context.Context, t hapgprimary.PowerTarget, hold string) (hapgprimary.OfflineFlush, error) {
	return request[hapgprimary.OfflineFlush](ctx, m, "final-wal", query{Target: t, HoldID: hold})
}
