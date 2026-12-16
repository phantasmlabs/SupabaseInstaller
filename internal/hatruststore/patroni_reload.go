package hatruststore

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

// PatroniRuntime is provided by the local owner of the SQL and Patroni
// processes. Both must use the same private pg-server files. Signal sends
// SIGHUP to that Patroni only. The caller serializes cluster maintenance.
type PatroniRuntime struct {
	Endpoint       netip.AddrPort
	SystemID, Role string
	Signal         func(context.Context) error
}

type patroniIdentity struct {
	roots       *x509.CertPool
	der         []byte
	host, scope string
}

func (p PatroniRuntime) probe(ctx context.Context, want patroniIdentity) bool {
	path := "/" + p.Role
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+p.Endpoint.String()+path, nil)
	if err != nil {
		return false
	}
	transport := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, ServerName: want.host, RootCAs: want.roots}}
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	res, err := transport.RoundTrip(req.WithContext(probe))
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.TLS == nil || len(res.TLS.PeerCertificates) == 0 || !bytes.Equal(res.TLS.PeerCertificates[0].Raw, want.der) {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 16385))
	return err == nil && len(raw) <= 16384 && p.validStatus(raw, want, time.Now().Unix())
}

func (p PatroniRuntime) validStatus(raw []byte, want patroniIdentity, now int64) bool {
	var st struct {
		State, Role string
		SystemID    string `json:"database_system_identifier"`
		Last        int64  `json:"dcs_last_seen"`
		Pause       bool
		Patroni     struct{ Scope, Name string }
	}
	if json.Unmarshal(raw, &st) != nil {
		return false
	}
	if st.Role == "master" {
		st.Role = "primary"
	}
	return !st.Pause && st.Last > 0 && st.Last <= now && now-st.Last <= 15 && st.State == "running" && st.Role == p.Role && st.SystemID == p.SystemID && st.Patroni.Name == want.host && st.Patroni.Scope == want.scope
}

// ReloadPatroni jointly rotates SQL and Patroni HTTPS. A failed API probe
// after publishing the new files triggers the same compensating reload on
// both processes. No REST password or new endpoint is accepted over the wire.
func (p PatroniRuntime) ReloadPatroni(ctx context.Context, s PostgresSeat, from, to ReloadPhase) error {
	if !adjacentReload(from, to) || p.Signal == nil || s.Runtime.Signal == nil || !p.Endpoint.Addr().IsLoopback() || p.Endpoint.Port() == 0 || p.Endpoint == s.Runtime.Endpoint || !contracts.ValidPGSystemID(p.SystemID) || (p.Role != "primary" && p.Role != "replica") {
		return errUnavailable
	}
	var identities [2]patroniIdentity
	for i, phase := range []ReloadPhase{from, to} {
		err := WithReloadFiles(ctx, s.Root, s.Pair, phase, func(f map[string][]byte) error {
			leaf, _ := pem.Decode(f["pg-server.crt"])
			roots := x509.NewCertPool()
			if leaf == nil || !roots.AppendCertsFromPEM(f["pg-ca.crt"]) {
				return errUnavailable
			}
			identities[i] = patroniIdentity{roots, bytes.Clone(leaf.Bytes), "pg-" + strings.ToLower(s.Pair.Current.Seat), s.Pair.Current.Scope}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if s.matches(ctx, to) {
		if !p.probe(ctx, identities[1]) {
			return ErrPostgresUnconfirmed
		}
		return nil
	}
	if !p.probe(ctx, identities[0]) {
		return errUnavailable
	}
	sql := s.Runtime.Signal
	s.Runtime.Signal = func(c context.Context) error {
		// Determine which side of the transaction is on disk, including a
		// rollback that started before the forward signal was ever delivered.
		want := identities[0]
		der, err := runtimeLeaf(s.Runtime.Dir)
		if err != nil {
			return errUnavailable
		}
		if bytes.Equal(der, identities[1].der) {
			want = identities[1]
		} else if !bytes.Equal(der, want.der) {
			return errUnavailable
		}
		if sql(c) != nil || p.Signal(c) != nil {
			return errUnavailable
		}
		for !p.probe(c, want) {
			select {
			case <-c.Done():
				return errUnavailable
			case <-time.After(75 * time.Millisecond):
			}
		}
		return nil
	}
	if err := s.ReloadStep(ctx, from, to); err != nil {
		return err
	}
	if !p.probe(ctx, identities[1]) {
		return ErrPostgresUnconfirmed
	}
	return nil
}

func runtimeLeaf(root string) ([]byte, error) {
	base, err := haagentfs.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer unix.Close(base)
	dir, err := haagentfs.PrivateDir(base, "tls", false)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dir)
	raw, err := haagentfs.ReadFile(dir, "pg-server.crt", 64<<10)
	leaf, _ := pem.Decode(raw)
	if err != nil || leaf == nil {
		return nil, errUnavailable
	}
	return leaf.Bytes, nil
}
