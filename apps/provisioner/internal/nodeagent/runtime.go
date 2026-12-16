package nodeagent

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"supabase-manager/apps/provisioner/internal/compose"
	"supabase-manager/apps/provisioner/internal/dbbackup"
	"supabase-manager/apps/provisioner/internal/health"
	"supabase-manager/apps/provisioner/internal/projectfs"
	"supabase-manager/apps/provisioner/internal/proxy"
	provisionerruntime "supabase-manager/apps/provisioner/internal/runtime"
	"supabase-manager/apps/provisioner/internal/server"
	"supabase-manager/internal/nodeidentity"
)

// Runtime writes require an explicit host-side opt-in. A credential check
// must not open a project root, whose startup recovery may change files.
func runtimeHandler(nodeID, root string, source *health.DockerSource) (http.Handler, bool, func(), error) {
	switch os.Getenv("NODE_RUNTIME") {
	case "":
		return nil, false, nil, nil
	case "enabled":
	default:
		return nil, false, nil, errors.New("invalid NODE_RUNTIME")
	}
	image := os.Getenv("PROVISIONER_IMAGE_REF")
	profile := os.Getenv("SUPABASE_RUNTIME_PROFILE")
	if image == "" || strings.Contains(image, "${") || (profile != "" && profile != "compact" && profile != "upstream") || root == "/" || filepath.Clean(root) != root {
		return nil, false, nil, errors.New("invalid node runtime configuration")
	}
	var proxyClient proxy.Client = proxy.DisabledClient{}
	var stager proxy.CertificateStager
	if file := os.Getenv("NODE_NGINX_TOKEN_FILE"); file != "" {
		info, err := os.Lstat(file)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 4097 {
			return nil, false, nil, errors.New("invalid node Nginx token file or permissions")
		}
		token, err := os.ReadFile(file)
		value := strings.TrimSuffix(string(token), "\n")
		if err != nil || len(value) < 32 || len(value) > 4096 || strings.ContainsAny(strings.TrimRight(value, "="), "\n\r\t =") || strings.Contains(value, "replace-with") {
			return nil, false, nil, errors.New("invalid node Nginx token")
		}
		client := proxy.NewManagedClient("/run/supabase-manager/nginx-proxy-agent.sock", value)
		proxyClient, stager = client, client
	}
	var repository *dbbackup.Repository
	dir, key := os.Getenv("DATABASE_BACKUP_ROOT"), os.Getenv("DATABASE_BACKUP_KEY_FILE")
	if dir != "" || key != "" {
		var err error
		repository, err = dbbackup.Open(dir, key, dbbackup.Docker{})
		if err != nil {
			return nil, false, nil, err
		}
	}
	if os.Getenv("NODE_ACTION") == "check" {
		return nil, false, nil, nil
	}
	// Isolate runtime startup recovery from pre-existing local project trees.
	projectRoot := filepath.Join(root, ".node-"+nodeID)
	fs, err := projectfs.New(projectRoot)
	if err != nil {
		return nil, false, nil, err
	}
	backend := provisionerruntime.NewBackend(fs, compose.NewRunner(compose.OSExecutor{}), health.NewInspector(source), proxyClient)
	backend.SetProvisionerImageRef(image)
	backend.SetUseUpstreamResources(profile == "upstream")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	if repository != nil {
		go func() { defer close(done); repository.RunWAL(ctx, projectRoot) }()
	} else {
		close(done)
	}
	handler := server.NewNodeRuntime(server.Options{Backups: repository, ProjectFS: fs, Backend: backend, CertificateStager: stager}, nodeID, stager != nil)
	return handler, stager != nil, func() { cancel(); <-done; fs.Close() }, nil
}

// BackupWorkspace is limited to host-admin commands inside the enrolled
// runtime container. It never opens a second projectfs startup recovery.
func BackupWorkspace() (string, string, error) {
	dir, root := os.Getenv("NODE_STATE_DIR"), os.Getenv("NODE_PROJECT_ROOT")
	if os.Getenv("PROVISIONER_MODE") != "node" || os.Getenv("NODE_ACTION") != "serve" || os.Getenv("NODE_RUNTIME") != "enabled" ||
		!filepath.IsAbs(root) || root == "/" || filepath.Clean(root) != root || checkDir(dir) != nil {
		return "", "", dbbackup.ErrSource
	}
	st, err := load(dir, active)
	if err != nil || st.ID != st.Grant.NodeID || !nodeidentity.ValidName(st.ID) || st.ID == "local" {
		return "", "", dbbackup.ErrSource
	}
	return filepath.Join(root, ".node-"+st.ID), st.ID, nil
}
