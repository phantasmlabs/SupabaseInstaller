package render

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"supabase-manager/internal/contracts"
)

func clusterInput() Input {
	cfg := testConfiguration()
	cfg.Services.Realtime, cfg.Services.Storage, cfg.Services.Imgproxy = true, true, true
	cfg.Services.Functions, cfg.Services.Supavisor = true, true
	cfg.Services.Logs, cfg.Services.Vector = true, true
	return Input{Slug: "bee", APIPort: 18001, Configuration: cfg, RuntimeSecrets: map[string]string{SecretLogsPublic: "public", SecretLogsPrivate: "private"}}
}

func TestClusterProjectUsesOnlyWriter(t *testing.T) {
	in := clusterInput()
	writer := contracts.HAWriterEndpoint{Host: "write.internal.example", Port: 7101}
	standalone, err := Project(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ClusterProject(in, writer)
	if err != nil {
		t.Fatal(err)
	}
	if out.ComposeProjectName != "supabase-ha-app-bee" || !strings.Contains(out.Env, "POSTGRES_HOST=write.internal.example\n") || !strings.Contains(out.Env, "POSTGRES_PORT=7101\n") || slices.Contains(out.EnabledComposeServices, "db") || !slices.Contains(out.EnabledComposeServices, "ha-admin") {
		t.Fatal("incorrect project, environment or services")
	}
	for _, forbidden := range []string{"db-config", "volumes/db/", "${POSTGRES_HOST}", "${POSTGRES_PORT}", "@db:", "volumes/pooler/pooler.exs"} {
		if strings.Contains(out.Compose, forbidden) {
			t.Errorf("found stale database reference %s", forbidden)
		}
	}
	var doc struct {
		Name     string
		Services map[string]map[string]any
	}
	if err := yaml.Unmarshal([]byte(out.Compose), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Name != out.ComposeProjectName || doc.Services["db"] != nil {
		t.Fatal("local database retained or project collision")
	}
	for name, s := range doc.Services {
		deps, _ := s["depends_on"].(map[string]any)
		if _, ok := deps["db"]; ok {
			t.Errorf("%s depends on db", name)
		}
	}
	for name, key := range map[string]string{"functions": "SUPABASE_DB_URL", "storage": "DATABASE_URL", "auth": "GOTRUE_DB_DATABASE_URL", "rest": "PGRST_DB_URI", "analytics": "POSTGRES_BACKEND_URL", "supavisor": "DATABASE_URL"} {
		env, _ := doc.Services[name]["environment"].(map[string]any)
		url, _ := env[key].(string)
		if !strings.Contains(url, "${POSTGRES_PASSWORD}@write.internal.example:7101/") {
			t.Errorf("%s URL bypasses writer", name)
		}
	}
	for name, keys := range map[string][2]string{"meta": {"PG_META_DB_HOST", "PG_META_DB_PORT"}, "studio": {"POSTGRES_HOST", "POSTGRES_PORT"}, "realtime": {"DB_HOST", "DB_PORT"}, "analytics": {"DB_HOSTNAME", "DB_PORT"}, "supavisor": {"POSTGRES_HOST", "POSTGRES_PORT"}, "ha-admin": {"PGHOST", "PGPORT"}} {
		env, _ := doc.Services[name]["environment"].(map[string]any)
		if env[keys[0]] != writer.Host || env[keys[1]] != "7101" {
			t.Errorf("%s bypasses writer", name)
		}
	}
	admin := doc.Services["ha-admin"]
	env, _ := admin["environment"].(map[string]any)
	if env["PGTARGETSESSIONATTRS"] != "read-write" || env["PGPASSWORD"] != "${POSTGRES_PASSWORD}" || admin["ports"] != nil || admin["volumes"] != nil || !reflect.DeepEqual(admin["entrypoint"], []any{"sleep", "infinity"}) {
		t.Fatal("unsafe admin client")
	}
	pool := doc.Services["supavisor"]
	if !reflect.DeepEqual(pool["ports"], []any{"127.0.0.1:6544:5432", "127.0.0.1:6543:6543"}) || !strings.Contains(out.Compose, "./.manager-runtime/current/ha-pooler.exs:/etc/pooler/pooler.exs:ro,z") {
		t.Fatal("pooler listener or tenant mount changed")
	}
	again, err := Project(in)
	if err != nil || !reflect.DeepEqual(standalone, again) || !strings.Contains(again.Env, "POSTGRES_HOST=db\n") {
		t.Fatal("cluster render affected standalone")
	}
}

func TestClusterProjectRejectsUnsafeBindings(t *testing.T) {
	writer := contracts.HAWriterEndpoint{Host: "write.internal.example", Port: 7101}
	in := clusterInput()
	if _, err := ClusterProject(in, contracts.HAWriterEndpoint{}); err == nil {
		t.Fatal("accepted missing writer")
	}
	in.Configuration.Services.DirectDB = true
	in.Configuration.Network.DirectDatabasePort = 6100
	if _, err := ClusterProject(in, writer); err == nil {
		t.Fatal("accepted local database port")
	}
	in = clusterInput()
	compose, err := LoadOfficialCompose(in.Configuration, testTemplateFiles)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := yaml.Marshal(compose)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{strings.Replace(string(raw), "@${POSTGRES_HOST}:${POSTGRES_PORT}/", "@db:5432/", 1), strings.Replace(string(raw), "./volumes/pooler/pooler.exs", "./unknown.exs", 1)} {
		in.TemplateCompose = []byte(bad)
		if _, err := ClusterProject(in, writer); err == nil {
			t.Fatal("accepted stale template")
		}
	}
}

func TestClusterProjectComposeConfig(t *testing.T) {
	if os.Getenv("HA_RENDER_COMPOSE_TEST") != "1" {
		t.Skip("set HA_RENDER_COMPOSE_TEST=1 to check Compose interpolation")
	}
	in := clusterInput()
	in.FunctionsViaPool = true
	in.Secrets.PoolerTenantID = "lab"
	out, err := ClusterProject(in, contracts.HAWriterEndpoint{Host: "writer.internal.example", Port: 7101})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".manager-runtime/current"), 0700); err != nil {
		t.Fatal(err)
	}
	for file, data := range map[string]string{"docker-compose.yml": out.Compose, ".env": out.Env, ".manager-runtime/current/.env.functions": out.FunctionsEnv} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("docker", "compose", "--file", "docker-compose.yml", "--env-file", ".env", "config", "--format", "json")
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH"), "POSTGRES_HOST=wrong.invalid", "POSTGRES_PORT=5555"}
	data, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "postgresql://postgres.lab:") || !strings.Contains(string(data), "@supavisor:5432/postgres") {
		t.Fatal("Functions session pool binding failed")
	}
	if strings.Contains(string(data), "wrong.invalid") || !strings.Contains(string(data), "@writer.internal.example:7101/") {
		t.Fatal("shell redirected writer")
	}
}

