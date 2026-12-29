package hatruststore

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haagentfs"
)

// EtcdRuntime is local trusted configuration. Stop must be idempotent and
// wait for exit. Start must reuse the same data and Dir/tls private copies.
// PeersReady must independently verify both other voters of this cluster.
// The caller serializes maintenance across seats and owns this runtime.
type EtcdRuntime struct {
	Dir                     string
	Client, Peer            netip.AddrPort
	Cluster, Member         uint64
	PeersReady, Stop, Start func(context.Context) error
}

var ErrEtcdUnconfirmed = errors.New("etcd member certificate state unconfirmed")
var etcdRuntimeFiles = []string{"client-ca.crt", "peer-ca.crt", "server.crt", "server.key", "peer.crt", "peer.key", "gateway.crt", "gateway.key"}

// ReloadEtcd changes one adjacent phase. etcd caches CA pools and its own
// gateway client, so leaf-file replacement alone is insufficient.
func ReloadEtcd(ctx context.Context, root string, pair contracts.HATrustRotationRequest, from, to ReloadPhase, e EtcdRuntime) error {
	if !adjacentReload(from, to) || e.Cluster == 0 || e.Member == 0 || e.PeersReady == nil || e.Start == nil || e.Stop == nil || e.Client == e.Peer || !e.Client.Addr().IsLoopback() || !e.Peer.Addr().IsLoopback() || e.Client.Port() == 0 || e.Peer.Port() == 0 {
		return errUnavailable
	}
	// Verify overlap with each generation, even when a lost response
	// leaves the runtime files looking current without a confirmed restart.
	var clients []map[string][]byte
	defer func() {
		for _, f := range clients {
			for _, b := range f {
				clear(b)
			}
		}
	}()
	for _, phase := range []ReloadPhase{CurrentOnly, NextOnly} {
		if err := WithReloadFiles(ctx, root, pair, phase, func(files map[string][]byte) error {
			client := map[string][]byte{}
			for _, name := range []string{"gateway.crt", "gateway.key", "peer.crt", "peer.key"} {
				client[name] = bytes.Clone(files[name])
			}
			clients = append(clients, client)
			return nil
		}); err != nil {
			return err
		}
	}
	old := map[string][]byte{}
	defer func() {
		for _, b := range old {
			clear(b)
		}
	}()
	if err := WithReloadFiles(ctx, root, pair, from, func(files map[string][]byte) error {
		for _, n := range append([]string{"server-ca.crt"}, etcdRuntimeFiles...) {
			old[n] = bytes.Clone(files[n])
		}
		return nil
	}); err != nil {
		return err
	}
	uncertain := false
	err := WithReloadFiles(ctx, root, pair, to, func(files map[string][]byte) error {
		base, err := haagentfs.OpenRoot(e.Dir)
		if err != nil {
			return errUnavailable
		}
		defer unix.Close(base)
		dir, err := haagentfs.PrivateDir(base, "tls", false)
		if err != nil {
			return errUnavailable
		}
		defer unix.Close(dir)
		if haagentfs.Lock(ctx, dir) != nil {
			return errUnavailable
		}
		same := func(want map[string][]byte) bool {
			if !haagentfs.SameDir(base, dir, "tls") {
				return false
			}
			for _, n := range etcdRuntimeFiles {
				b, err := haagentfs.ReadFile(dir, n, 64<<10)
				ok := err == nil && len(b) > 0 && bytes.Equal(b, want[n])
				clear(b)
				if !ok {
					return false
				}
			}
			return true
		}
		probe := func(c context.Context, want map[string][]byte) bool {
			if bytes.Count(want["client-ca.crt"], []byte("BEGIN CERTIFICATE")) == 2 {
				for _, client := range clients {
					if !e.probe(c, pair.Current, want, client) {
						return false
					}
				}
			} else if !e.probe(c, pair.Current, want, want) {
				return false
			}
			return same(want)
		}
		if same(files) {
			if probe(ctx, files) {
				return nil
			}
			uncertain = true
			return errUnavailable
		}
		if !same(old) || !probe(ctx, old) || e.PeersReady(ctx) != nil || ctx.Err() != nil {
			return errUnavailable
		}
		restart := func(c context.Context, want map[string][]byte) bool {
			if !same(want) || unix.Fsync(dir) != nil || e.Start(c) != nil {
				return false
			}
			for c.Err() == nil {
				if probe(c, want) {
					return true
				}
				select {
				case <-c.Done():
					return false
				case <-time.After(100 * time.Millisecond):
				}
			}
			return false
		}
		uncertain = true
		changed := []string{}
		step, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if e.Stop(step) == nil && same(old) {
			for _, n := range etcdRuntimeFiles {
				if bytes.Equal(old[n], files[n]) {
					continue
				}
				if step.Err() != nil || !haagentfs.SameDir(base, dir, "tls") || !replacePGFile(dir, n, old[n], files[n]) {
					break
				}
				changed = append(changed, n)
			}
			if step.Err() == nil && restart(step, files) && step.Err() == nil {
				return nil
			}
		}
		rollback, done := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer done()
		if e.PeersReady(rollback) != nil || e.Stop(rollback) != nil {
			return errUnavailable
		}
		for _, n := range changed {
			if !haagentfs.SameDir(base, dir, "tls") || !replacePGFile(dir, n, files[n], old[n]) {
				return errUnavailable
			}
		}
		uncertain = !restart(rollback, old)
		return errUnavailable
	})
	if err != nil && uncertain {
		return ErrEtcdUnconfirmed
	}
	return err
}

