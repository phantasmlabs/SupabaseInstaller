package httpapi

import (
	"net/http"

	"supabase-manager/apps/manager/internal/backups"
	"supabase-manager/apps/manager/internal/configuration"
	managerfunctions "supabase-manager/apps/manager/internal/functions"
	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/operation"
	"supabase-manager/apps/manager/internal/store"
)

type RouterOptions struct {
	AccessReadOnly    bool
	AuditStore        *store.Store
	HAReservations    hapreflight.ReservationStore
	Backups           *backups.Service
	RecoverySocketDir string
	Nodes             *nodes.Service
	Auth              AuthOptions
	Projects          ProjectOptions
	HostResources     HostResourcesProvider
	Operations        *operation.Service
	Configuration     *configuration.Orchestrator
	Config            *configuration.Orchestrator
	Functions         *managerfunctions.Service
}

func NewRouter(options RouterOptions) http.Handler {
	public := http.NewServeMux()
	options.Auth.remoteNodes = options.Nodes != nil
	if admin := options.Projects.AuthAdmin; admin != nil {
		options.Auth.k3sSocial = admin.K3sProject()
	}
	RegisterAuthRoutes(public, options.Auth)
	registerAccess(public, options)

	protected := http.NewServeMux()
	// A bound project can still show provider state before a public OAuth
	// origin exists. AuthAdmin refuses activation until the origin is ready.
	if options.Auth.k3sSocial != nil {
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
	RegisterProjectRoutes(protected, options.Projects)
	registerBackups(protected, options.Backups, options.RecoverySocketDir)
	registerRecovery(protected, options.RecoverySocketDir)
	public.Handle("/api/recovery/", ProtectAPI(options.Auth, preservedGuard(options.Projects.Preserved, protected)))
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
	public.Handle("/api/projects/", ProtectAPI(options.Auth, preservedGuard(options.Projects.Preserved, protected)))
	public.Handle("/api/host/", ProtectAPI(options.Auth, protected))
	public.Handle("/api/operations/", ProtectAPI(options.Auth, protected))
	if options.Nodes != nil {
		registerNodes(public, protected, options)
		public.Handle("/api/ha/servers/{id}/auth/", ProtectAPI(options.Auth, protected))
		registerSocialReports(public, protected, options)
	}
	return public
}

// Match decoded route parameters with ServeMux, just like the downstream
// handlers. Include reads: even a detail GET normally contacts Provisioner.
func preservedGuard(held map[string]bool, next http.Handler) http.Handler {
	if len(held) == 0 {
		return next
	}
	gate := http.NewServeMux()
	check := func(w http.ResponseWriter, r *http.Request) {
		if held[r.PathValue("project")] {
			writeError(w, http.StatusLocked, "PROJECT_PRESERVED", "Project is offline and protected pending independent identity and recovery verification.")
			return
		}
		next.ServeHTTP(w, r)
	}
	gate.HandleFunc("/api/recovery/{project}", check)
	gate.HandleFunc("/api/projects/{project}", check)
	gate.HandleFunc("/api/projects/{project}/", check)
	return gate
}
