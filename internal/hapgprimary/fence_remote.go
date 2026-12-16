package hapgprimary

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// RemoteFencePeer is a local, single-term capability. Use dedicated TLS
// identities. Address is the private old-host listener, PeerSHA256 pins the
// opposite leaf in addition to chain validation. No addresses, keys or
// container names are accepted from a request.
type RemoteFencePeer struct {
	Address    netip.AddrPort
	ServerName string
	Roots      *x509.CertPool
	Identity   tls.Certificate
	PeerSHA256 [32]byte
	Previous   LeaderTerm
	ExpiresAt  time.Time
}

const remoteFencePath = "/internal/v1/ha/isolated"
const maxFenceMessage = 4096

type fenceReply struct {
	Flush     uint64
	Signature []byte
}

func (p RemoteFencePeer) tlsConfig(server bool) (*tls.Config, error) {
	if !p.Previous.valid() || !dcsScope.MatchString(p.Previous.Scope) || !p.Address.Addr().Is4() || !privateTCP(p.Address) || p.Roots == nil || len(p.Identity.Certificate) == 0 || p.Identity.PrivateKey == nil || p.PeerSHA256 == [32]byte{} || p.PeerSHA256 == sha256.Sum256(p.Identity.Certificate[0]) || !time.Now().Before(p.ExpiresAt) {
		return nil, ErrOldWriter
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{p.Identity}, SessionTicketsDisabled: true,
		VerifyConnection: func(s tls.ConnectionState) error {
			if len(s.VerifiedChains) == 0 || len(s.PeerCertificates) == 0 || sha256.Sum256(s.PeerCertificates[0].Raw) != p.PeerSHA256 || !time.Now().Before(p.ExpiresAt) {
				return ErrOldWriter
			}
			return nil
		}}
	if server {
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		cfg.ClientCAs = p.Roots.Clone()
	} else {
		if p.ServerName == "" {
			return nil, ErrOldWriter
		}
		cfg.RootCAs = p.Roots.Clone()
		cfg.ServerName = p.ServerName
	}
	return cfg, nil
}

func (p RemoteFencePeer) accepts(q IsolationChallenge) bool {
	t := p.Previous
	c := q.Current
	if !time.Now().Before(p.ExpiresAt) || q.Previous != t || q.Nonce == [32]byte{} || q.DeletedAt <= t.Revision || q.Candidate == t.Seat || (q.Candidate != "A" && q.Candidate != "B" && q.Candidate != "C") {
		return false
	}
	return c == (LeaderTerm{}) || c.valid() && c.Seat == q.Candidate && c.Cluster == t.Cluster && c.SystemID == t.SystemID && c.Scope == t.Scope && c.Lease != t.Lease && c.Revision > q.DeletedAt && c.Timeline > t.Timeline
}

// Probe never replays a request or follows redirects. A network partition
// cannot establish a fence. The caller must stop admitting writes if the
// old host cannot independently confirm its isolation on renewal.
func (p RemoteFencePeer) Probe(witness ed25519.PublicKey) (IsolationProbe, error) {
	cfg, err := p.tlsConfig(false)
	if err != nil || len(witness) != ed25519.PublicKeySize {
		return nil, ErrOldWriter
	}
	key := bytes.Clone(witness)
	tr := &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 4096}
	return func(ctx context.Context, q IsolationChallenge) (uint64, []byte, error) {
		if !p.accepts(q) {
			return 0, nil, ErrOldWriter
		}
		ctx, cancel := context.WithTimeout(ctx, leaderLifetime)
		defer cancel()
		body, _ := json.Marshal(q)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+p.Address.String()+remoteFencePath, bytes.NewReader(body))
		if err != nil {
			return 0, nil, ErrOldWriter
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := tr.RoundTrip(req)
		if err != nil {
			return 0, nil, ErrOldWriter
		}
		defer resp.Body.Close()
		var out fenceReply
		if resp.StatusCode != http.StatusOK || !readFenceMessage(resp.Body, &out) || out.Flush == 0 || !ed25519.Verify(key, q.SigningBytes(out.Flush), out.Signature) || ctx.Err() != nil || !p.accepts(q) {
			return 0, nil, ErrOldWriter
		}
		return out.Flush, out.Signature, nil
	}, nil
}

// Accept only the exact encoding sent by the peer, including nonce length.
func readFenceMessage(r io.Reader, dst any) bool {
	raw, err := io.ReadAll(io.LimitReader(r, maxFenceMessage+1))
	if err != nil || len(raw) > maxFenceMessage || json.Unmarshal(raw, dst) != nil {
		return false
	}
	canonical, err := json.Marshal(dst)
	return err == nil && bytes.Equal(raw, canonical)
}