func (e EtcdRuntime) probe(ctx context.Context, q contracts.HATrustRequest, f, identity map[string][]byte) bool {
	host := "dcs-" + strings.ToLower(q.Seat)
	for _, peer := range []bool{false, true} {
		addr, server, client, method, path := e.Client, "server", "gateway", "POST", "/v3/kv/range"
		var body io.Reader = strings.NewReader(`{"key":"` + base64.StdEncoding.EncodeToString([]byte("/service/"+q.Scope+"/leader")) + `","count_only":true}`)
		if peer {
			addr, server, client, method, path, body = e.Peer, "peer", "peer", "GET", "/members", nil
		}
		leaf, _ := pem.Decode(f[server+".crt"])
		ca := x509.NewCertPool()
		cert, err := tls.X509KeyPair(identity[client+".crt"], identity[client+".key"])
		if leaf == nil || err != nil || !ca.AppendCertsFromPEM(f[server+"-ca.crt"]) {
			return false
		}
		req, err := http.NewRequestWithContext(ctx, method, "https://"+addr.String()+path, body)
		if err != nil {
			return false
		}
		req.Header.Set("Content-Type", "application/json")
		cl := http.Client{Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{ServerName: host, RootCAs: ca, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}}, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		r, err := cl.Do(req)
		if err != nil {
			return false
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, 16385))
		r.Body.Close()
		if err != nil || len(data) > 16384 || r.StatusCode != 200 || r.TLS == nil || !bytes.Equal(r.TLS.PeerCertificates[0].Raw, leaf.Bytes) {
			return false
		}
		if peer {
			type member struct {
				ID   uint64 `json:"id"`
				Name string `json:"name"`
			}
			var members []member
			if r.Header.Get("X-Etcd-Cluster-ID") != strconv.FormatUint(e.Cluster, 16) ||
				json.Unmarshal(data, &members) != nil || !slices.ContainsFunc(members, func(m member) bool { return m.ID == e.Member && m.Name == host }) {
				return false
			}
		} else {
			var result struct {
				Header struct {
					Cluster  string `json:"cluster_id"`
					Member   string `json:"member_id"`
					Revision string `json:"revision"`
				} `json:"header"`
			}
			if json.Unmarshal(data, &result) != nil || result.Header.Cluster != strconv.FormatUint(e.Cluster, 10) || result.Header.Member != strconv.FormatUint(e.Member, 10) {
				return false
			}
			if revision, err := strconv.ParseInt(result.Header.Revision, 10, 64); err != nil || revision < 1 {
				return false
			}
		}
	}
	return true
}
