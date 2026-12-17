package httpapi

import (
	"context"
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
	ClusterSocketDir string
	ElasticSnapshot  string
	ComputeSocket    string
	HAReservations   hapreflight.ReservationStore
	HACipher         *secrets.Cipher
	Backups          *backups.Service
	Nodes            *nodes.Service
	Auth             AuthOptions
	Projects         ProjectOptions
	HostResources    HostResourcesProvider
	Operations       *operation.Service
	Configuration    *configuration.Orchestrator
	Config           *configuration.Orchestrator
	Functions        *managerfunctions.Service
}

func NewRouter(options RouterOptions) http.Handler {
	public := http.NewServeMux()
	options.Auth.haPreflight = options.Nodes != nil
	options.Auth.elastic = options.Nodes != nil && options.ElasticSnapshot != ""
	options.Auth.compute = options.ComputeSocket != ""
	if admin := options.Projects.AuthAdmin; admin != nil {
		options.Auth.k3sSocial = admin.K3sProject()
	}
	RegisterAuthRoutes(public, options.Auth)

	protected := http.NewServeMux()
	if options.Auth.compute {
		handler := computeHandler(options.ComputeSocket)
		protected.HandleFunc("GET /api/host/compute", handler)
		protected.HandleFunc("POST /api/host/compute", handler)
	}
	if options.Auth.k3sSocial != nil && options.Projects.AuthAdmin.SocialOrigin != "" {
		h := projectHandlers{options.Projects}
		const path = "/api/elastic/auth/social"
		protected.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, 200, options.Auth.k3sSocial)
		})
		protected.HandleFunc("GET "+path+"/{provider}", h.k3sSocial)
		protected.HandleFunc("PUT "+path+"/{provider}", h.k3sSocial)
		public.Handle(path, ProtectAPI(options.Auth, protected))
		public.Handle(path+"/", ProtectAPI(options.Auth, protected))
	}
	if options.Nodes != nil {
		options.Projects.clusterList = func(ctx context.Context) ([]clusterCard, error) { return clusterCards(ctx, options) }
	}
	RegisterProjectRoutes(protected, options.Projects)
	registerBackups(protected, options.Backups, options.ClusterSocketDir)
	registerRecovery(protected, options.ClusterSocketDir)
	public.Handle("/api/recovery/", ProtectAPI(options.Auth, protected))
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
	public.Handle("/api/projects/", ProtectAPI(options.Auth, clusterProjects(options, protected)))
	public.Handle("/api/host/", ProtectAPI(options.Auth, protected))
	public.Handle("/api/operations/", ProtectAPI(options.Auth, protected))
	if options.Nodes != nil {
		if options.Auth.elastic {
			const path = "/api/ha/elastic"
			protected.HandleFunc("GET "+path, elasticHandler(options.ElasticSnapshot))
			public.Handle(path, ProtectAPI(options.Auth, protected))
		}
		registerNodes(public, protected, options)
		registerHAPreflight(public, protected, options)
	}
	return public
}
