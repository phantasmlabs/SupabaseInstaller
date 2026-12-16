package hapooler

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

// TCPRoute is a private SQL ingress. Give the session and transaction ports
// distinct names; both can be assigned to the same replica. Only the ingress
// may reach the pool ports. Direct access would bypass the drain boundary.
type TCPRoute struct {
	Name, Replica string
	Listen        netip.AddrPort // private or loopback; zero port requests an ephemeral port
	Pool          Endpoint
}

// ReplicaRuntime controls all pinned pool processes and runs isolated tenant
// workers. As with Controller, the caller must own the cluster maintenance
// lease. Observe reports any additional clients outside this ingress.
type ReplicaRuntime interface {
	// WithLease invokes fn synchronously only while the exclusive lease is held.
	WithLease(context.Context, func() error) error
	Observe(context.Context) ([]Observation, error)
	Stop(context.Context) error
	Start(context.Context, Endpoint) error
	Eval(context.Context, Endpoint, []byte, map[string]string) error
}

// TCPIngress owns all routes for one tenant on this host. It starts fenced,
// including after a process restart. A failed maintenance operation must be
// retried via Run or Resume, never by unconditionally enabling traffic.
type TCPIngress struct {
	tenant                   string
	listeners                map[string]*net.TCPListener
	ctx                      context.Context
	cancel                   context.CancelFunc
	wg                       sync.WaitGroup
	maintenance              sync.Mutex
	group                    *IngressGroup
	mu                       sync.Mutex
	clients                  map[string]int
	enabled, started, failed bool
}

var ErrIngress = errors.New("private SQL ingress unavailable")

func NewTCPIngress(tenant string, routes []TCPRoute) (*TCPIngress, error) {
	if !tenantPattern.MatchString(tenant) || tenant == "00000000-0000-0000-0000-000000000000" || len(routes) == 0 {
		return nil, ErrIngress
	}
	ctx, cancel := context.WithCancel(context.Background())
	g := &TCPIngress{tenant: tenant, listeners: make(map[string]*net.TCPListener), clients: make(map[string]int), ctx: ctx, cancel: cancel}
	for _, r := range routes {
		ip := r.Listen.Addr().Unmap()
		if r.Name == "" || r.Replica == "" || g.listeners[r.Name] != nil || !r.Pool.valid() || !(ip.IsLoopback() || ip.IsPrivate()) {
			g.Close()
			return nil, ErrIngress
		}
		l, err := net.ListenTCP("tcp", net.TCPAddrFromAddrPort(r.Listen))
		if err != nil {
			g.Close()
			return nil, ErrIngress
		}
		g.listeners[r.Name] = l
		g.clients[r.Replica] = 0
	}
	for _, r := range routes {
		g.wg.Go(func() { g.serve(g.listeners[r.Name], r) })
	}
	return g, nil
}

func (g *TCPIngress) Address(name string) (netip.AddrPort, bool) {
	l, ok := g.listeners[name]
	if !ok {
		return netip.AddrPort{}, false
	}
	return l.Addr().(*net.TCPAddr).AddrPort(), true
}

// Activate is only for initial startup after the owner has confirmed there is
// no pending maintenance and checked the SQL targets. It cannot undo a fence.
func (g *TCPIngress) Activate() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.group != nil || g.started || g.failed {
		return ErrIngress
	}
	g.enabled, g.started = true, true
	return nil
}

func (g *TCPIngress) Status() (open bool, clients map[string]int, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failed {
		return false, nil, ErrIngress
	}
	clients = make(map[string]int, len(g.clients))
	for k, v := range g.clients {
		clients[k] = v
	}
	return g.enabled, clients, nil
}

// Close terminates all connections. Maintenance uses Isolate instead.
func (g *TCPIngress) Close() {
	g.mu.Lock()
	g.failed, g.enabled = true, false
	g.mu.Unlock()
	g.cancel()
	for _, l := range g.listeners {
		l.Close()
	}
	g.wg.Wait()
}

func (g *TCPIngress) serve(l *net.TCPListener, r TCPRoute) {
	for {
		conn, err := l.AcceptTCP()
		if err != nil {
			g.mu.Lock()
			g.enabled, g.failed = false, true
			g.mu.Unlock()
			return
		}
		g.mu.Lock()
		if !g.enabled {
			g.mu.Unlock()
			conn.Close()
			continue
		}
		// The same mutex guards admission and isolation. Even an in-flight
		// backend dial counts until the last byte has finished forwarding.
		g.clients[r.Replica]++
		g.mu.Unlock()
		g.wg.Go(func() {
			defer func() { g.mu.Lock(); g.clients[r.Replica]--; g.mu.Unlock() }()
			defer conn.Close()
			dial := net.Dialer{Timeout: 5 * time.Second}
			raw, err := dial.DialContext(g.ctx, "tcp", net.JoinHostPort(r.Pool.Host, strconv.Itoa(r.Pool.Port)))
			if err != nil {
				return
			}
			backend := raw.(*net.TCPConn)
			defer backend.Close()
			closeBoth := func() { conn.Close(); backend.Close() }
			stop := context.AfterFunc(g.ctx, closeBoth)
			defer stop()
			done := make(chan struct{})
			go func() {
				defer close(done)
				if _, err := io.Copy(backend, conn); err != nil {
					closeBoth()
					return
				}
				backend.CloseWrite()
			}()
			_, _ = io.Copy(conn, backend)
			closeBoth()
			<-done
		})
	}
}

// Run and Resume serialize maintenance across every route in this process.
// The remote backend remains responsible for cluster-wide lease ownership.
func (g *TCPIngress) Run(ctx context.Context, m Move, b ReplicaRuntime) error {
	return g.apply(ctx, m, b, false)
}
func (g *TCPIngress) Resume(ctx context.Context, m Move, b ReplicaRuntime) error {
	return g.apply(ctx, m, b, true)
}

func (g *TCPIngress) apply(ctx context.Context, m Move, b ReplicaRuntime, resume bool) error {
	return (&IngressGroup{members: []*TCPIngress{g}}).apply(ctx, m, b, resume)
}
