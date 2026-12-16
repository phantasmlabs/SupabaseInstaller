// Package haapp builds a private application generation from a prepared server.
// Callers supply an isolated application root, never a standalone project root.
package haapp

import (
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"
	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/hapooler"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/apps/provisioner/internal/render"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/habootstrap"
)

type Candidate struct {
	Services []string
	Discard  func() error
	Commit   func() (compose.ProjectRef, error)
}

// Stage keeps all application services co-located on each seat. Never
// silently collapse placement, bypass a planned pool or expose an extra port.
func Stage(root *projectfs.Root, server contracts.HAServer, a contracts.HAAllocation, node string, generation int64, input render.Input) (*Candidate, error) {
	if server.State != "prepared" || habootstrap.ValidateServer(server, a) != nil {
		return nil, errors.New("invalid or inactive server manifest")
	}
	var member contracts.HAServerMember
	for _, m := range server.Members {
		if m.NodeID == node && m.Generation == generation {
			member = m
		}
	}
	i := a.Plan.Ingress
	writer := contracts.HAWriterEndpoint{Host: i.WriterHost, Port: i.WriterPort}
	if member.Seat == "" || !writer.Valid() || !contracts.ValidHAHost(i.HTTPHost) || !contracts.ValidHAHost(i.SQLHost) ||
		i.Applications != "writer" || i.Management != "writer" || i.Session != "writer" || i.Transaction != "writer" || (i.Direct != "disabled" && (i.Direct != "writer" || a.Plan.Budget.DirectClients <= 0)) || i.TLS != "external" ||
		member.Ports["http"] == 0 || member.Ports["session"] == 0 || member.Ports["transaction"] == 0 {
		return nil, errors.New("unsupported HA ingress or node generation")
	}
	cfg := &input.Configuration
	svc := cfg.Services
	if !svc.Functions || !svc.Auth || !svc.REST || !svc.Gateway || !svc.Supavisor || !svc.Storage || a.Plan.Storage != "shared" ||
		(cfg.Storage.Backend != contracts.StorageBackendS3 && cfg.Storage.Backend != contracts.StorageBackendAWSS3 && cfg.Storage.Backend != contracts.StorageBackendR2) ||
		cfg.Storage.Bucket == "" || cfg.Storage.AccessKeyID == "" || input.RuntimeSecrets[render.SecretStorageKey] == "" ||
		input.Secrets.DatabasePassword == "" || input.Secrets.JWTSecret == "" {
		return nil, errors.New("HA requires the standard application services, project keys and shared object storage")
	}
	if cfg.General.Domain != i.HTTPHost || cfg.Network.APIPort != i.HTTPPort || cfg.Pooler.SessionPort != i.SessionPort || cfg.Pooler.TransactionPort != i.TransactionPort ||
		cfg.Pooler.InternalDBPoolSize != a.Plan.Budget.PoolerInternal || cfg.Pooler.MaxClientConnections != a.Plan.Budget.PoolerClients ||
		input.Slug != server.Slug || input.ProjectID != server.ID {
		return nil, errors.New("application identity, ports or pool budget differ from allocation")
	}
	input.FunctionsViaPool = false
	pools := map[string]int{}
	for _, s := range a.Plan.Services {
		if n := member.Replicas[s.Name]; n < 1 || n > 1 && s.Name != "postgrest" && s.Name != "functions" {
			return nil, fmt.Errorf("unsupported replica count for %s on %s", s.Name, member.Seat)
		}
		switch {
		case s.Name == "gateway" && s.Path == "none":
			continue
		case s.Name == "functions" && s.Path == "pooler":
			input.FunctionsViaPool = true
		case s.Name != "gateway" && s.Path == "direct":
		default:
			return nil, fmt.Errorf("unsupported application route for %s", s.Name)
		}
		if s.Pool < 1 || s.Pool > 100000 {
			return nil, errors.New("invalid pool size")
		}
		pools[s.Name] = s.Pool
	}
	if cfg.Pooler.PoolSize != pools["supavisor"] {
		return nil, errors.New("pool size differs from allocation")
	}
	template, err := render.LoadOfficialCompose(*cfg, input.TemplateFiles)
	if err != nil {
		return nil, err
	}
	if err := applyReplicas(template, member.Replicas); err != nil {
		return nil, err
	}
	input.TemplateCompose, err = yaml.Marshal(template)
	if err != nil {
		return nil, err
	}
	input.TemplateEnv = input.TemplateFiles[".env.example"]
	input.APIPort = i.HTTPPort
	input.ClusterPools = pools
	out, err := render.ClusterProject(input, writer)
	if err != nil {
		return nil, err
	}
	_, discard, commit, err := root.StageRuntimeFilesWithRef(server.Slug, projectfs.RuntimeFiles{
		Compose: []byte(out.Compose), Env: []byte(out.Env), FunctionsEnv: []byte(out.FunctionsEnv),
		MailerTemplates: out.MailerTemplates, TemplateFiles: input.TemplateFiles, HAPoolerScript: hapooler.Script(), HAPoolerVerify: hapooler.VerifyScript(),
	})
	if err != nil {
		return nil, err
	}
	// Functions reads its env file through current. A staged candidate must
	// never run with a previous generation's environment.
	return &Candidate{Services: out.EnabledComposeServices, Discard: discard, Commit: func() (compose.ProjectRef, error) {
		if err := commit(); err != nil {
			return compose.ProjectRef{}, err
		}
		ref, err := root.CurrentRuntimeGeneration(server.Slug)
		if err != nil {
			return compose.ProjectRef{}, err
		}
		return compose.ProjectRef{Slug: server.Slug, Dir: ref.ProjectDir, ComposeFile: ref.ComposeFile, EnvFile: ref.EnvFile, Writer: &writer}, nil
	}}, nil
}

// Only scale services with no host listener, local mutable application state
// or singleton startup duties. Compose DNS retains the logical service name.
// The renderer drops the official container_name before publishing Compose.
func applyReplicas(template map[string]any, counts map[string]int) error {
	services, _ := template["services"].(map[string]any)
	for plan, name := range map[string]string{"postgrest": "rest", "functions": "functions"} {
		count := counts[plan]
		svc, _ := services[name].(map[string]any)
		if svc == nil || svc["scale"] != nil || svc["deploy"] != nil {
			return fmt.Errorf("unexpected replica settings for %s", name)
		}
		if count == 1 {
			continue
		}
		if svc["ports"] != nil || svc["network_mode"] != nil || svc["hostname"] != nil || svc["volumes_from"] != nil {
			return fmt.Errorf("cannot scale host-bound service %s", name)
		}
		if name == "functions" {
			// Replicas may share code read-only. Keep writable Deno caches private
			// to each container rather than sharing the project's named volume.
			mounts, _ := svc["volumes"].([]any)
			if len(mounts) != 2 || mounts[0] != "./volumes/functions:/home/deno/functions:z" || mounts[1] != "deno-cache:/root/.cache/deno" {
				return errors.New("unexpected Functions mounts")
			}
			mounts[0] = "./volumes/functions:/home/deno/functions:ro,z"
			mounts[1] = "/root/.cache/deno"
		} else if svc["volumes"] != nil {
			return errors.New("cannot scale stateful PostgREST")
		}
		svc["deploy"] = map[string]any{"replicas": count}
	}
	return nil
}
