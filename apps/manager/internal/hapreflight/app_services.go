package hapreflight

import (
	"os"
	"slices"
	"strings"

	"supabase-manager/apps/manager/internal/store"
	"supabase-manager/internal/contracts"
)

func appServiceSettings() ([]string, string, error) {
	raw := os.Getenv("HA_APP_SERVICES")
	if raw == "" {
		return nil, "", nil
	}
	var result []string
	var backend string
	for _, name := range strings.Split(raw, ",") {
		name = strings.TrimSpace(name)
		if slices.Contains(result, name) {
			return nil, "", store.ErrHAConflict
		}
		switch name {
		case "auth", "supavisor":
		case "storage":
			backend = contracts.HAStorageBackendSHA256(os.Getenv("HA_STORAGE_S3_ENDPOINT"), os.Getenv("HA_STORAGE_S3_BUCKET"), os.Getenv("HA_STORAGE_S3_REGION"))
			if backend == "" {
				return nil, "", store.ErrHAConflict
			}
		default:
			return nil, "", store.ErrHAConflict
		}
		result = append(result, name)
	}
	return result, backend, nil
}

func (e *evaluation) appPolicies() {
	services, _, err := appServiceSettings()
	if err != nil {
		e.block("app_settings", "Check Manager HA_APP_SERVICES and the shared S3 endpoint, bucket and region before starting applications.")
		return
	}
	if len(services) == 0 {
		return
	}
	counts := map[string][3]int{}
	for _, s := range e.plan.Services {
		counts[s.Name] = s.Replicas
		if slices.Contains(services, s.Name) && s.Path != "direct" {
			e.block("app_connection", "Use direct writer connections for %s so the connection budget matches the running replicas.", s.Name)
		}
	}
	for i := range e.plan.Members {
		for _, service := range services {
			if counts[service][i] > 0 && (counts["postgrest"][i] == 0 || counts["functions"][i] == 0) {
				e.block("app_placement", "Seat %c needs PostgREST and Functions to run %s.", 'A'+i, service)
			}
		}
	}
}

func selectAppServices(a *contracts.HAApp, replicas map[string]int) error {
	services, backend, err := appServiceSettings()
	if err != nil {
		return err
	}
	for _, name := range services {
		switch name {
		case "auth":
			a.Auth = replicas[name]
		case "supavisor":
			a.Supavisor = replicas[name]
		case "storage":
			a.Storage = replicas[name]
			if a.Storage > 0 {
				a.StorageBackendSHA256 = backend
			}
		}
	}
	if a.Auth > 0 && a.ServerID != "" && a.ServerID == os.Getenv("HA_SOCIAL_SERVER_ID") {
		switch os.Getenv("HA_SOCIAL_MANUAL_LINKING") {
		case "", "false":
			a.AuthManualLinking = false
		case "true":
			a.AuthManualLinking = true
		default:
			return store.ErrHAConflict
		}
		a.AuthAPI, a.AuthSite = os.Getenv("HA_SOCIAL_API_ORIGIN"), os.Getenv("HA_SOCIAL_SITE_ORIGIN")
		if ip := os.Getenv("HA_SOCIAL_LOGIN_IP"); ip != "" {
			a.AuthEgress = strings.TrimPrefix(os.Getenv("SOCIAL_GATEWAY_ORIGIN"), "https://") + ":" + ip
		}
		if a.AuthAPI == "" || !contracts.ValidAuthOrigins(a.Auth, a.AuthAPI, a.AuthSite, a.AuthEgress) {
			return store.ErrHAConflict
		}
	}
	if !a.MatchesServices(replicas) {
		return store.ErrHAConflict
	}
	return nil
}

// Refuse a mixed rollout before creating the first missing seat. Existing
// receipts still describe exactly what must be stopped after a config change.
func checkBatchServices(server contracts.HAServer, apps []contracts.HAApp) error {
	for _, a := range apps {
		if a.ServerID != server.ID || a.State == "stopped" {
			continue
		}
		if a.Seat != "A" && a.Seat != "B" && a.Seat != "C" {
			return ErrAppChanged
		}
		member := server.Members[a.Seat[0]-'A']
		desired := contracts.HAApp{ServerID: server.ID}
		if member.Seat != a.Seat || member.NodeID != a.NodeID || selectAppServices(&desired, member.Replicas) != nil ||
			a.Auth != desired.Auth || a.AuthManualLinking != desired.AuthManualLinking || a.AuthEgress != desired.AuthEgress || a.AuthAPI != desired.AuthAPI || a.AuthSite != desired.AuthSite || a.Storage != desired.Storage || a.Supavisor != desired.Supavisor || a.StorageBackendSHA256 != desired.StorageBackendSHA256 {
			return ErrAppChanged
		}
	}
	return nil
}