func TestClusterFunctionsViaSessionPool(t *testing.T) {
	in := clusterInput()
	in.FunctionsViaPool = true
	in.Secrets.PoolerTenantID = "abc_def-4"
	writer := contracts.HAWriterEndpoint{Host: "writer.example.org", Port: 7081}
	out, err := ClusterProject(in, writer)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct {
			Environment map[string]string
			DependsOn   map[string]struct{ Condition string } `yaml:"depends_on"`
		}
	}
	if err := yaml.Unmarshal([]byte(out.Compose), &doc); err != nil {
		t.Fatal(err)
	}
	fn := doc.Services["functions"]
	if fn.Environment["SUPABASE_DB_URL"] != "postgresql://postgres.${POOLER_TENANT_ID}:${POSTGRES_PASSWORD}@supavisor:5432/${POSTGRES_DB}" || fn.DependsOn["supavisor"].Condition != "service_healthy" || fn.DependsOn["function-log-collector"].Condition != "service_started" || !strings.Contains(out.Env, "POOLER_TENANT_ID=abc_def-4\n") {
		t.Fatal("incorrect pooled function settings")
	}
	in.Secrets.PoolerTenantID = "abc@wrong.invalid"
	if _, err := ClusterProject(in, writer); err == nil {
		t.Fatal("accepted invalid tenant")
	}
	in.Secrets.PoolerTenantID = "abc_def-4"
	in.Configuration.Services.Supavisor = false
	if _, err := ClusterProject(in, writer); err == nil {
		t.Fatal("accepted missing session pool")
	}
}
