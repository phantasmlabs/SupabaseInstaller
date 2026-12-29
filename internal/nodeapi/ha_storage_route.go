package nodeapi

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/hapgprimary"
)

type storageRoute struct {
	listen, upstream netip.AddrPort
	source           netip.Addr
	limit            int
}

func parseStorageRoute(value string, sql netip.AddrPort, grant uint16) (*storageRoute, error) {
	parts := strings.Split(value, ",")
	bad := hapgprimary.ErrWriterIngress
	if len(parts) != 4 || !sql.Addr().Is4() || !sql.Addr().IsPrivate() {
		return nil, bad
	}
	port, e := strconv.ParseUint(parts[0], 10, 16)
	if e != nil || port < 1024 || port == 5432 || uint16(port) == sql.Port() || uint16(port) == grant {
		return nil, bad
	}
	upstream, e := netip.ParseAddrPort(parts[1])
	if e != nil || !upstream.Addr().Is4() || !upstream.Addr().IsPrivate() || upstream.Addr() == sql.Addr() || upstream.Port() == 0 || upstream.Port() == 5432 {
		return nil, bad
	}
	source, e := netip.ParseAddr(parts[2])
	if e != nil || !source.Is4() || !source.IsPrivate() || source == upstream.Addr() || source == sql.Addr() {
		return nil, bad
	}
	limit, e := strconv.Atoi(parts[3])
	if e != nil || limit < 1 || limit > 100000 {
		return nil, bad
	}
	return &storageRoute{netip.AddrPortFrom(sql.Addr(), uint16(port)), upstream, source, limit}, nil
}

// A missing storage endpoint must not trigger a database election. The
// listener is never redirected to a different store, including on retry.
func (r *storageRoute) run(ctx context.Context, g *hapgprimary.WriterGate, target hapgprimary.WriterTarget) {
	target.Address = r.upstream
	for ctx.Err() == nil {
		l, e := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(r.listen))
		if e == nil {
			slog.Info("HA private relay bound; admission requires a live writer permit")
			_ = g.ServePrivateRelay(ctx, l, target, r.limit, r.source)
		}
		if ctx.Err() != nil {
			return
		}
		slog.Error("HA private relay unavailable; retrying")
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// Reserve part of both connection budgets for the task on this seat. All
// three task addresses are excluded from ordinary SQL on every seat.
func (p *writerPin) reserveTasks(value string, gates [3]netip.AddrPort) error {
	bad := hapgprimary.ErrWriterIngress
	fields := strings.Split(value, ",")
	if len(fields) != 6 || len(p.relays) != 1 {
		return bad
	}
	store := &p.relays[0]
	seat := p.target.Seat
	if seat != "A" && seat != "B" && seat != "C" {
		return bad
	}
	limit, e := strconv.Atoi(fields[5])
	if e != nil || limit < 1 || limit >= p.limit || limit >= store.limit {
		return bad
	}
	var sources [3]netip.Addr
	for i, s := range fields[:3] {
		a, e := netip.ParseAddr(s)
		if e != nil || !a.Is4() || !a.IsPrivate() || a == store.source || a == store.upstream.Addr() || a == p.target.Address.Addr() || a == p.address.Addr() {
			return bad
		}
		for j, g := range gates {
			if a == g.Addr() || a == sources[j] {
				return bad
			}
		}
		sources[i] = a
	}
	var tasks [2]storageRoute
	for i, dest := range []netip.AddrPort{p.target.Address, store.upstream} {
		n, e := strconv.ParseUint(fields[3+i], 10, 16)
		port := uint16(n)
		if e != nil || port < 1024 || port == 5432 || port == p.cfg.GrantPort || port == p.address.Port() || port == store.listen.Port() || port == tasks[0].listen.Port() {
			return bad
		}
		tasks[i] = storageRoute{netip.AddrPortFrom(p.address.Addr(), port), dest, sources[seat[0]-'A'], limit}
	}
	p.limit -= limit
	store.limit -= limit
	p.excluded = sources[:]
	p.relays = append(p.relays, tasks[:]...)
	return nil
}

func (p *writerPin) occupied(a netip.AddrPort) bool {
	for _, r := range p.relays {
		if a == r.listen {
			return true
		}
	}
	return a == p.address || p.receiver != nil && a == p.receiver.TLS.Address
}

func (s *WriterIngress) CheckAgent(address string) error {
	a, e := netip.ParseAddrPort(address)
	if e != nil || s.initial.occupied(a) {
		return hapgprimary.ErrWriterIngress
	}
	return nil
}
