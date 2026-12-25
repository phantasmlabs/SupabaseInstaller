// ha-app-check runs from a trusted repository checkout. By default it never starts
// containers. The selected official snapshot must match a trusted digest.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/haapp"
	"supabase-manager/apps/provisioner/internal/officialtemplate"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/apps/provisioner/internal/render"
	"supabase-manager/apps/provisioner/internal/secrets"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
)

func main() {
	args := os.Args[1:]
	live := len(args) >= 1 && args[0] == "--live"
	if live {
		args = args[1:]
	}
	gateway := live && len(args) > 0 && args[0] == "--gateway"
	if gateway {
		args = args[1:]
	}
	if len(args) != 2 || strings.HasPrefix(args[0], "--") || strings.HasPrefix(args[1], "--") {
		fmt.Fprintln(os.Stderr, "usage: ha-app-check [--live [--gateway]] allocation.json server.json")
		os.Exit(2)
	}
	timeout := time.Minute
	if live {
		timeout = 6 * time.Minute
	}
	if gateway {
		timeout = 12 * time.Minute
	}
	// Allow the live lab to resume paused containers and remove its private
	// network on an ordinary interruption.
	parent, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	snapshot, err := officialtemplate.SelectedSnapshot()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := runCheck(ctx, args[0], args[1], snapshot, compose.OSExecutor{}, os.Stdout, live, gateway); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Round-trip canonical JSON also rejects duplicate keys, truncated or
// overlong arrays, alias keys and accidental wrappers from API responses.
func readRecord(path string, v any) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit || json.Unmarshal(data, v) != nil {
		return false
	}
	out, err := json.Marshal(v)
	a, b := jsontext.Value(data), jsontext.Value(out)
	return err == nil && a.Canonicalize() == nil && b.Canonicalize() == nil && bytes.Equal(a, b)
}

func check(ctx context.Context, allocation, server string, snapshot officialtemplate.Snapshot, executor compose.Executor, out io.Writer) error {
	return runCheck(ctx, allocation, server, snapshot, executor, out, false, false)
}
func runCheck(ctx context.Context, allocation, server string, snapshot officialtemplate.Snapshot, executor compose.Executor, out io.Writer, live, gateway bool) (result error) {
	var a contracts.HAAllocation
	var s contracts.HAServer
	if !readRecord(allocation, &a) || !readRecord(server, &s) || s.State != "prepared" || habootstrap.ValidateServer(s, a) != nil {
		return errors.New("expected a matching prepared manifest and active allocation")
	}
	in, err := sampleInput(a, s, snapshot)
	if err != nil {
		return err
	}
	base, err := os.MkdirTemp("", "sbi-ha-app-")
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, os.RemoveAll(base)) }()
	runner := compose.NewRunner(executor)
	var report [3][]string
	var replicas [3]map[string]int
	for j, m := range s.Members {
		root, err := projectfs.New(filepath.Join(base, m.Seat))
		if err != nil {
			return err
		}
		defer root.Close()
		candidate, err := haapp.Stage(root, s, a, m.NodeID, m.Generation, in)
		if err != nil {
			return fmt.Errorf("seat %s: %w", m.Seat, err)
		}
		project, err := candidate.Commit()
		if err != nil {
			return err
		}
		if err := runner.Validate(ctx, project); err != nil {
			return fmt.Errorf("seat %s: docker compose config failed", m.Seat)
		}
		if live {
			if err := exercise(ctx, project, m.Replicas["postgrest"], m.Replicas["functions"], in.Secrets.DatabasePassword, gateway); err != nil {
				return fmt.Errorf("seat %s: %w", m.Seat, err)
			}
		}
		if err := candidate.Discard(); err != nil {
			return err
		}
		report[j] = candidate.Services
		replicas[j] = m.Replicas
	}
	started := []string{}
	scope := "local-compose-config"
	if live {
		scope = "isolated-rest-functions-http"
		started = []string{"rest", "functions"}
	}
	reportData := map[string]any{"manifestSha256": s.ManifestSHA256, "servicesBySeat": report, "replicasBySeat": replicas, "scope": scope, "started": live, "startedServices": started}
	if gateway {
		reportData["scope"] = "isolated-envoy-http"
		reportData["gateway"] = map[string]any{"routes": []string{"/rest/", "/functions/health"}, "roundsPerCheck": 2, "restStop": true, "functionsPause": true, "recovery": true}
	}
	return json.NewEncoder(out).Encode(reportData)
}
func sampleInput(a contracts.HAAllocation, s contracts.HAServer, snapshot officialtemplate.Snapshot) (render.Input, error) {
	files := map[string][]byte{}
	for _, name := range []string{"docker-compose.yml", "docker-compose.pg17.yml", ".env.example", "volumes/db/_supabase.sql", "volumes/pooler/pooler.exs"} {
		data := snapshot.Files[name]
		if len(data) == 0 {
			return render.Input{}, fmt.Errorf("missing official asset %s", name)
		}
		files[name] = data
	}
	keys, err := secrets.Generate(rand.Reader)
	if err != nil {
		return render.Input{}, err
	}
	i, b := a.Plan.Ingress, a.Plan.Budget
	cfg := contracts.ProjectConfiguration{
		Revision: 1, General: contracts.GeneralConfig{Domain: i.HTTPHost, SiteURL: "https://" + i.HTTPHost, SupabaseVersion: snapshot.Ref},
		Services: contracts.Services{Database: true, Gateway: true, Auth: true, REST: true, Functions: true, Storage: true, Supavisor: true},
		Database: contracts.DatabaseConfig{Version: "17"},
		Auth:     contracts.AuthConfig{Enabled: true, JWTExpiry: 3600, Email: contracts.EmailAuthConfig{Enabled: true, AllowSignup: true}},
		Storage:  contracts.StorageConfig{Backend: contracts.StorageBackendS3, Bucket: "sample", Region: "us-east-1", Endpoint: "https://storage.invalid", AccessKeyID: "sample", SecretAccessKeySet: true},
		Pooler:   contracts.PoolerConfig{SessionPort: i.SessionPort, TransactionPort: i.TransactionPort, InternalDBPoolSize: b.PoolerInternal, MaxClientConnections: b.PoolerClients},
	}
	cfg.Network.APIPort = i.HTTPPort
	for _, svc := range a.Plan.Services {
		if svc.Name == "supavisor" {
			cfg.Pooler.PoolSize = svc.Pool
		}
	}
	return render.Input{TemplateFiles: files, Configuration: cfg, ProjectID: s.ID, Slug: s.Slug, Secrets: keys, RuntimeSecrets: map[string]string{render.SecretStorageKey: "sample"}, ProvisionerImageRef: "supabase-provisioner:local-check"}, nil
}
