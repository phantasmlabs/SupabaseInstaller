package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/apps/manager/internal/authadmin"
	"supabase-manager/apps/manager/internal/nodes"
)

// Called only by manager_recovery_smoke.py against private temporary sockets.
func TestDisposableManagerRecovery(t *testing.T) {
	dir := os.Getenv("SBI_DISPOSABLE_RECOVERY")
	if dir == "" {
		t.Skip("requires disposable K3s lab")
	}
	if filepath.Dir(dir) != "/private/tmp" && filepath.Dir(dir) != "/tmp" {
		t.Fatal("expected lab directory")
	}
	db := deploymentDatabase(t)
	admin := authadmin.New(db, nil, nil, nil)
	if err := admin.BindK3sProject(t.Context(), filepath.Join(dir, "binding.json")); err != nil {
		t.Fatal(err)
	}
	hash := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	options := RouterOptions{Nodes: &nodes.Service{}, ClusterSocketDir: dir, Auth: AuthOptions{Service: auth.NewService(db, hash, rand.Reader, time.Now), PublicOrigin: nodeTestOrigin}}
	options.Projects.AuthAdmin = admin
	router := NewRouter(options)
	path := "/api/projects/" + admin.K3sID() + "/backups"
	anon := nodeHTTPClient{handler: router, origin: nodeTestOrigin}
	anon.request(t, "POST", path, "{}", 403, "INVALID_CSRF")
	client := authenticatedHTTPClient(t, router)
	res := client.request(t, "POST", path, "{}", 202, "")
	var started struct{ OperationID string }
	if json.Unmarshal(res.Body.Bytes(), &started) != nil || started.OperationID == "" {
		t.Fatal("missing receipt")
	}
	deadline := time.Now().Add(6 * time.Minute)
	for time.Now().Before(deadline) {
		response := client.request(t, "GET", path, nil, 200, "")
		var history struct {
			Enabled bool
			Jobs    []clusterJob
		}
		if json.Unmarshal(response.Body.Bytes(), &history) != nil || !history.Enabled {
			t.Fatal("missing history")
		}
		for _, job := range history.Jobs {
			if job.OperationID != started.OperationID || job.Status == "RUNNING" {
				continue
			}
			if job.Status != "SUCCEEDED" || !job.Verified || job.BackupID == "" {
				t.Fatal("unverified archive")
			}
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatal("backup deadline")
}
