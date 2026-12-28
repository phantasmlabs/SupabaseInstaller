package project

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"supabase-manager/apps/manager/internal/deployment"
	"supabase-manager/apps/manager/internal/nodes"
	managersecrets "supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/social"
)

var ErrConflict = errors.New("project conflicts with an existing project")

type Service struct {
	Nodes  *nodes.Service
	store  *store.Store
	id     func() string
	now    func() time.Time
	cipher *managersecrets.Cipher
}

func NewService(store *store.Store, id func() string, now func() time.Time) *Service {
	return &Service{store: store, id: id, now: now}
}

func NewServiceWithCipher(store *store.Store, id func() string, now func() time.Time, cipher *managersecrets.Cipher) *Service {
	return &Service{store: store, id: id, now: now, cipher: cipher}
}

func (s *Service) Create(ctx context.Context, draft Draft) (Project, error) {
	return s.create(ctx, draft, store.Target{Deployment: contracts.LocalDeployment()})
}

// CreationTarget is only used by the node-specific administrator endpoint.
// Ordinary project drafts do not carry physical placement information.
func (s *Service) CreationTarget(ctx context.Context, nodeID string, generation int64, slug string) (store.Target, nodes.Runtime, error) {
	t := store.Target{Slug: slug, Deployment: contracts.ProjectDeployment{Mode: contracts.DeploymentModeStandalone, NodeID: nodeID, Generation: 1}, NodeGeneration: generation}
	if s.Nodes == nil || nodeID == "" || nodeID == contracts.LocalNodeID || generation < 1 {
		return t, nodes.Runtime{}, contracts.ErrDeploymentUnavailable
	}
	if err := s.Nodes.Heartbeat(ctx, nodeID, generation); err != nil {
		return t, nodes.Runtime{}, store.ErrNodeUnavailable
	}
	remote, err := s.Nodes.Runtime(ctx, t, "")
	return t, remote, err
}

func (s *Service) CreateOnNode(ctx context.Context, draft Draft, t store.Target) (Project, error) {
	if t.ProjectID != "" || t.Slug != draft.Slug || t.Deployment.NodeID == contracts.LocalNodeID {
		return Project{}, contracts.ErrDeploymentUnavailable
	}
	runtime, err := s.Nodes.Runtime(ctx, t, "")
	if err != nil {
		return Project{}, err
	}
	if draft.Configuration.Network.ManagedTLS != nil && !runtime.ManagedTLS {
		return Project{}, contracts.ErrDeploymentUnavailable
	}
	return s.create(ctx, draft, t)
}

func (s *Service) Resolve(ctx context.Context, p contracts.Project) (context.Context, deployment.Binding, error) {
	return deployment.Project(ctx, s.store, s.Nodes, p, nil)
}

func (s *Service) create(ctx context.Context, draft Draft, target store.Target) (Project, error) {
	configuration := draft.Configuration
	if err := NormalizeProjectAddress(draft.Slug, &configuration.General); err != nil {
		return Project{}, err
	}
	draft.Configuration = configuration
	if err := ValidateDraft(draft); err != nil {
		return Project{}, err
	}
	now := s.now()
	project := contracts.Project{
		Deployment: target.Deployment,
		ID:         s.id(), Name: strings.TrimSpace(draft.Name), Slug: draft.Slug, Domain: configuration.General.Domain,
		SiteURL: configuration.General.SiteURL, Status: contracts.ProjectStatusDraft, Health: contracts.HealthUnknown,
		SupabaseVersion: configuration.General.SupabaseVersion, Preset: draft.Preset, Services: configuration.Services, ConfigurationRevision: 1,
		CreatedAt: now, UpdatedAt: now,
	}
	if project.ID == "" {
		return Project{}, fmt.Errorf("server ID generator returned an empty ID")
	}
	persistedConfiguration, err := cloneConfiguration(configuration)
	if err != nil {
		return Project{}, err
	}
	mutations, err := s.encryptConfigurationSecrets(project.ID, &persistedConfiguration)
	if err != nil {
		return Project{}, err
	}
	// The project ID only exists now. Store drafts in the same transaction
	// as the project and enable only after platform callback registration.
	for provider, input := range draft.Social {
		var config social.Config
		if !config.Apply(provider, input) || s.cipher == nil {
			return Project{}, errors.New("cannot prepare social credentials")
		}
		config.Generation = rand.Text()
		data, err := json.Marshal(config)
		if err != nil {
			return Project{}, err
		}
		kind := "social:" + provider
		envelope, err := s.cipher.Encrypt(project.ID, kind, data)
		if err != nil {
			return Project{}, err
		}
		mutations = append(mutations, store.SecretMutation{Kind: kind, Envelope: envelope})
	}
	target.ProjectID, target.Slug = project.ID, project.Slug
	ctx = store.WithTarget(ctx, target)
	if err := s.store.CreateProjectWithSecrets(ctx, project, persistedConfiguration, mutations); err != nil {
		if errors.Is(err, store.ErrConfigurationConflict) || strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return Project{}, ErrConflict
		}
		return Project{}, err
	}
	return project, nil
}

