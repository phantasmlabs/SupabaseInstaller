package hapgprimary

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"
)

// WriterTarget is the operator-pinned local PostgreSQL endpoint, never an
// address supplied by a client or a load balancer that might change seats.
// Clients still authenticate PostgreSQL through end-to-end TLS.
type WriterTarget struct {
	Scope, SystemID, Seat string
	Address               netip.AddrPort
}

var ErrWriterIngress = errors.New("private writer listener unavailable")

func privateTCP(a netip.AddrPort) bool {
	ip := a.Addr().Unmap()
	return a.Port() != 0 && a.Addr().Zone() == "" && (ip.IsLoopback() || ip.IsPrivate())
}

// ServeWriter takes ownership of listener. Run the gate separately so
// multiple private listeners can share the same permit. A cancelled permit
// closes existing sessions, including idle transactions. The proxy never
// replays SQL or reconnects an in-flight session to another writer.
func (g *WriterGate) ServeWriter(ctx context.Context, listener *net.TCPListener, target WriterTarget, limit int, excluded ...netip.Addr) error {
	if limit < 1 || limit > 100000 {
		if listener != nil {
			listener.Close()
		}
		return ErrWriterIngress
	}
	return g.serveBound(ctx, listener, target, make(chan struct{}, limit), netip.Addr{}, excluded...)
}

func (g *WriterGate) serveWriter(ctx context.Context, listener *net.TCPListener, target WriterTarget, slots chan struct{}) error {
	return g.serveBound(ctx, listener, target, slots, netip.Addr{})
}

// ServePrivateRelay shares the SQL permit, but not its connection budget. The
// trusted TCP balancer preserves end-to-end TLS and the original SigV4 host.
func (g *WriterGate) ServePrivateRelay(ctx context.Context, listener *net.TCPListener, target WriterTarget, limit int, source netip.Addr) error {
	if !source.Is4() || !source.IsPrivate() || limit < 1 || limit > 100000 {
		if listener != nil {
			listener.Close()
		}
		return ErrWriterIngress
	}
	return g.serveBound(ctx, listener, target, make(chan struct{}, limit), source)
}

func (g *WriterGate) serveBound(ctx context.Context, listener *net.TCPListener, target WriterTarget, slots chan struct{}, source netip.Addr, excluded ...netip.Addr) error {
	if listener == nil {
		return ErrWriterIngress
	}
	defer listener.Close()
	local := listener.Addr().(*net.TCPAddr).AddrPort()
	if g == nil || !g.previous.valid() || target.Scope != g.previous.Scope || target.SystemID != g.previous.SystemID || target.Seat == "" || target.Seat != g.localSeat ||
		!privateTCP(local) || !privateTCP(target.Address) || local.Port() == target.Address.Port() && local.Addr().Unmap() == target.Address.Addr().Unmap() ||
		cap(slots) < 1 {
		return ErrWriterIngress
	}

	life, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(life, func() { listener.Close() })
	var sessions sync.WaitGroup
	defer func() { cancel(); stop(); sessions.Wait() }()

	for {
		client, err := listener.AcceptTCP()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrWriterIngress
		}
		peer := client.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap()
		if source.IsValid() && peer != source || slices.Contains(excluded, peer) {
			client.Close()
			continue
		}
		term, permit, err := g.Permit()
		if err != nil || life.Err() != nil || term.Seat != target.Seat || term.SystemID != target.SystemID || term.Scope != target.Scope {
			client.Close()
			continue
		}
		select {
		case slots <- struct{}{}:
			sessions.Go(func() {
				defer func() { <-slots }()
				g.forwardWriter(life, client, target.Address, permit)
			})
		default:
			client.Close()
		}
	}
}

func (g *WriterGate) forwardWriter(life context.Context, client *net.TCPConn, address netip.AddrPort, permit context.Context) {
	defer client.Close()
	ctx, cancel := context.WithCancel(permit)
	defer cancel()
	stop := context.AfterFunc(life, cancel)
	defer stop()
	if life.Err() != nil {
		return
	}
	d := net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", address.String())
	if err != nil {
		return
	}
	defer conn.Close()
	upstream := conn.(*net.TCPConn)
	// A different permit for the same term cannot rescue a dial that crossed
	// revocation. Recheck after connecting before passing any client bytes.
	_, current, err := g.Permit()
	if err != nil || current != permit || ctx.Err() != nil {
		return
	}
	closeBoth := context.AfterFunc(ctx, func() { client.Close(); upstream.Close() })
	defer closeBoth()
	relay := func(dst, src *net.TCPConn) {
		if _, err := io.Copy(admittedStream{g, ctx, permit, dst}, src); err != nil {
			cancel()
			return
		}
		if dst.CloseWrite() != nil {
			cancel()
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { relay(upstream, client) })
	relay(client, upstream)
	wg.Wait()
}

// Do not let a read waiting in the kernel deliver a fresh client message
// after authority was withdrawn but before the socket-close callback ran.
// Bytes already handed to the network cannot be recalled.
type admittedStream struct {
	gate        *WriterGate
	ctx, permit context.Context
	dst         *net.TCPConn
}

func (s admittedStream) Write(p []byte) (int, error) {
	_, permit, err := s.gate.Permit()
	if err != nil || permit != s.permit || s.ctx.Err() != nil {
		return 0, ErrLeadershipUnknown
	}
	return s.dst.Write(p)
}
