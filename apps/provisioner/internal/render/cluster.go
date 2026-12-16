package render

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"supabase-manager/internal/contracts"
)

var tenantIDPattern = regexp.MustCompile("^[A-Za-z0-9_-]{1,128}$")

// ClusterProject renders only the application plane. A direct database listener
// belongs to the independent writer tier and must never publish the local db.
func ClusterProject(input Input, writer contracts.HAWriterEndpoint) (OutputFiles, error) {
	if !writer.Valid() {
		return OutputFiles{}, fmt.Errorf("invalid cluster writer endpoint")
	}
	cfg := input.Configuration
	if !cfg.Services.Database || cfg.Database.DirectPort || cfg.Services.DirectDB {
		return OutputFiles{}, fmt.Errorf("cluster applications require a database and cannot publish a direct database port")
	}
	if input.FunctionsViaPool && (!cfg.Services.Functions || !cfg.Services.Supavisor || !tenantIDPattern.MatchString(input.Secrets.PoolerTenantID)) {
		return OutputFiles{}, fmt.Errorf("pooled Functions require Functions, Supavisor and a valid tenant ID")
	}
	return renderProject(input, &writer)
}

// Pin every writer reference in the rendered Compose document too. A shell
// POSTGRES_HOST would otherwise take precedence over the Manager's .env file.
func bindClusterWriter(compose, services map[string]any, writer contracts.HAWriterEndpoint, functionsViaPool bool, pools map[string]int) error {
	db := services["db"].(map[string]any)
	delete(services, "db")
	volumes, _ := compose["volumes"].(map[string]any)
	delete(volumes, "db-config")
	if len(volumes) == 0 {
		delete(compose, "volumes")
	}
	selected := map[string]bool{}
	for name := range services {
		selected[name] = true
	}
	for _, raw := range services {
		pruneDependencies(raw.(map[string]any), selected)
	}

	port := strconv.Itoa(writer.Port)
	const (
		host     = "${POSTGRES_HOST}"
		portRef  = "${POSTGRES_PORT}"
		target   = "@" + host + ":" + portRef + "/"
		appDB    = ":${POSTGRES_PASSWORD}" + target + "${POSTGRES_DB}"
		systemDB = ":${POSTGRES_PASSWORD}" + target + "_supabase"
	)
	replace := strings.NewReplacer(host, writer.Host, portRef, port)
	for name, bindings := range map[string]map[string]string{
		"auth":      {"GOTRUE_DB_DATABASE_URL": "postgres://supabase_auth_admin" + appDB},
		"rest":      {"PGRST_DB_URI": "postgres://authenticator" + appDB},
		"meta":      {"PG_META_DB_HOST": host, "PG_META_DB_PORT": portRef},
		"studio":    {"POSTGRES_HOST": host, "POSTGRES_PORT": portRef},
		"storage":   {"DATABASE_URL": "postgres://supabase_storage_admin" + appDB},
		"functions": {"SUPABASE_DB_URL": "postgresql://postgres" + appDB},
		"realtime":  {"DB_HOST": host, "DB_PORT": portRef},
		"analytics": {"DB_HOSTNAME": host, "DB_PORT": portRef, "POSTGRES_BACKEND_URL": "postgresql://supabase_admin" + systemDB},
		"supavisor": {"POSTGRES_HOST": host, "POSTGRES_PORT": portRef, "DATABASE_URL": "ecto://supabase_admin" + systemDB},
	} {
		service, ok := services[name].(map[string]any)
		if !ok {
			continue
		}
		env, _ := service["environment"].(map[string]any)
		for key, expected := range bindings {
			if env[key] != expected {
				return fmt.Errorf("unexpected database binding for %s.%s", name, key)
			}
			env[key] = replace.Replace(expected)
		}
	}
	if pools != nil {
		for _, item := range []struct{ service, key, plan string }{{"auth", "GOTRUE_DB_MAX_POOL_SIZE", "auth"}, {"rest", "PGRST_DB_POOL", "postgrest"}, {"storage", "DB_POOL_SIZE", "storage"}} {
			service, _ := services[item.service].(map[string]any)
			env, _ := service["environment"].(map[string]any)
			size := pools[item.plan]
			if env == nil || size < 1 || size > 100000 {
				return fmt.Errorf("invalid cluster pool for %s", item.service)
			}
			env[item.key] = strconv.Itoa(size)
		}
	}
	if functionsViaPool {
		// The session listener is always internal port 5432. The externally
		// published session port and upstream writer port are independent.
		functions := services["functions"].(map[string]any)
		env := functions["environment"].(map[string]any)
		env["SUPABASE_DB_URL"] = "postgresql://postgres.${POOLER_TENANT_ID}:${POSTGRES_PASSWORD}@supavisor:5432/${POSTGRES_DB}"
		deps, _ := functions["depends_on"].(map[string]any)
		if deps == nil {
			deps = map[string]any{}
			functions["depends_on"] = deps
		}
		deps["supavisor"] = map[string]any{"condition": "service_healthy"}
	}
	if pool, ok := services["supavisor"].(map[string]any); ok {
		mounts, _ := pool["volumes"].([]any)
		if len(mounts) != 1 || mounts[0] != "./volumes/pooler/pooler.exs:/etc/pooler/pooler.exs:ro,z" {
			return fmt.Errorf("unexpected Supavisor tenant configuration mount")
		}
		mounts[0] = "./.manager-runtime/current/ha-pooler.exs:/etc/pooler/pooler.exs:ro,z"
		pool["volumes"] = append(mounts, "./.manager-runtime/current/ha-pooler-verify.exs:/etc/pooler/verify.exs:ro,z")
	}
	// Override the image entrypoint so this psql client cannot bootstrap Postgres.
	services["ha-admin"] = map[string]any{
		"image": db["image"], "entrypoint": []string{"sleep", "infinity"}, "command": []string{},
		"restart": "unless-stopped",
		"environment": map[string]string{
			"PGHOST": writer.Host, "PGPORT": port, "PGUSER": "supabase_admin", "PGDATABASE": "postgres",
			"PGPASSWORD": "${POSTGRES_PASSWORD}", "PGTARGETSESSIONATTRS": "read-write", "PGCONNECT_TIMEOUT": "5",
		},
	}
	return nil
}
