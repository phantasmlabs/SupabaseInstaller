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
	"supabase-manager/apps/manager/internal/store"
)

type RouterOptions struct {
	ClusterNotifications bool
	AlertHeartbeat       bool
	ClusterAudit         *store.Store
	ClusterReadOnly      bool
	ProjectInventory     string
	ProjectLease         func() (func(), error)
	ClusterSocketDir     string
	ElasticSnapshot      string
	ComputeSocket        string
	AliyunSocket         string
	SSHDeploySocket      string
	ProjectServersSocket string
	HAReservations       hapreflight.ReservationStore
	HACipher             *secrets.Cipher
	Backups              *backups.Service
	Nodes                *nodes.Service
	Auth                 AuthOptions
	Projects             ProjectOptions
	HostResources        HostResourcesProvider
	Operations           *operation.Service
	Configuration        *configuration.Orchestrator
	Config               *configuration.Orchestrator
	Functions            *managerfunctions.Service
}

func NewRouter(options RouterOptions) http.Handler {
	public := http.NewServeMux()
	options.Auth.clusterEdition = options.Nodes != nil
	options.Auth.haPreflight = options.Auth.clusterEdition && options.HAReservations != nil
	options.Auth.elastic = options.Nodes != nil && options.ElasticSnapshot != ""
	options.Auth.compute = options.ComputeSocket != ""
	options.Auth.sshDeploy = options.SSHDeploySocket != ""
	options.Auth.aliyun = options.AliyunSocket != ""
	if admin := options.Projects.AuthAdmin; admin != nil {
		options.Auth.k3sSocial = admin.K3sProject()
	}
	b := options.Auth.k3sSocial
	options.Auth.projectServers = options.ProjectServersSocket != "" && clusterID.MatchString(b["id"]) && b["namespace"] != "docker" && b["cluster"] != ""
	// The bound project can have a control socket without the original
	// command Worker. Never probe that Worker to discover capabilities.
	if clusterID.MatchString(b["id"]) {
		commands := options.ClusterSocketDir != ""
		options.Auth.projectCommands = &commands
	}
	RegisterAuthRoutes(public, options.Auth)
	registerAccess(public, options)
	registerAlerts(public, options)

	protected := http.NewServeMux()
	if b := options.Auth.k3sSocial; b["studioPort"] == "18092" && b["namespace"] != "docker" {
		protected.HandleFunc("GET /api/host/studio-session", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if user, ok := IdentityFromContext(r.Context()); !ok || user.MustChangePassword {
				w.WriteHeader(403)
				return
			}
			w.WriteHeader(204)
		})
	}
	if options.Auth.projectServers {
		handler := projectServersHandler(options.ProjectServersSocket, b)
		protected.HandleFunc("GET /api/projects/{id}/servers", handler)
		protected.HandleFunc("POST /api/projects/{id}/servers", handler)
	}
	if options.Auth.sshDeploy {
		local := ""
		if options.Auth.k3sSocial != nil {
			local = options.Auth.k3sSocial["name"]
		}
		handler := sshDeployHandler(options.SSHDeploySocket, local)
		protected.HandleFunc("GET /api/host/ssh-deploy", handler)
		protected.HandleFunc("POST /api/host/ssh-deploy", handler)
	}
	if options.Auth.aliyun {
		handler := aliyunHandler(options.AliyunSocket)
		protected.HandleFunc("GET /api/host/aliyun", handler)
		protected.HandleFunc("POST /api/host/aliyun", handler)
	}
	if options.Auth.compute {
		handler := computeHandler(options.ComputeSocket)
		protected.HandleFunc("GET /api/host/compute", handler)
		protected.HandleFunc("POST /api/host/compute", handler)
	}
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
	public.Handle("/api/projects/", ProtectAPI(options.Auth, preservedGuard(options.Projects.Preserved, clusterAudit(options, projectReleaseGuard(options, clusterProjects(options, protected))))))
	public.Handle("/api/host/", ProtectAPI(options.Auth, protected))
	public.Handle("/api/operations/", ProtectAPI(options.Auth, protected))
	if options.Nodes != nil {
		if options.Auth.elastic {
			const path = "/api/ha/elastic"
			protected.HandleFunc("GET "+path, elasticHandler(options.ElasticSnapshot))
			public.Handle(path, ProtectAPI(options.Auth, protected))
		}
		registerNodes(public, protected, options)
		if options.Auth.haPreflight {
			registerHAPreflight(public, protected, options)
		}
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
	gate.HandleFunc("/api/projects/{project}", check)
	gate.HandleFunc("/api/projects/{project}/", check)
	return gate
}
