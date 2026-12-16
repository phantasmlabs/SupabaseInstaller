package render

import (
	"fmt"
	"strings"

	"supabase-manager/internal/contracts"
)

// A shared Docker host exposes all its CPUs to every service. Avoid allocating
// a full host's worth of workers and per-worker GC space for each project.
func applyCompactResources(name, image string, service map[string]any) {
	repository, _, _ := strings.Cut(strings.TrimPrefix(image, "docker.io/"), "@")
	repository, _, _ = strings.Cut(repository, ":")
	if repository == "envoyproxy/envoy" && isGateway(name) {
		// The official wrapper forwards arguments to Envoy. Kong and custom
		// entrypoints have different command contracts.
		entry, _ := service["entrypoint"].([]any)
		_, hasCommand := service["command"]
		if !hasCommand && len(entry) == 2 && entry[0] == "/bin/sh" && entry[1] == "/docker-entrypoint.sh" {
			service["command"] = []string{"--concurrency", "2"}
		}
		return
	}
	env, ok := service["environment"].(map[string]any)
	if !ok {
		return
	}
	var key, value string
	switch {
	case name == "rest" && repository == "postgrest/postgrest":
		key, value = "GHCRTS", "-N2 -A2m"
	case name == "realtime" && repository == "supabase/realtime",
		name == "supavisor" && repository == "supabase/supavisor",
		name == "analytics" && repository == "supabase/logflare":
		if flags, exists := env["ERL_AFLAGS"]; exists && flags != "-proto_dist inet_tcp" {
			return
		}
		if _, exists := env["ERL_ZFLAGS"]; exists {
			return
		}
		key, value = "ERL_FLAGS", "+S 2:2"
	case name == "storage" && repository == "supabase/storage-api",
		name == "studio" && repository == "supabase/studio",
		name == "meta" && repository == "supabase/postgres-meta":
		key, value = "NODE_OPTIONS", "--max-semi-space-size=2"
	default:
		return
	}
	if _, exists := env[key]; !exists {
		env[key] = value
	}
}

func validateServiceConfiguration(config contracts.ProjectConfiguration) error {
	s := config.Services
	if (s.Auth || s.REST || s.Realtime || s.Storage || s.Functions || s.Studio || config.Network.HTTPSMode == contracts.HTTPSModeCaddy) && !s.Gateway {
		return fmt.Errorf("services.gateway: required by enabled public API services")
	}
	if s.Functions && !s.Gateway {
		return fmt.Errorf("services.functions: requires services.gateway")
	}
	if s.Storage && (!s.Database || !s.REST) {
		return fmt.Errorf("services.storage: requires services.database and services.rest")
	}
	if s.DirectDB && !s.Database {
		return fmt.Errorf("services.directDb: requires services.database")
	}
	if s.Realtime && !s.Database {
		return fmt.Errorf("services.realtime: requires services.database")
	}
	if s.Supavisor && !s.Database {
		return fmt.Errorf("services.supavisor: requires services.database")
	}
	if s.Logs && (!s.Database || !s.Vector) {
		return fmt.Errorf("services.logs: requires services.database and services.vector")
	}
	if s.Vector && !s.Logs {
		return fmt.Errorf("services.vector: requires services.logs")
	}
	if s.Studio && !s.PostgresMeta {
		return fmt.Errorf("services.studio: requires services.postgresMeta")
	}
	if s.Imgproxy && !s.Storage {
		return fmt.Errorf("services.imgproxy: requires services.storage")
	}
	return nil
}

func hasEnabledOAuth(providers map[string]contracts.OAuthProviderConfig) bool {
	for _, provider := range providers {
		if provider.Enabled {
			return true
		}
	}
	return false
}

// selectServices maps product capabilities to names in the pinned Compose
// document. It intentionally does not retain unrelated template services.
func selectServices(config contracts.Services, available map[string]any) map[string]bool {
	selected := make(map[string]bool)
	add := func(name string, enabled bool) {
		if enabled && available[name] != nil {
			selected[name] = true
		}
	}
	add("db", config.Database)
	if config.Gateway {
		switch {
		case available["api-gw"] != nil:
			selected["api-gw"] = true
		case available["envoy"] != nil:
			selected["envoy"] = true
		case available["kong"] != nil:
			selected["kong"] = true
		}
	}
	add("auth", config.Auth)
	add("rest", config.REST)
	add("realtime", config.Realtime)
	add("storage", config.Storage)
	add("imgproxy", config.Imgproxy)
	add("meta", config.PostgresMeta)
	add("studio", config.Studio)
	add("functions", config.Functions)
	add("supavisor", config.Supavisor)
	add("analytics", config.Logs)
	add("logflare", config.Logs)
	add("vector", config.Vector)
	if config.Functions {
		add("deno-cache", true)
	}
	if config.Supavisor {
		add("db-config", true)
	}
	// The pinned template's feature services rely on these dependencies. They
	// are selected explicitly only when the capability needing them is on.
	return selected
}