func cloneConfiguration(cfg contracts.ProjectConfiguration) (contracts.ProjectConfiguration, error) {
	payload, err := json.Marshal(cfg)
	if err != nil {
		return contracts.ProjectConfiguration{}, fmt.Errorf("clone configuration: %w", err)
	}
	var clone contracts.ProjectConfiguration
	if err := json.Unmarshal(payload, &clone); err != nil {
		return contracts.ProjectConfiguration{}, fmt.Errorf("clone configuration: %w", err)
	}
	return clone, nil
}

func (s *Service) encryptConfigurationSecrets(projectID string, cfg *contracts.ProjectConfiguration) ([]store.SecretMutation, error) {
	mutations := make([]store.SecretMutation, 0)
	add := func(kind string, input *contracts.SecretInput, set *bool) error {
		// Secret presence is server-derived; client-provided markers are never
		// trusted during initial creation.
		*set = false
		switch input.Action {
		case "":
		case "replace":
			if input.Value == "" {
				return fmt.Errorf("%s: replace requires a value", kind)
			}
			if s.cipher == nil {
				return fmt.Errorf("%s: secret cipher is required for replacement", kind)
			}
			envelope, err := s.cipher.Encrypt(projectID, kind, []byte(input.Value))
			if err != nil {
				return fmt.Errorf("encrypt %s: %w", kind, err)
			}
			mutations = append(mutations, store.SecretMutation{Kind: kind, Envelope: envelope})
			*set = true
		case "retain", "remove":
			return fmt.Errorf("%s cannot use %s during server creation", kind, input.Action)
		default:
			return fmt.Errorf("%s: unknown secret action %q", kind, input.Action)
		}
		input.Action = ""
		input.Value = ""
		return nil
	}
	if err := add("studio.password", &cfg.General.StudioPassword, &cfg.General.StudioPasswordSet); err != nil {
		return nil, err
	}
	if err := add("smtp.password", &cfg.Auth.SMTP.Password, &cfg.Auth.SMTP.PasswordSet); err != nil {
		return nil, err
	}
	if c := cfg.Auth.Captcha; c != nil {
		if err := add("captcha.secret", &c.Secret, &c.SecretSet); err != nil {
			return nil, err
		}
	}
	if err := add("phone.secret", &cfg.Auth.Phone.Secret, &cfg.Auth.Phone.SecretSet); err != nil {
		return nil, err
	}
	for provider, oauth := range cfg.Auth.OAuth {
		if err := add("oauth."+provider+".secret", &oauth.Secret, &oauth.SecretSet); err != nil {
			return nil, err
		}
		cfg.Auth.OAuth[provider] = oauth
	}
	if err := add("storage.secretAccessKey", &cfg.Storage.SecretAccessKey, &cfg.Storage.SecretAccessKeySet); err != nil {
		return nil, err
	}
	for index := range cfg.Functions.Variables {
		variable := &cfg.Functions.Variables[index]
		if err := add("functions."+variable.Name, &variable.Value, &variable.ValueSet); err != nil {
			return nil, err
		}
	}
	return mutations, nil
}

func (s *Service) Get(ctx context.Context, id string) (Project, error) {
	return s.store.GetProject(ctx, id)
}

func (s *Service) List(ctx context.Context) ([]Project, error) {
	return s.store.ListProjects(ctx)
}
