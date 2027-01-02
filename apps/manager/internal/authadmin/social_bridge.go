package authadmin

import (
	"context"
	"net/http"
	"strings"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/social"
)

var errInvalidSocialProject = &Error{503, "SOCIAL_PROJECT_UNAVAILABLE", "Social login project unavailable."}

// SocialBridge is mounted only on the private socket or authenticated TLS listener.
func (s *Service) SocialBridge(ledger social.Grants) http.Handler {
	lookup, record := s.SocialConfig, s.RecordSocialEvent
	if s.ProjectSocial {
		lookup = func(ctx context.Context, key, provider string) (social.Config, error) {
			domain, ok := strings.CutPrefix(key, social.DomainKey)
			if !ok || !contracts.SocialHTTPSOrigin("https://"+domain) {
				return social.Config{}, errInvalidSocialProject
			}
			id, err := s.store.SocialProjectID(ctx, domain)
			if err != nil {
				return social.Config{}, err
			}
			c, err := s.SocialConfig(ctx, id, provider)
			if err != nil || c.Base != "https://"+domain+social.ProjectPath+provider {
				return social.Config{}, errInvalidSocialProject
			}
			c.ProjectID = id
			return c, nil
		}
	}
	config := social.ConfigHandler(lookup, ledger)
	return social.CallbackHandler(social.AuditHandler(config, record), lookup, s.CallbackReady)
}
