//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"supabase-manager/tests/capacity"
)

// This fixture is deliberately bounded to a fresh runtime created by the
// disposable harness. Never drop, truncate, or reuse existing tables.
const ordersDDL = `
BEGIN;
CREATE TABLE public.manager_capacity_orders (
    id integer PRIMARY KEY,
    total_cents integer NOT NULL CHECK (total_cents = (id * 37) % 100000)
);
INSERT INTO public.manager_capacity_orders
SELECT n, (n * 37) % 100000 FROM generate_series(0,10000) AS n;
ALTER TABLE public.manager_capacity_orders ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON public.manager_capacity_orders FROM PUBLIC, anon, authenticated;
GRANT SELECT, INSERT ON public.manager_capacity_orders TO anon;
CREATE POLICY read_orders ON public.manager_capacity_orders FOR SELECT TO anon USING (id > 0);
CREATE POLICY create_orders ON public.manager_capacity_orders FOR INSERT TO anon WITH CHECK (id > 10000);
NOTIFY pgrst, 'reload schema';
COMMIT;`

type capacityReport struct {
	RecordedAt     time.Time         `json:"recordedAt"`
	Workload       string            `json:"workload"`
	TemplateRef    string            `json:"templateRef"`
	TemplateSHA256 string            `json:"templateSha256"`
	Profile        string            `json:"profile"`
	Images         map[string]string `json:"images"`
	Postgres       string            `json:"postgres"`
	MaxConnections int               `json:"maxConnections"`
	UpgradeChecks  int               `json:"controlPlaneUpgradeChecks"`
	Stages         []measuredStage   `json:"stages"`
}

type measuredStage struct {
	capacity.Stage
	Resources       resourceSample `json:"resources"`
	ConfirmedWrites int            `json:"confirmedWrites"`
	StoredWrites    int            `json:"cumulativeStoredWrites"`
}

type resourceSample struct {
	Connections int     `json:"clientConnections"`
	Active      int     `json:"activeClientConnections"`
	CPU         float64 `json:"cpuPercent"`
	MemoryMiB   float64 `json:"memoryMiB"`
	Elapsed     float64 `json:"sampleFinishedAtSeconds"`
}

