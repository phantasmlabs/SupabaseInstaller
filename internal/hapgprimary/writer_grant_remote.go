package hapgprimary

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"supabase-manager/internal/nodeidentity"
)

const grantPath = "/internal/v1/ha/writer-grant"

// WriterGrantPeer uses dedicated mTLS identities, never the authority to
// stop a database. Both ends pin the destination seat and previous lease.
type WriterGrantPeer struct {
	TLS        RemoteFencePeer
	Seat       string
	Manifest   string
	Generation int64
	Strict     bool
	Key        ed25519.PublicKey
}

func (p WriterGrantPeer) accepts(g WriterGrant) bool {
	return g.Proof.Previous == p.TLS.Previous && g.Proof.Current.Seat == p.Seat && g.Manifest == p.Manifest && g.Generation == p.Generation && g.Strict == p.Strict && !g.ExpiresAt.After(p.TLS.ExpiresAt) && g.Verify(p.Key, time.Now()) == nil
}

// Deliver sends only to a preconfigured peer, without redirects or retries.
func (p WriterGrantPeer) Deliver(ctx context.Context, g WriterGrant) error {
	cfg, e := p.TLS.tlsConfig(false)
	if e != nil || !p.accepts(g) {
		return ErrWriterIngress
	}
	ctx, cancel := context.WithDeadline(ctx, g.ExpiresAt)
	defer cancel()
	raw, e := json.Marshal(g)
	if e != nil {
		return ErrWriterIngress
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+p.TLS.Address.String()+grantPath, bytes.NewReader(raw))
	if e != nil {
		return ErrWriterIngress
	}
	req.Header.Set("Content-Type", "application/json")
	tr := &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 4096}
	resp, e := tr.RoundTrip(req)
	if e != nil {
		return ErrWriterIngress
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || ctx.Err() != nil || !p.accepts(g) {
		return ErrWriterIngress
	}
	return nil
}

// Serve accepts renewals of a single confirmed successor. A second term
// requires a fresh enrollment. No request controls the output path.
func (p WriterGrantPeer) Serve(ctx context.Context, l *net.TCPListener, dir string) error {
	if l == nil {
		return ErrWriterIngress
	}
	defer l.Close()
	cfg, e := p.TLS.tlsConfig(true)
	if e != nil || l.Addr().(*net.TCPAddr).AddrPort() != p.TLS.Address || ctx.Err() != nil || len(p.Key) != ed25519.PublicKeySize {
		return ErrWriterIngress
	}
	life, cancel := context.WithDeadline(ctx, p.TLS.ExpiresAt)
	defer cancel()
	publish := WriterGrantDirectory(dir, p.Key)
	var mu sync.Mutex
	var last WriterGrant
	srv := &http.Server{TLSConfig: cfg, ReadTimeout: leaderLifetime, WriteTimeout: leaderLifetime, MaxHeaderBytes: 4096, BaseContext: func(net.Listener) context.Context { return life }}
	srv.SetKeepAlivesEnabled(false)
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		addr, e := netip.ParseAddrPort(r.RemoteAddr)
		var g WriterGrant
		if e != nil || !privateTCP(addr) || r.TLS == nil || r.Method != http.MethodPost || r.RequestURI != grantPath || r.Host != p.TLS.Address.String() || r.Header.Get("Content-Type") != "application/json" || !readFenceMessage(r.Body, &g) || !p.accepts(g) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if !last.IssuedAt.IsZero() && (g.Proof != last.Proof || !g.IssuedAt.After(last.IssuedAt)) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if publish(r.Context(), g) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		last = g
		w.WriteHeader(http.StatusNoContent)
	})
	stop := context.AfterFunc(life, func() { srv.Close() })
	defer stop()
	e = srv.ServeTLS(l, "", "")
	cancel()
	mu.Lock()
	defer mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if e == http.ErrServerClosed {
		return ErrWriterIngress
	}
	return e
}

// NewRemoteWriterIssuer pins one receiver for each possible successor.
// Delivery never broadcasts a valid grant or falls back to a different seat.
func NewRemoteWriterIssuer(key ed25519.PrivateKey, a, b WriterGrantPeer) (WriterGrantIssuer, error) {
	var zero WriterGrantIssuer
	if len(key) != ed25519.PrivateKeySize || !ed25519.NewKeyFromSeed(key.Seed()).Equal(key) || a.TLS.Previous != b.TLS.Previous || a.Seat == b.Seat || a.TLS.Address == b.TLS.Address || a.TLS.PeerSHA256 == b.TLS.PeerSHA256 || a.Manifest != b.Manifest || a.Generation != b.Generation || a.Strict != b.Strict {
		return zero, ErrWriterIngress
	}
	routes := map[string]WriterGrantPeer{}
	for _, p := range []WriterGrantPeer{a, b} {
		if _, e := p.TLS.tlsConfig(false); e != nil || p.Seat == p.TLS.Previous.Seat || (p.Seat != "A" && p.Seat != "B" && p.Seat != "C") || !p.Key.Equal(key.Public()) || !nodeidentity.ValidFingerprint(p.Manifest) || p.Generation < 1 {
			return zero, ErrWriterIngress
		}
		p.Key = bytes.Clone(p.Key)
		routes[p.Seat] = p
	}
	return WriterGrantIssuer{Key: bytes.Clone(key), Deliver: func(ctx context.Context, g WriterGrant) error {
		dest, ok := routes[g.Proof.Current.Seat]
		if !ok {
			return ErrWriterIngress
		}
		return dest.Deliver(ctx, g)
	}}, nil
}
