// Package nodeapi defines the Agent protocol. Staging is separate from the
// project runtime and accepts only inputs for the embedded HA renderer.
package nodeapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

const (
	MigrateIdentityPath = "/internal/v1/backups/migrate-identity"
	IDHeader            = "X-Node-Id"
	GenerationHeader    = "X-Node-Generation"
	ProjectHeader       = "X-Project-Id"
	SlugHeader          = "X-Project-Slug"
	TopologyHeader      = "X-Deployment-Generation"
	InstallHeader       = "X-Project-Install"
	UninstalledHeader   = "X-Project-Uninstalled"
	AuthPrefix          = "/internal/v1/auth"
	StagePath           = "/internal/v1/nginx/certificates/stage"
)

type Host interface {
	HostResources(context.Context, string) (contracts.HostResources, error)
	HostPortAvailable(context.Context, int) (bool, error)
}

// NewHandler is only served by an mTLS listener with the node's pinned peer.
func NewHandler(id string, generation int64, host Host, root string) http.Handler {
	return NewAgentHandler(id, generation, host, root, nil, false)
}

func BackupRoute(r *http.Request, projectID string) bool {
	if projectID == "" || r.URL.RawPath != "" || r.URL.RawQuery != "" {
		return false
	}
	const base = "/internal/v1/backups"
	switch r.Method {
	case http.MethodGet:
		return r.URL.Path == base || r.URL.Path == base+"/wal/"+projectID
	case http.MethodPost:
		return r.URL.Path == base || r.URL.Path == base+"/check" || r.URL.Path == MigrateIdentityPath
	}
	return false
}

func NewAgentHandler(id string, generation int64, host Host, root string, runtime http.Handler, managedTLS bool) http.Handler {
	version := 1
	if runtime != nil {
		version = 2
		if managedTLS {
			version = 3
		}
	}
	mux := http.NewServeMux()
	// Never route HA checks or staging through a project handler, which can
	// acquire project locks or run containers.
	if runtime != nil {
		runtimes := workloadRuntimes{app: dockerAppRuntime, gateway: dockerGatewayRuntime}
		ha := runtimes.haEndpoint(id, generation, nodeidentity.Capabilities(version), host, root)
		mux.HandleFunc("POST "+nodeidentity.HAPreparePath, ha)
		mux.HandleFunc("POST "+nodeidentity.HAStagePath, ha)
		mux.HandleFunc("POST "+HATrustPath, ha)
		mux.HandleFunc("POST "+HATrustRotationPath, ha)
		mux.HandleFunc("POST "+HAPostgresReloadPath, ha)
		mux.HandleFunc("POST "+HAWorkspacePath, ha)
		mux.HandleFunc("POST "+HADCSPath, ha)
		mux.HandleFunc("POST "+HASeedPath, ha)
		mux.HandleFunc("POST "+HAPurgePath, ha)
		mux.HandleFunc("POST "+HAPrimaryPath, ha)
		mux.HandleFunc("POST "+HAStandbyPath, ha)
		mux.HandleFunc("POST "+HASwitchPath, ha)
		mux.HandleFunc("POST "+HAWriterPath, ha)
		mux.HandleFunc("POST "+HAAppPath, ha)
		mux.HandleFunc("POST "+HALoginPath, ha)
		mux.HandleFunc("POST "+HAAppLogPath, ha)
		mux.HandleFunc("POST "+HAGatewayPath, ha)
	}
	mux.HandleFunc("GET "+nodeidentity.HeartbeatPath, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(nodeidentity.Heartbeat{NodeID: id, Generation: generation, Capabilities: nodeidentity.Capabilities(version)})
	})
	mux.HandleFunc("GET "+nodeidentity.BuildPath, func(w http.ResponseWriter, _ *http.Request) {
		digest, err := nodeidentity.RunningBinarySHA256()
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(nodeidentity.AgentBuild{SHA256: digest, Capabilities: nodeidentity.Capabilities(version)})
	})
	mux.HandleFunc("GET "+nodeidentity.ResourcesPath, func(w http.ResponseWriter, r *http.Request) {
		resources, err := host.HostResources(r.Context(), root)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(resources)
	})
	mux.HandleFunc("GET "+nodeidentity.PortPath+"{port}", func(w http.ResponseWriter, r *http.Request) {
		text := r.PathValue("port")
		port, err := strconv.Atoi(text)
		if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != text {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		available, err := host.HostPortAvailable(r.Context(), port)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(contracts.HostPortAvailability{Port: port, Available: available})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		w.Header().Set(IDHeader, id)
		w.Header().Set(GenerationHeader, strconv.FormatInt(generation, 10))
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		if runtime != nil && (BackupRoute(r, r.Header.Get(ProjectHeader)) || strings.HasPrefix(r.URL.Path, "/internal/v1/projects/") || strings.HasPrefix(r.URL.Path, AuthPrefix+"/") || (managedTLS && r.URL.Path == StagePath)) {
			if r.Header.Get(IDHeader) != id || r.Header.Get(GenerationHeader) != strconv.FormatInt(generation, 10) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			runtime.ServeHTTP(w, r)
			return
		}
		limit := 2500 * time.Millisecond
		if runtime != nil && (r.URL.Path == HAPurgePath || r.URL.Path == HASeedPath || r.URL.Path == HAPrimaryPath || r.URL.Path == HAStandbyPath || r.URL.Path == HASwitchPath || r.URL.Path == HAWriterPath || r.URL.Path == HALoginPath || r.URL.Path == HAAppLogPath || r.URL.Path == HAAppPath || r.URL.Path == HAGatewayPath) {
			limit = 145 * time.Second
		}
		if runtime != nil && r.URL.Path == HAPostgresReloadPath {
			limit = 32 * time.Second
		}
		if runtime != nil && r.URL.Path == HADCSPath {
			// etcd may transfer leadership during shutdown before Docker can remove the member.
			limit = 20 * time.Second
		}
		ctx, cancel := context.WithTimeout(r.Context(), limit)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

func Decode(body io.Reader, target any) error {
	const limit = 16 << 10
	reader := &io.LimitedReader{R: body, N: limit + 1}
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF || reader.N == 0 {
		return nodeidentity.ErrIdentity
	}
	return nil
}