func TestStandaloneCapacity(t *testing.T) {
	if os.Getenv("SUPABASE_MANAGER_E2E_CAPACITY") != "1" {
		t.Skip("use scripts/run-capacity-acceptance.sh")
	}
	root := os.Getenv("SUPABASE_MANAGER_E2E_PROJECT_ROOT")
	base := os.Getenv("SUPABASE_MANAGER_E2E_URL")
	user, password := os.Getenv("SUPABASE_MANAGER_E2E_USERNAME"), os.Getenv("SUPABASE_MANAGER_E2E_PASSWORD")
	reportPath := os.Getenv("SUPABASE_MANAGER_E2E_CAPACITY_REPORT")
	if !filepath.IsAbs(root) || filepath.Base(root) != "projects" || !strings.HasPrefix(filepath.Base(filepath.Dir(root)), "supabase-manager-acceptance.") ||
		os.Getenv("SUPABASE_MANAGER_E2E_RUNTIME_PROJECT_FILE") != filepath.Join(filepath.Dir(root), "capacity-project") ||
		!strings.HasPrefix(base, "http://127.0.0.1:") || user == "" || password == "" || !filepath.IsAbs(reportPath) {
		t.Fatal("capacity test requires the isolated local harness")
	}
	client := &http.Client{Timeout: 30 * time.Second}
	ensureSetup(t, client, base, user, password)
	csrf, cookie := loginAcceptance(t, client, base, user, password)
	created := createCustomSMTPFunctionsProject(t, client, base, cookie, csrf)
	id := created["projectId"].(string)
	project := created["_runtimeProject"].(string)
	recordRuntimeProject(t, project)
	defer func() { cleanupRuntimeProject(t, client, base, id, cookie, csrf) }()
	waitOperation(t, client, base, created["operationId"].(string), cookie, csrf)
	api := base + "/api/projects/" + id
	getProject := func() map[string]any { return getJSON(t, client, api, cookie, csrf) }
	config := func() map[string]any { return getJSON(t, client, api+"/configuration", cookie, csrf) }
	revealAnon := func() string {
		return requestJSON(t, client, http.MethodPost, api+"/secrets/anonKey/reveal", map[string]any{"password": password}, cookie, csrf)["value"].(string)
	}
	slug := getProject()["slug"].(string)
	if project != "supabase-manager-"+slug || !strings.HasPrefix(slug, "task10-") || filepath.Base(slug) != slug {
		t.Fatal("unexpected project identity")
	}
	before := config()
	network := before["configuration"].(map[string]any)["network"].(map[string]any)
	transport := &http.Transport{MaxIdleConns: 64, MaxIdleConnsPerHost: 64, IdleConnTimeout: time.Minute}
	defer transport.CloseIdleConnections()
	probe := capacity.Probe{
		Client: &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		Port:   int(network["apiPort"].(float64)), Anon: revealAnon(),
	}
	if probe.Anon == "" || probe.Port <= 0 || probe.Port > 65535 {
		t.Fatal("missing credentials or invalid API port")
	}
	runtime := inspectCapacityRuntime(t, project)
	report := capacityReport{RecordedAt: time.Now().UTC(), Workload: "orders-v1", Images: runtime.images, Profile: os.Getenv("SUPABASE_RUNTIME_PROFILE")}
	if report.Profile == "" {
		report.Profile = "compact"
	}
	metadata, err := os.ReadFile(filepath.Join(root, slug, "project.json"))
	if err != nil {
		t.Fatal(err)
	}
	var template struct {
		Ref    string `json:"templateRef"`
		Digest string `json:"templateSha256"`
	}
	if err := json.Unmarshal(metadata, &template); err != nil || template.Ref == "" || len(template.Digest) != 64 {
		t.Fatal("runtime template metadata missing")
	}
	report.TemplateRef, report.TemplateSHA256 = template.Ref, template.Digest
	postgres := strings.Split(capacitySQL(t, runtime.db, "SELECT current_setting('server_version'), current_setting('max_connections')"), "|")
	if len(postgres) != 2 {
		t.Fatal("invalid PostgreSQL version probe")
	}
	report.Postgres = postgres[0]
	report.MaxConnections, err = strconv.Atoi(postgres[1])
	if err != nil {
		t.Fatal(err)
	}
	capacitySQL(t, runtime.db, ordersDDL)
	waitForOrders(t, probe)
	// Optional upgrade starts with a baseline Manager and Provisioner. Keep
	// the same database, project, credentials and ports during both restarts.
	if os.Getenv("SUPABASE_MANAGER_E2E_UPGRADE_FROM_TAG") != "" {
		report.Profile = "preserved-from-baseline"
		files := snapshotRuntimeFiles(t, slug)
		for round := 1; round <= 2; round++ {
			upgradeControlPlane(t, root)
			csrf, cookie = loginAcceptance(t, client, base, user, password)
			after := getProject()
			if after["slug"] != slug || after["deployment"].(map[string]any)["mode"] != "standalone" ||
				!reflect.DeepEqual(before, config()) || probe.Anon != revealAnon() {
				t.Fatalf("configuration or identity changed on control plane restart %d", round)
			}
			if runtime.fingerprint != inspectCapacityRuntime(t, project).fingerprint {
				t.Fatalf("runtime containers, start times, mounts or ports changed on restart %d", round)
			}
			assertRuntimeFilesEqual(t, files, snapshotRuntimeFiles(t, slug))
			if failure := probe.Do(t.Context(), capacity.Next(0)); failure != "" {
				t.Fatalf("pre-upgrade key or database probe failed: %s", failure)
			}
			report.UpgradeChecks++
			t.Logf("control plane restart %d preserved the runtime", round)
		}
	}
	if getProject()["deployment"].(map[string]any)["mode"] != "standalone" {
		t.Fatal("unexpected deployment mode")
	}
	if failure := probe.Do(t.Context(), capacity.Action{Kind: capacity.Read}); failure != "" {
		t.Fatalf("RLS exposed the hidden sentinel: %s", failure)
	}
	confirmed := 0
	for i, workers := range []int{4, 16, 64} {
		sample := make(chan sampleResult, 1)
		start := time.Now()
		go func() { sample <- sampleCapacity(t.Context(), runtime, start) }()
		stage := measuredStage{Stage: probe.Run(t.Context(), workers, i*capacity.Requests)}
		observed := <-sample
		if observed.err != nil {
			t.Fatalf("resource sample failed: %v", observed.err)
		}
		stage.Resources = observed.sample
		if stage.Resources.Elapsed > stage.Seconds {
			t.Errorf("resource sample finished after load ended (%.2fs > %.2fs)", stage.Resources.Elapsed, stage.Seconds)
		}
		writes := stage.ByAction[capacity.Write]
		stage.ConfirmedWrites = writes.Requests - writes.Failures
		confirmed += stage.ConfirmedWrites
		// The primary key, value check and exact ID range make this a
		// separate end-to-end check on every successful write.
		want := (i + 1) * capacity.Requests / 10
		audit := capacitySQL(t, runtime.db, fmt.Sprintf("SELECT count(*), count(*) FILTER (WHERE id BETWEEN 10001 AND %d AND total_cents=(id*37)%%100000) FROM public.manager_capacity_orders WHERE id>10000", capacity.SeedRows+want))
		var total, verified int
		if _, err := fmt.Sscanf(audit, "%d|%d", &total, &verified); err != nil {
			t.Fatal("invalid write audit result")
		}
		stage.StoredWrites = total
		report.Stages = append(report.Stages, stage)
		t.Logf("%d workers: %.2f successful req/s, p95 %.3f ms, p99 %.3f ms, failures %d, verified writes %d", workers, stage.SuccessfulRPS, stage.P95, stage.P99, stage.Failures, verified)
		if stage.Failures != 0 || total != want || verified != want || confirmed != want {
			t.Errorf("capacity stage failed: errors=%v confirmed=%d stored=%d verified=%d want=%d", stage.Errors, confirmed, total, verified, want)
			break
		}
	}
	file, err := os.OpenFile(reportPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	err = encoder.Encode(report)
	if closeErr := file.Close(); err != nil || closeErr != nil {
		t.Fatalf("report write failed: %v %v", err, closeErr)
	}
	t.Log("capacity report written to", reportPath)
}

func waitForOrders(t *testing.T, probe capacity.Probe) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; {
		failure := probe.Do(t.Context(), capacity.Next(0))
		if failure == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("PostgREST fixture not ready: %s", failure)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func upgradeControlPlane(t *testing.T, root string) {
	t.Helper()
	project := os.Getenv("SUPABASE_MANAGER_E2E_COMPOSE_PROJECT")
	if project == "" || os.Getenv("MANAGER_IMAGE_TAG") == "" {
		t.Fatal("missing isolated upgrade settings")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, "docker", "compose", "-p", project, "-f", "../../deploy/docker-compose.yml", "--env-file", filepath.Join(filepath.Dir(root), ".env"), "up", "-d", "--wait", "--force-recreate", "--no-build", "--pull", "never", "manager", "provisioner")
	if err := command.Run(); err != nil {
		t.Fatalf("restart isolated control plane: %v", err)
	}
}

func capacitySQL(t *testing.T, db, query string) string {
	t.Helper()
	out, err := queryCapacityDB(t.Context(), db, query)
	if err != nil {
		t.Fatalf("capacity database check failed: %v", err)
	}
	return out
}

func queryCapacityDB(ctx context.Context, db, query string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "exec", "-i", db, "psql", "-X", "-v", "ON_ERROR_STOP=1", "-U", "supabase_admin", "-d", "postgres", "-Atq")
	cmd.Stdin = strings.NewReader(query)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

type capacityRuntime struct {
	ids         []string
	db          string
	images      map[string]string
	fingerprint [32]byte
}

func inspectCapacityRuntime(t *testing.T, project string) capacityRuntime {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "ps", "-q", "--filter", "label=com.docker.compose.project="+project).Output()
	if err != nil || len(out) == 0 {
		t.Fatal("missing capacity runtime")
	}
	ids := strings.Fields(string(out))
	sort.Strings(ids)
	format := `{{index .Config.Labels "com.docker.compose.service"}}|{{.Config.Image}}|{{.Id}}|{{.State.StartedAt}}|{{json .Mounts}}|{{json .NetworkSettings.Ports}}`
	raw, err := exec.CommandContext(ctx, "docker", append([]string{"inspect", "--format", format}, ids...)...).Output()
	if err != nil {
		t.Fatal(err)
	}
	runtime := capacityRuntime{ids: ids, images: map[string]string{}, fingerprint: sha256.Sum256(raw)}
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		fields := strings.SplitN(string(line), "|", 4)
		if len(fields) != 4 || runtime.images[fields[0]] != "" {
			t.Fatal("ambiguous standalone service")
		}
		runtime.images[fields[0]] = fields[1]
		if fields[0] == "db" {
			runtime.db = fields[2]
		}
	}
	if runtime.db == "" {
		t.Fatal("missing standalone database")
	}
	return runtime
}

