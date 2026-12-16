//go:build integration

package nodes

import (
	"context"
	"net"
)

// RouteIntegrationDial redirects only the TCP connection to a loopback test
// listener. The Agent still has to present the exact enrolled certificate.
func (s *Service) RouteIntegrationDial(dial func(context.Context, string, string) (net.Conn, error)) {
	s.dial = dial
}
