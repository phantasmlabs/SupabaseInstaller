package hapgprimary

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"hash"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// RejoinTransfer is provisioned separately at both ends. The TLS identity
// authorizes one replacement host for exactly one previous term and manifest.
type RejoinTransfer struct {
	TLS      RemoteFencePeer
	Manifest string
	MaxBytes int64
	Strict   bool
}

type RejoinOffer struct {
	Proof     HandoffEvidence
	DeletedAt int64
	Replay    uint64
	Manifest  string
	Standby   CleanStandby
}

type transferRequest struct {
	Nonce    [32]byte
	Previous LeaderTerm
	Manifest string
	Strict   bool
	Limit    int64
}

const (
	transferPath  = "/internal/v1/ha/rejoin/volume"
	offerHeader   = "X-Rejoin-Offer"
	digestTrailer = "X-Rejoin-Sha256"
	maxTransfer   = 1 << 50
)

func (t RejoinTransfer) Validate(server bool) error {
	if _, e := t.TLS.tlsConfig(server); e != nil || !dockerID.MatchString(t.Manifest) || t.MaxBytes < 1 || t.MaxBytes > maxTransfer {
		return ErrRewindHandoff
	}
	return nil
}

func (t RejoinTransfer) accepts(o RejoinOffer) bool {
	p := t.TLS.Previous
	c := o.Proof.Current
	v := o.Standby
	prefix := p.Scope + "-rejoin-" + strings.ToLower(p.Seat) + "-"
	id := strings.TrimSuffix(strings.TrimPrefix(v.Volume, prefix), "-data")
	_, err := hex.DecodeString(id)
	return o.Manifest == t.Manifest && p == o.Proof.Previous && p.Seat != c.Seat && o.DeletedAt > p.Revision && c.Revision > o.DeletedAt &&
		c.ValidateHandoff(p, &o.Proof, t.Strict) == nil && o.Replay >= o.Proof.ReplayLSN &&
		v.Leader == c && v.Seat == p.Seat && dockerID.MatchString(v.Binding) &&
		len(id) == 32 && err == nil && id == strings.ToLower(id) && v.Volume == prefix+id+"-data"
}

// Hash the request (including a fresh challenge), exact evidence, volume
// identity and bytes as one transcript. Never send a digest on export failure.
func transferHash(q transferRequest, o RejoinOffer) hash.Hash {
	h := sha256.New()
	h.Write([]byte("supabase-manager/rejoin/v1\x00"))
	enc := json.NewEncoder(h)
	_ = enc.Encode(q)
	_ = enc.Encode(o)
	return h
}

type transferWriter struct {
	w         http.ResponseWriter
	remaining int64
	failed    bool
}

func (s *transferWriter) Write(buf []byte) (int, error) {
	if s.failed || int64(len(buf)) > s.remaining {
		s.failed = true
		return 0, ErrRewindHandoff
	}
	if len(buf) == 0 {
		return 0, nil
	}
	n, e := s.w.Write(buf)
	s.remaining -= int64(n)
	s.failed = e != nil || n != len(buf)
	return n, e
}

// Serve allows retries of the same detached copy until enrollment ends.
// export must independently revalidate the fence and term on each attempt.
func (t RejoinTransfer) Serve(ctx context.Context, o RejoinOffer, export func(context.Context, io.Writer) error) error {
	if t.Validate(true) != nil || !t.accepts(o) || export == nil || ctx.Err() != nil {
		return ErrRewindHandoff
	}
	l, e := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(t.TLS.Address))
	if e != nil {
		return ErrRewindHandoff
	}
	return t.serve(ctx, l, o, export)
}