type sampleResult struct {
	sample resourceSample
	err    error
}

func sampleCapacity(ctx context.Context, runtime capacityRuntime, start time.Time) sampleResult {
	var s resourceSample
	clients, err := queryCapacityDB(ctx, runtime.db, "SELECT count(*), count(*) FILTER (WHERE state='active') FROM pg_stat_activity WHERE backend_type='client backend' AND pid <> pg_backend_pid()")
	if err != nil {
		return sampleResult{err: err}
	}
	if _, err = fmt.Sscanf(clients, "%d|%d", &s.Connections, &s.Active); err != nil {
		return sampleResult{err: err}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", append([]string{"stats", "--no-stream", "--format", "{{.CPUPerc}} {{.MemUsage}}"}, runtime.ids...)...).Output()
	if err != nil {
		return sampleResult{err: err}
	}
	rows := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(rows) != len(runtime.ids) {
		return sampleResult{err: fmt.Errorf("incomplete Docker stats")}
	}
	for _, row := range rows {
		fields := strings.Fields(row)
		if len(fields) < 2 {
			return sampleResult{err: fmt.Errorf("invalid Docker stats")}
		}
		cpu, err := strconv.ParseFloat(strings.TrimSuffix(fields[0], "%"), 64)
		if err != nil {
			return sampleResult{err: err}
		}
		s.CPU += cpu
		value, unit := fields[1], ""
		for _, suffix := range []string{"GiB", "MiB", "KiB", "B"} {
			if strings.HasSuffix(value, suffix) {
				unit = suffix
				break
			}
		}
		mem, err := strconv.ParseFloat(strings.TrimSuffix(value, unit), 64)
		if unit == "" || err != nil {
			return sampleResult{err: fmt.Errorf("invalid Docker memory sample")}
		}
		s.MemoryMiB += mem * map[string]float64{"GiB": 1024, "MiB": 1, "KiB": 1.0 / 1024, "B": 1.0 / (1024 * 1024)}[unit]
	}
	s.CPU = math.Round(s.CPU*100) / 100
	s.MemoryMiB = math.Round(s.MemoryMiB*100) / 100
	s.Elapsed = time.Since(start).Seconds()
	return sampleResult{sample: s}
}
