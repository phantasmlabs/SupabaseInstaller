package authadmin

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/socialedge"
)

// One explicit binding per Manager. The admin endpoint is operator-owned and
// must not be derived from an editable project domain or a browser request.
type HAConnection struct {
	ServerID, API, Site, Admin, Egress, AdminIPs string
}

func (h HAConnection) Valid() bool {
	_, err := socialedge.AdminTransport(strings.TrimPrefix(h.Admin, "https://"), h.AdminIPs)
	return err == nil && regexp.MustCompile("^[a-f0-9]{32}$").MatchString(h.ServerID) && h.API != "" && contracts.ValidAuthOrigins(1, h.API, h.Site, h.Egress) && contracts.SocialHTTPSOrigin(h.Admin) && h.Admin != h.API && h.Admin != h.Site
}

func (s *Service) haSocialReady(ctx context.Context, id string) bool {
	h := s.SocialHA
	return h != nil && id == "ha."+h.ServerID && s.store.HASocialReady(ctx, h.ServerID, h.API, h.Site, h.Egress)
}

func (s *Service) socialRequest(ctx context.Context, id, method, path string, input, output any) error {
	if strings.HasPrefix(id, k3sPrefix) {
		if !s.k3sReady(ctx, id) {
			return errHAUnavailable
		}
		return adminRequest(ctx, s.k3s.client, "http://"+s.k3s.binding.AuthIP+":9999", s.k3s.token, method, path, input, output)
	}
	if !strings.HasPrefix(id, "ha.") {
		return s.request(ctx, id, method, path, input, output)
	}
	if !s.haSocialReady(ctx, id) {
		return errHAUnavailable
	}
	h := s.SocialHA
	server, err := s.store.HAServer(ctx, h.ServerID)
	if err != nil {
		return errHAUnavailable
	}
	envelope, err := s.store.HAServerEnvelope(ctx, server)
	if err != nil {
		return errHAUnavailable
	}
	keys, err := s.cipher.OpenHAServerEnvelope(server, envelope)
	if err != nil || keys.ServiceRoleKey == "" {
		return errHAUnavailable
	}
	// Never forward administrative credentials to a redirect or HTTP proxy.
	transport, err := socialedge.AdminTransport(strings.TrimPrefix(h.Admin, "https://"), h.AdminIPs)
	if err != nil {
		return errHAUnavailable
	}
	client := &http.Client{Timeout: 12 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect denied") }}
	token, err := secrets.SocialAdminToken(keys, time.Now())
	if err != nil {
		return errHAUnavailable
	}
	return adminRequest(ctx, client, h.Admin+"/auth/v1", []byte(token), method, path, input, output)
}

var errHAUnavailable = &Error{503, "HA_SOCIAL_UNAVAILABLE", "Check the configured HA server, Auth replicas, gateway, callback origins and maintenance state."}

func (s *Service) HAReportReady(ctx context.Context, id string) bool {
	return s.haSocialReady(ctx, "ha."+id)
}
