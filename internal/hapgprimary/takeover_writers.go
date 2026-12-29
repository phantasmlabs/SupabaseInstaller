package hapgprimary

import (
	"context"
	"net"
	"net/netip"
)

type localWriters []*net.TCPListener

// Bind the entire configured set before starting a generation. Never leave
// a partial set behind if another process owns an expected address.
func (t LocalTakeover) bindWriters() (localWriters, error) {
	addresses := []netip.AddrPort{t.Listen}
	if t.Alternate != (netip.AddrPort{}) {
		if t.Alternate == t.Listen {
			return nil, ErrWriterIngress
		}
		addresses = append(addresses, t.Alternate)
	}
	var listeners localWriters
	for _, a := range addresses {
		if !a.Addr().Is4() || !privateTCP(a) || a.Port() == 5432 {
			return nil, ErrWriterIngress
		}
	}
	for _, a := range addresses {
		l, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(a))
		if err != nil {
			for _, opened := range listeners {
				opened.Close()
			}
			return nil, ErrWriterIngress
		}
		listeners = append(listeners, l)
	}
	return listeners, nil
}

// One failed listener drains its sessions without interrupting its peer.
// Both share a single term permit and a single database connection budget.
func (ls localWriters) serve(ctx context.Context, g *WriterGate, alert func(error), target WriterTarget, limit int) error {
	if len(ls) == 0 || limit < 1 || limit > 100000 || alert == nil {
		for _, l := range ls {
			l.Close()
		}
		return ErrWriterIngress
	}
	slots := make(chan struct{}, limit)
	done := make(chan error, len(ls))
	for _, l := range ls {
		go func() { done <- g.serveWriter(ctx, l, target, slots) }()
	}
	for range ls {
		err := <-done
		if ctx.Err() == nil && err != nil {
			alert(err)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return ErrWriterIngress
}
