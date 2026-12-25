package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"supabase-manager/apps/manager/internal/auth"
	"supabase-manager/apps/manager/internal/authadmin"
	"supabase-manager/apps/manager/internal/nodes"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/apps/manager/internal/store"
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

// The Docker lab keeps the live Manager catalog open through both operations.
func TestDisposableManagerJoint(t *testing.T) {
	dir := os.Getenv("SBI_DISPOSABLE_JOINT")
	if dir == "" {
		t.Skip("requires the joint recovery lab")
	}
	if filepath.Dir(dir) != "/private/tmp" && filepath.Dir(dir) != "/tmp" {
		t.Fatal("unexpected lab path")
	}
	db, err := store.Open(filepath.Join(dir, "manager.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	admin := authadmin.New(db, nil, nil, nil)
	if err = admin.BindK3sProject(t.Context(), filepath.Join(dir, "binding")); err != nil {
		t.Fatal(err)
	}
	hash := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	master, err := os.ReadFile(filepath.Join(dir, "master"))
	if err != nil {
		t.Fatal(err)
	}
	box, err := secrets.NewCipher(master)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	svc := auth.NewService(db, hash, rand.Reader, func() time.Time { return now }).WithCipher(box)
	opts := RouterOptions{Nodes: &nodes.Service{}, ClusterSocketDir: dir, ClusterAudit: db, ProjectServersSocket: filepath.Join(dir, "guard.sock"), Auth: AuthOptions{Service: svc, PublicOrigin: nodeTestOrigin}}
	opts.Projects.AuthAdmin = admin
	router := NewRouter(opts)
	path := "/api/projects/" + admin.K3sID() + "/backups"
	anon := nodeHTTPClient{handler: router, origin: nodeTestOrigin}
	anon.request(t, "POST", path, `{"scope":"joint"}`, 403, "INVALID_CSRF")
	client := authenticatedHTTPClient(t, router)
	const password = "correct horse battery staple"
	var setup struct{ Value string }
	enrolled := client.request(t, "POST", "/api/access", auth.AccessRequest{Action: "enroll", Password: password}, 200, "")
	if json.Unmarshal(enrolled.Body.Bytes(), &setup) != nil || setup.Value == "" {
		t.Fatal("missing setup")
	}
	fresh := func() string {
		now = now.Add(30 * time.Second)
		code, e := totp.GenerateCode(setup.Value, now)
		if e != nil {
			t.Fatal(e)
		}
		return code
	}
	client.request(t, "POST", "/api/access", auth.AccessRequest{Action: "confirm", Password: password, Code: fresh()}, 200, "")
	login := anon.request(t, "POST", "/api/session", map[string]string{"username": "admin", "password": password, "code": fresh()}, 201, "")
	var session struct{ CSRFToken string }
	if json.Unmarshal(login.Body.Bytes(), &session) != nil || session.CSRFToken == "" || len(login.Result().Cookies()) != 1 {
		t.Fatal("missing verified session")
	}
	client.cookie, client.csrf = login.Result().Cookies()[0], session.CSRFToken
	client.request(t, "POST", "/api/access", auth.AccessRequest{Action: "create", Username: "observer", Role: "auditor", NewPassword: "temporary lab password", Password: password, Code: fresh()}, 200, "")
	client.request(t, "POST", "/api/alert-settings", map[string]any{"action": "save", "policy": alertPolicy{Latency: 400}, "password": password, "code": fresh()}, 200, "")
	for _, bad := range []string{`{"scope":"joint","scope":"joint"}`, `{"scope":"joint","key":"/tmp/key"}`, `{"scope":"jointRestore","point":"../x"}`, `{"scope":"jointRestore","point":"set-aaaaaaaaaaaaaaaa"}`} {
		client.request(t, "POST", path, bad, 400, "INVALID_BACKUP")
	}
	run := func(scope, body string) clusterJob {
		res := client.request(t, "POST", path, body, 202, "")
		var started struct{ OperationID string }
		if json.Unmarshal(res.Body.Bytes(), &started) != nil || len(started.OperationID) != 32 {
			t.Fatal("missing job")
		}
		deadline := time.Now().Add(7 * time.Minute)
		for time.Now().Before(deadline) {
			var history clusterReply
			reply := client.request(t, "GET", path, nil, 200, "")
			if json.Unmarshal(reply.Body.Bytes(), &history) != nil || !history.JointEnabled || !history.JointRestoreEnabled {
				t.Fatal("missing joint capability")
			}
			for _, j := range history.Jobs {
				if j.OperationID != started.OperationID || j.Status == "RUNNING" {
					continue
				}
				if j.Scope != scope || j.Status != "SUCCEEDED" || !j.Verified || j.Objects == nil || *j.Objects != 2 || j.Target == "" {
					t.Fatal("unverified " + scope)
				}
				return j
			}
			time.Sleep(time.Second)
		}
		t.Fatal("joint deadline")
		return clusterJob{}
	}
	point := run("joint", `{"scope":"joint"}`)
	if point.Point != point.OperationID {
		t.Fatal("wrong point")
	}
	for i := 0; i < 180; i++ {
		if _, err := os.Stat(filepath.Join(dir, "updated")); err == nil {
			result := run("jointRestore", `{"scope":"jointRestore","point":"`+point.Point+`"}`)
			if result.Target != point.Target || result.Point != point.Point {
				t.Fatal("wrong recovery target")
			}
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatal("fixture did not advance")
}
