package authadmin

import (
	"context"
	"net/http"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/social"
)

// SocialBridge is mounted only on the private socket or authenticated TLS
// listener. A K3s gateway must never inherit access to a Compose project's
// credentials or grants, even if Manager was restored from an older database.
func (s *Service) SocialBridge(ledger social.Grants) http.Handler {
	lookup, record := s.SocialConfig, s.RecordSocialEvent
	if s.ProjectSocial {
		lookup = func(ctx context.Context, key, provider string) (social.Config, error) {
			domain, ok := strings.CutPrefix(key, social.DomainKey)
			if !ok || !contracts.SocialHTTPSOrigin("https://"+domain) {
				return social.Config{}, errHAUnavailable
			}
			id, err := s.store.SocialProjectID(ctx, domain)
			if err != nil {
				return social.Config{}, err
			}
			c, err := s.SocialConfig(ctx, id, provider)
			if err != nil || c.Base != "https://"+domain+social.ProjectPath+provider {
				return social.Config{}, errHAUnavailable
			}
			c.ProjectID = id
			return c, nil
		}
	}
	if id := s.K3sID(); id != "" {
		lookup = func(ctx context.Context, project, provider string) (social.Config, error) {
			if project != id {
				return social.Config{}, errHAUnavailable
			}
			return s.SocialConfig(ctx, project, provider)
		}
		record = func(ctx context.Context, e social.AuditEvent) error {
			if e.Project != id {
				return errHAUnavailable
			}
			return s.RecordSocialEvent(ctx, e)
		}
		ledger = projectGrants{ledger, id}
	}
	config := social.ConfigHandler(lookup, ledger)
	return social.CallbackHandler(social.AuditHandler(config, record), lookup, s.CallbackReady)
}

// The bridge receives an opaque scope hash from the gateway. Bind the
// installation on the Manager side as well, independently of that input.
type projectGrants struct {
	social.Grants
	id string
}

func (p projectGrants) Issue(ctx context.Context, scope, value string, ttl time.Duration) (string, error) {
	return p.Grants.Issue(ctx, p.id+":"+scope, value, ttl)
}
func (p projectGrants) Take(ctx context.Context, scope, key string) (string, error) {
	return p.Grants.Take(ctx, p.id+":"+scope, key)
}