// Serve takes ownership of a pre-bound private listener. No listener is
// created by default. own must serialize lifecycle operations and reject
// maintenance. drain must withdraw local writer admission and wait for all
// sessions to close, including on retries after a lost reply.
func (p RemoteFencePeer) Serve(ctx context.Context, l *net.TCPListener, old *LocalFence, own WriterPinCheck, drain func(context.Context) error) error {
	if old == nil || !dockerID.MatchString(old.id) || old.boot == "" || !time.Now().Before(old.expires) || old.Previous() != p.Previous || !old.dcs.valid() || len(old.Witness()) != ed25519.PublicKeySize || own == nil || drain == nil {
		if l != nil {
			l.Close()
		}
		return ErrOldWriter
	}
	if old.expires.Before(p.ExpiresAt) {
		p.ExpiresAt = old.expires
	}
	vacant := func(ctx context.Context, q IsolationChallenge) bool {
		tr := old.dcs.transport()
		defer tr.CloseIdleConnections()
		return fenceHistory(q, func(ops []dcsOp) (int64, []dcsRead, error) { return old.dcs.read(ctx, tr, ops) })
	}
	stop := func(ctx context.Context, q IsolationChallenge) error {
		// Check maintenance, identity and vacancy again immediately before stop.
		return old.stop(ctx, docker, func(ctx context.Context) (bool, error) { return vacant(ctx, q), nil })
	}
	return p.serve(ctx, l, ownedFence(own, vacant, drain, stop, old.Probe))
}

func ownedFence(own WriterPinCheck, vacant func(context.Context, IsolationChallenge) bool, drain func(context.Context) error, stop func(context.Context, IsolationChallenge) error, probe IsolationProbe) IsolationProbe {
	return func(ctx context.Context, q IsolationChallenge) (uint64, []byte, error) {
		var flush uint64
		var sig []byte
		err := own(ctx, func() error {
			if ctx.Err() != nil {
				return ErrOldWriter
			}
			if q.Current == (LeaderTerm{}) {
				if !vacant(ctx, q) || ctx.Err() != nil || drain(ctx) != nil || ctx.Err() != nil || stop(ctx, q) != nil {
					return ErrOldWriter
				}
			}
			var e error
			flush, sig, e = probe(ctx, q)
			return e
		})
		if err != nil || ctx.Err() != nil || flush == 0 || len(sig) != ed25519.SignatureSize {
			return 0, nil, ErrOldWriter
		}
		return flush, sig, nil
	}
}

func (p RemoteFencePeer) serve(ctx context.Context, l *net.TCPListener, probe IsolationProbe) error {
	if l == nil {
		return ErrOldWriter
	}
	defer l.Close()
	cfg, err := p.tlsConfig(true)
	if err != nil || l.Addr().(*net.TCPAddr).AddrPort() != p.Address || ctx.Err() != nil {
		return ErrOldWriter
	}
	life, cancel := context.WithDeadline(ctx, p.ExpiresAt)
	defer cancel()
	srv := &http.Server{TLSConfig: cfg, ReadTimeout: leaderLifetime, WriteTimeout: leaderLifetime, MaxHeaderBytes: 4096, BaseContext: func(net.Listener) context.Context { return life }}
	srv.SetKeepAlivesEnabled(false)
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		peer, e := netip.ParseAddrPort(r.RemoteAddr)
		var q IsolationChallenge
		if e != nil || !privateTCP(peer) || r.TLS == nil || r.Method != http.MethodPost || r.RequestURI != remoteFencePath || r.Host != p.Address.String() || r.Header.Get("Content-Type") != "application/json" || !readFenceMessage(r.Body, &q) || !p.accepts(q) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		request, end := context.WithTimeout(r.Context(), leaderLifetime)
		defer end()
		flush, sig, e := probe(request, q)
		if e != nil || request.Err() != nil || !p.accepts(q) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		raw, _ := json.Marshal(fenceReply{flush, sig})
		w.Header().Set("Content-Type", "application/json")
		w.Write(raw)
	})
	done := make(chan struct{})
	stop := context.AfterFunc(life, func() {
		defer close(done)
		shutdown, end := context.WithTimeout(context.Background(), leaderLifetime)
		defer end()
		if srv.Shutdown(shutdown) != nil {
			srv.Close()
		}
	})
	err = srv.ServeTLS(l, "", "")
	if !stop() {
		<-done
	}
	if life.Err() != nil {
		return life.Err()
	}
	return err
}
