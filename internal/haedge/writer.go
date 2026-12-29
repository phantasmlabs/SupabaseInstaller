package haedge

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net"
	"net/netip"
	"strings"
	"time"
)

// Only the operator can enroll gate addresses. Probes must never go to a
// bare PostgreSQL listener: the gate, not the TLS handshake, proves ownership.
type writerMonitor struct {
	gates   [3]netip.AddrPort
	scope   string
	roots   *x509.CertPool
	expires time.Time

	// The remaining fields are protected by Edge.mu. A context survives
	// overlapping observations only while the same seat remains authorized.
	current *writerSample
	permit  context.Context
	cancel  context.CancelFunc
}

type writerSample struct {
	seat  string
	conn  net.Conn
	until time.Time
}

// A peer that has stopped reading must not stall the next observation
// while TLS Close attempts a graceful shutdown. No SQL was ever sent.
func (s *writerSample) close() {
	if secure, ok := s.conn.(*tls.Conn); ok {
		secure.NetConn().Close()
		return
	}
	s.conn.Close()
}

// ConfigureWriterGates is called once, before starting health checks.
// No database password, administrative credential or system roots are used.
func (e *Edge) ConfigureWriterGates(value, encodedCA string) error {
	if e.writer != nil {
		return invalid
	}
	if value == "" && encodedCA == "" {
		return nil
	}
	targets := strings.Split(value, ",")
	if len(targets) != 3 || len(encodedCA) > 16384 {
		return invalid
	}
	der, err := base64.StdEncoding.Strict().DecodeString(encodedCA)
	if err != nil || base64.StdEncoding.EncodeToString(der) != encodedCA {
		return invalid
	}
	ca, err := x509.ParseCertificate(der)
	scope := "sbi-ha-" + e.server
	now := time.Now()
	if err != nil || !ca.IsCA || ca.Subject.CommonName != scope+":pg-ca" ||
		ca.CheckSignatureFrom(ca) != nil || now.Before(ca.NotBefore) || !now.Before(ca.NotAfter) {
		return invalid
	}
	m := &writerMonitor{scope: scope, roots: x509.NewCertPool(), expires: ca.NotAfter}
	m.roots.AddCert(ca)
	for i, s := range targets {
		a, err := netip.ParseAddrPort(s)
		if err != nil || a.String() != s || !a.Addr().Is4() || !a.Addr().IsPrivate() || a.Port() < 1024 || a.Port() == 5432 {
			return invalid
		}
		for _, p := range m.gates[:i] {
			if p.Addr() == a.Addr() {
				return invalid
			}
		}
		m.gates[i] = a
	}
	e.writer = m
	return nil
}

// A closed or unreachable listener is an unavailable seat. An affirmative
// response with a wrong identity invalidates the entire observation.
func (m *writerMonitor) probe(ctx context.Context, i int) (*writerSample, error) {
	raw, err := new(net.Dialer).DialContext(ctx, "tcp4", m.gates[i].String())
	if err != nil {
		return nil, nil
	}
	ok := false
	defer func() {
		if !ok {
			raw.Close()
		}
	}()
	deadline, _ := ctx.Deadline()
	if raw.SetDeadline(deadline) != nil {
		return nil, invalid
	}
	if _, err = raw.Write([]byte{0, 0, 0, 8, 4, 210, 22, 47}); err != nil {
		return nil, nil
	}
	var response [1]byte
	if _, err = io.ReadFull(raw, response[:]); err != nil {
		return nil, nil
	}
	if response[0] != 'S' {
		return nil, invalid
	}
	seat := string("ABC"[i])
	secure := tls.Client(raw, &tls.Config{RootCAs: m.roots, ServerName: "pg-" + strings.ToLower(seat), MinVersion: tls.VersionTLS12})
	if secure.HandshakeContext(ctx) != nil {
		return nil, invalid
	}
	leaf := secure.ConnectionState().PeerCertificates[0]
	if leaf.IsCA || leaf.Subject.CommonName != m.scope+":pg:"+seat || raw.SetDeadline(time.Time{}) != nil {
		return nil, invalid
	}
	until := leaf.NotAfter
	if m.expires.Before(until) {
		until = m.expires
	}
	ok = true
	// Keep the authenticated socket open until the next sample. The gate
	// forcibly closes the stream when the underlying permit is revoked.
	return &writerSample{seat: seat, conn: secure, until: until}, nil
}

func (m *writerMonitor) sample(ctx context.Context) *writerSample {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
	defer cancel()
	type result struct {
		s   *writerSample
		err error
	}
	ch := make(chan result, 3)
	for i := range m.gates {
		go func() { s, err := m.probe(ctx, i); ch <- result{s, err} }()
	}
	var winner *writerSample
	bad := false
	for range m.gates {
		r := <-ch
		if r.err != nil {
			bad = true
		}
		if r.s == nil {
			continue
		}
		if winner != nil {
			bad = true
			r.s.close()
			continue
		}
		winner = r.s
	}
	if winner == nil {
		return nil
	}
	if bad {
		winner.close()
		return nil
	}
	if cap := start.Add(2500 * time.Millisecond); cap.Before(winner.until) {
		winner.until = cap
	}
	return winner
}

// Caller holds e.mu. Expired samples never revive an old permit.
func (e *Edge) writerReady(now time.Time) bool {
	m := e.writer
	return m == nil || m.current != nil && now.Before(m.current.until) && m.permit != nil && m.permit.Err() == nil
}

func (e *Edge) updateWriter(ctx context.Context, s *writerSample) {
	e.mu.Lock()
	m := e.writer
	old := m.current
	now := time.Now()
	if ctx.Err() != nil || (s != nil && !now.Before(s.until)) {
		if s != nil {
			defer s.close()
		}
		s = nil
	}
	if old == nil || s == nil || old.seat != s.seat || !now.Before(old.until) {
		if m.cancel != nil {
			m.cancel()
		}
		m.permit, m.cancel = nil, nil
	} else if m.permit == nil {
		// Require two consistent consecutive samples before opening.
		m.permit, m.cancel = context.WithCancel(ctx)
	}
	m.current = s
	e.wake()
	e.mu.Unlock()
	if old != nil {
		old.close()
	}
	if s == nil {
		return
	}
	go func() {
		// A revoked gate, unexpected protocol data or stalled next scan
		// invalidates only this observation, never its replacement.
		if s.conn.SetReadDeadline(s.until) == nil {
			var b [1]byte
			_, _ = s.conn.Read(b[:])
		}
		e.mu.Lock()
		if m.current == s {
			if m.cancel != nil {
				m.cancel()
			}
			m.permit, m.cancel, m.current = nil, nil, nil
			e.wake()
		}
		e.mu.Unlock()
		s.close()
	}()
}

func (e *Edge) watchWriter(ctx context.Context) {
	defer e.updateWriter(ctx, nil)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		e.updateWriter(ctx, e.writer.sample(ctx))
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
