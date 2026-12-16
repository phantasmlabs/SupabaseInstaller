package httpapi

import (
	"net/http"

	"supabase-manager/apps/manager/internal/backups"
	"supabase-manager/apps/manager/internal/configuration"
	managerfunctions "supabase-manager/apps/manager/internal/functions"
	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/secrets"
)

type RouterOptions struct {
	HAReservations hapreflight.ReservationStore
	HACipher       *secrets.Cipher
	Backups        *backups.Service
	Nodes          *nodes.Service
	Auth           AuthOptions
	Projects       ProjectOptions
	HostResources  HostResourcesProvider
	Operations     *operation.Service
	Configuration  *configuration.Orchestrator
	Config         *configuration.Orchestrator
	Functions      *managerfunctions.Service
}

func NewRouter(options RouterOptions) http.Handler {
	public := http.NewServeMux()
	options.Auth.haPreflight = options.Nodes != nil
	RegisterAuthRoutes(public, options.Auth)

	protected := http.NewServeMux()
	RegisterProjectRoutes(protected, options.Projects)
	registerBackups(protected, options.Backups)
	RegisterHostRoutes(protected, options.HostResources)
	RegisterOperationRoutes(protected, options.Operations)
	configManager := options.Configuration
	if configManager == nil {
		configManager = options.Config
	}
	if configManager == nil {
		configManager = options.Projects.Configuration
	}
	RegisterConfigurationRoutes(protected, ConfigurationOptions{Orchestrator: configManager, Auth: options.Auth.Service, PublicOrigin: options.Auth.PublicOrigin, Projects: options.Projects.Projects, ManagedTLS: options.Projects.ManagedTLS})
	RegisterFunctionsRoutes(protected, FunctionsOptions{Service: options.Functions, Projects: options.Projects.Projects})
	public.Handle("/api/projects", ProtectAPI(options.Auth, protected))
	public.Handle("/api/projects/", ProtectAPI(options.Auth, protected))
	public.Handle("/api/host/", ProtectAPI(options.Auth, protected))
	public.Handle("/api/operations/", ProtectAPI(options.Auth, protected))
	if options.Nodes != nil {
		registerNodes(public, protected, options)
		registerHAPreflight(public, protected, options)
	}
	return public
}
