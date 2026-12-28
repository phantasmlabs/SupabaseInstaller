package configuration

import (
	"context"
	"errors"
	"strings"

	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

// Old releases labelled the Twitter OAuth 1.0a slot as X OAuth 2.0.
// Only a project administrator can tell which credentials were entered.
// Require an explicit, revision-bound confirmation. Never infer from key format.
func (o *Orchestrator) QueueXMigration(ctx context.Context, id string, revision int64) (operation.Operation, store.ConfigurationSnapshot, error) {
	if revision <= 0 {
		return operation.Operation{}, store.ConfigurationSnapshot{}, store.ErrStaleConfiguration
	}
	return o.queuePatch(ctx, id, contracts.ConfigurationPatch{ExpectedRevision: revision}, true)
}

func (o *Orchestrator) xMigration(ctx context.Context, id string, s store.ConfigurationSnapshot) (*contracts.AuthConfig, error) {
	a := s.Configuration.Auth
	t := a.OAuth["twitter"]
	_, exists := a.OAuth["x"]
	if exists || !s.Configuration.Services.Auth || !t.Enabled || !t.SecretSet || strings.TrimSpace(t.ClientID) == "" || o.cipher == nil {
		return nil, errors.New("An enabled Twitter configuration and an unused X provider are required")
	}
	if _, err := o.store.GetSecret(ctx, id, "oauth.x.secret"); !errors.Is(err, store.ErrNotFound) {
		return nil, errors.New("Cannot verify that the X credential slot is empty")
	}
	envelope, err := o.store.GetSecret(ctx, id, "oauth.twitter.secret")
	if err != nil {
		return nil, errors.New("Saved Twitter credentials are unavailable")
	}
	key, err := o.cipher.Decrypt(id, "oauth.twitter.secret", envelope)
	if err != nil || len(key) == 0 {
		return nil, errors.New("Saved Twitter credentials are unavailable")
	}
	defer clear(key)
	if a.SMTP.PasswordSet {
		a.SMTP.Password.Action = "retain"
	}
	if a.Phone.SecretSet {
		a.Phone.Secret.Action = "retain"
	}
	for name, p := range a.OAuth {
		if p.SecretSet {
			p.Secret.Action = "retain"
		}
		if name == "twitter" {
			p.Enabled = false
		}
		a.OAuth[name] = p
	}
	t.Secret = contracts.SecretInput{Action: "replace", Value: string(key)}
	a.OAuth["x"] = t
	return &a, nil
}