func (t RejoinTransfer) serve(ctx context.Context, l *net.TCPListener, o RejoinOffer, export func(context.Context, io.Writer) error) error {
	defer l.Close()
	cfg, e := t.TLS.tlsConfig(true)
	if e != nil || t.Validate(true) != nil || l.Addr().(*net.TCPAddr).AddrPort() != t.TLS.Address || !t.accepts(o) || export == nil {
		return ErrRewindHandoff
	}
	life, cancel := context.WithDeadline(ctx, t.TLS.ExpiresAt)
	defer cancel()
	raw, _ := json.Marshal(o)
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	busy := make(chan struct{}, 1)
	srv := &http.Server{TLSConfig: cfg, ReadTimeout: leaderLifetime, MaxHeaderBytes: 4096, BaseContext: func(net.Listener) context.Context { return life }}
	srv.SetKeepAlivesEnabled(false)
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		remote, e := netip.ParseAddrPort(r.RemoteAddr)
		var q transferRequest
		if e != nil || !privateTCP(remote) || r.TLS == nil || r.Method != "POST" || r.RequestURI != transferPath || r.Host != t.TLS.Address.String() || r.Header.Get("Content-Type") != "application/json" || !readFenceMessage(r.Body, &q) ||
			q.Previous != t.TLS.Previous || q.Manifest != t.Manifest || q.Strict != t.Strict || q.Nonce == [32]byte{} || q.Limit <= 0 || q.Limit > maxTransfer || r.Context().Err() != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		select {
		case busy <- struct{}{}:
			defer func() { <-busy }()
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		active, stop := transferContext(r.Context(), *r.TLS)
		defer stop()
		if active.Err() != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set(offerHeader, encoded)
		w.Header().Set("Trailer", digestTrailer)
		// Delay the success status until the exporter passes its initial
		// leadership checks. A refusal must not allocate a quarantine volume.
		deadline, _ := active.Deadline()
		if http.NewResponseController(w).SetWriteDeadline(deadline) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		h := transferHash(q, o)
		limit := min(q.Limit, t.MaxBytes)
		s := &transferWriter{w: w, remaining: limit}
		err := export(active, io.MultiWriter(s, h))
		if s.remaining == limit {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if err != nil || s.failed || active.Err() != nil {
			return
		}
		w.Header().Set(digestTrailer, hex.EncodeToString(h.Sum(nil)))
	})
	stop := context.AfterFunc(life, func() { srv.Close() })
	defer stop()
	err := srv.ServeTLS(l, "", "")
	if life.Err() != nil {
		return life.Err()
	}
	return err
}

func transferContext(ctx context.Context, state tls.ConnectionState) (context.Context, context.CancelFunc) {
	end, _ := ctx.Deadline()
	for _, cert := range state.VerifiedChains[0] {
		if cert.NotAfter.Before(end) {
			end = cert.NotAfter
		}
	}
	return context.WithDeadline(ctx, end)
}

// Pull imports into quarantine only. The consumer must consume the entire
// stream. Attach a volume only after Pull succeeds and the caller rechecks
// local ownership, isolation and live leadership independently.
func (t RejoinTransfer) Pull(ctx context.Context, accept func(context.Context, RejoinOffer, io.Reader) error) (RejoinOffer, error) {
	var zero RejoinOffer
	cfg, e := t.TLS.tlsConfig(false)
	if e != nil || t.Validate(false) != nil || accept == nil {
		return zero, ErrRewindHandoff
	}
	life, end := context.WithDeadline(ctx, t.TLS.ExpiresAt)
	defer end()
	q := transferRequest{Previous: t.TLS.Previous, Manifest: t.Manifest, Strict: t.Strict, Limit: t.MaxBytes}
	rand.Read(q.Nonce[:])
	raw, _ := json.Marshal(q)
	req, e := http.NewRequestWithContext(life, "POST", "https://"+t.TLS.Address.String()+transferPath, bytes.NewReader(raw))
	if e != nil {
		return zero, ErrRewindHandoff
	}
	req.Header.Set("Content-Type", "application/json")
	tr := &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 8192, TLSHandshakeTimeout: leaderLifetime, ResponseHeaderTimeout: 3 * leaderLifetime}
	defer tr.CloseIdleConnections()
	resp, e := tr.RoundTrip(req)
	if e != nil {
		return zero, ErrRewindHandoff
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.TLS == nil || resp.Header.Get("Content-Type") != "application/octet-stream" || resp.Header.Get("Content-Encoding") != "" || len(resp.Header.Values(offerHeader)) != 1 || resp.ContentLength != -1 || len(resp.TransferEncoding) != 1 || resp.TransferEncoding[0] != "chunked" {
		return zero, ErrRewindHandoff
	}
	evidence, e := base64.RawURLEncoding.Strict().DecodeString(resp.Header.Get(offerHeader))
	var o RejoinOffer
	if e != nil || !readFenceMessage(bytes.NewReader(evidence), &o) || !t.accepts(o) {
		return zero, ErrRewindHandoff
	}
	active, stop := transferContext(life, *resp.TLS)
	defer stop()
	closeBody := context.AfterFunc(active, func() { resp.Body.Close() })
	defer closeBody()
	h := transferHash(q, o)
	limited := &io.LimitedReader{R: resp.Body, N: t.MaxBytes}
	if active.Err() != nil || accept(active, o, io.TeeReader(limited, h)) != nil || limited.N == t.MaxBytes {
		return zero, ErrRewindHandoff
	}
	// Read one extra byte from the original stream to detect a short consumer,
	// a payload exceeding the limit, and a truncated or missing HTTP trailer.
	var b [1]byte
	n, e := resp.Body.Read(b[:])
	if n != 0 || e != io.EOF || active.Err() != nil || len(resp.Trailer.Values(digestTrailer)) != 1 || resp.Trailer.Get(digestTrailer) != hex.EncodeToString(h.Sum(nil)) {
		return zero, ErrRewindHandoff
	}
	return o, nil
}
