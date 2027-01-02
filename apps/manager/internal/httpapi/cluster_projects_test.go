package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"supabase-manager/apps/manager/internal/hapreflight"
	"supabase-manager/apps/manager/internal/secrets"
	"supabase-manager/internal/contracts"
	"testing"
	"time"
)

func TestClusterProjectUpload(t *testing.T) {
	for _, tc := range []struct {
		paths []string
		valid bool
	}{
		{[]string{"index.ts"}, true}, {[]string{"hello/index.ts", "hello/util.ts"}, true},
		{[]string{"index.ts", "util.ts"}, true}, {[]string{"index.ts", "hello/util.ts"}, false},
		{[]string{"hello/index.ts", "util.ts"}, false},
		{[]string{"index.ts", "../lib.ts"}, false}, {[]string{"index.ts", "hello/index.ts"}, false}, {[]string{"lib.ts"}, false},
	} {
		var body bytes.Buffer
		m := multipart.NewWriter(&body)
		part, _ := m.CreateFormFile("archive", "hello.zip")
		z := zip.NewWriter(part)
		for _, path := range tc.paths {
			f, _ := z.Create(path)
			f.Write([]byte("export default 1"))
		}
		z.Close()
		m.Close()
		req := httptest.NewRequest("POST", "/", &body)
		req.Header.Set("Content-Type", m.FormDataContentType())
		_, err := clusterArchive(httptest.NewRecorder(), req, "hello")
		if (err == nil) != tc.valid {
			t.Errorf("%v: %v", tc.paths, err)
		}
	}
}

func TestProjectSocketIsolation(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sbi")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	id := "ha.k3s-" + strings.Repeat("a", 32)
	l, err := net.Listen("unix", filepath.Join(dir, id+".sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, reply := range []string{id, "wrong"} {
		go func() {
			c, e := l.Accept()
			if e != nil {
				return
			}
			defer c.Close()
			var cmd clusterCommand
			if json.NewDecoder(c).Decode(&cmd) != nil || cmd.Project != id || cmd.Action != "backup" {
				return
			}
			json.NewEncoder(c).Encode(clusterReply{Project: reply, OperationID: "job"})
		}()
		res, e := runClusterCommand(context.Background(), dir, clusterCommand{Project: id, Action: "backup"})
		if (e == nil) != (reply == id) || e == nil && res.OperationID != "job" {
			t.Fatalf("%s: %v", reply, e)
		}
	}
}

func TestStandardSettingsSocket(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "manager-view-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "control.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	cmd := clusterCommand{Action: "settings", Cluster: "cluster-a", Namespace: "shop", Application: "store", Project: "ha.k3s-" + strings.Repeat("b", 32)}
	for _, kind := range []string{"bound", "pinned", "busy", "foreign", "private", "writable", "pending"} {
		pin := ""
		want := `{"action":"configurationView"}`
		if kind == "pinned" {
			pin = strings.Repeat("a", 64)
			want = `{"action":"configurationView","controlRelease":"` + pin + `"}`
		}
		t.Setenv("SBI_PROJECT_CONTROL", pin)
		go func() {
			c, e := l.Accept()
			if e != nil {
				return
			}
			defer c.Close()
			var request map[string]any
			if json.NewDecoder(c).Decode(&request) != nil || len(request) != 5 || request["cluster"] != cmd.Cluster ||
				request["namespace"] != cmd.Namespace || request["project"] != cmd.Application || request["id"] != cmd.Project {
				return
			}
			raw, _ := json.Marshal(request["request"])
			if string(raw) != want {
				return
			}
			s := clusterSettings{Revision: 3, Applied: 3, Secrets: []string{}, Values: map[string]string{"workerLimitsEnabled": "false", "configurationReadOnly": "true"}}
			cluster := cmd.Cluster
			switch kind {
			case "busy":
				json.NewEncoder(c).Encode(map[string]any{"project": cmd.Project, "cluster": cluster, "busy": true})
				return
			case "foreign":
				cluster = "other"
			case "private":
				s.Secrets = []string{"private"}
			case "writable":
				s.Values["configurationReadOnly"] = "false"
			case "pending":
				s.Applied--
			}
			json.NewEncoder(c).Encode(map[string]any{"project": cmd.Project, "cluster": cluster, "settings": s})
		}()
		_, err = standardSettings(t.Context(), path, cmd)
		if (err == nil) != (kind == "bound" || kind == "pinned") || (err == errReleaseBusy) != (kind == "busy") {
			t.Fatal(kind, err)
		}
	}
	cmd.Change = &clusterChange{Key: "signup", Value: "true", Revision: 3}
	if _, err := standardSettings(t.Context(), path, cmd); err == nil {
		t.Fatal("allowed a write on the view socket")
	}
}

type projectFunctionFixture struct {
	hapreflight.ReservationStore
	rows      []contracts.HAFunctionVersion
	encrypted map[string][]byte
}

func (p *projectFunctionFixture) HAFunctionVersions(context.Context, string) ([]contracts.HAFunctionVersion, error) {
	return append([]contracts.HAFunctionVersion(nil), p.rows...), nil
}
func (p *projectFunctionFixture) StageHAFunction(_ context.Context, id, name, sha string, b []byte) (contracts.HAFunctionVersion, error) {
	v := contracts.HAFunctionVersion{ServerID: id, Name: name, SHA256: sha, CreatedAt: time.Now()}
	p.rows = append(p.rows, v)
	p.encrypted[sha] = b
	return v, nil
}
func (p *projectFunctionFixture) HAFunctionCiphertext(_ context.Context, id, name, sha string) ([]byte, error) {
	return p.encrypted[sha], nil
}
func (p *projectFunctionFixture) SelectHAFunction(_ context.Context, id, name, sha, expected string) error {
	for _, v := range p.rows {
		if v.Active && expected != v.SHA256 {
			return errors.New("unexpected revision")
		}
	}
	for i := range p.rows {
		p.rows[i].Active = p.rows[i].SHA256 == sha
	}
	return nil
}

func TestProjectFunctionRoundTrip(t *testing.T) {
	id := strings.Repeat("a", 32)
	db := &projectFunctionFixture{encrypted: map[string][]byte{}}
	cipher, _ := secrets.NewCipher(bytes.Repeat([]byte{1}, 32))
	svc := hapreflight.Reservations{Store: db, Cipher: cipher}
	call := func(action, source string) []clusterFunction {
		t.Helper()
		r, e := managedFunction(t.Context(), svc, id, clusterCommand{Action: action, Name: "ping", Files: map[string]string{"index.ts": source}})
		if e != nil {
			t.Fatal(e)
		}
		return r.Functions
	}
	call("deploy", "export default 1")
	first := call("list", "")[0].Current.SHA256
	call("deploy", "export default 2")
	if row := call("list", "")[0]; row.Previous.SHA256 != first || row.Current.SHA256 == first {
		t.Fatal("release history")
	}
	call("rollback", "")
	if call("list", "")[0].Current.SHA256 != first {
		t.Fatal("wrong rollback")
	}
	call("delete", "")
	if len(call("list", "")) != 0 {
		t.Fatal("still active")
	}
}

func TestClusterProjectGuards(t *testing.T) {
	admin, _, _ := newNodeHTTPClient(t)
	anon := nodeHTTPClient{handler: admin.handler, origin: nodeTestOrigin}
	path := "/api/projects/ha." + strings.Repeat("c", 32)
	anon.request(t, "GET", path+"/functions", nil, 401, "UNAUTHENTICATED")
	bad := admin
	bad.csrf = "expired"
	bad.request(t, "POST", path+"/backups", "{}", 403, "INVALID_CSRF")
	admin.request(t, "POST", path+"/backups", "{}", 503, "CLUSTER_UNAVAILABLE")
	admin.request(t, "POST", "/api/projects/ha.monitor-prod.shop/backups", "{}", 409, "READ_ONLY")
}

func TestProjectReadiness(t *testing.T) {
	services := map[string]bool{"auth": true}
	if projectReadiness(services) != "UNKNOWN" {
		t.Fatal("partial state")
	}
	for _, key := range []string{"database", "gateway", "rest", "functions", "realtime", "storage", "studio"} {
		services[key] = true
	}
	if projectReadiness(services) != "HEALTHY" {
		t.Fatal("complete state")
	}
	services["studio"] = false
	if projectReadiness(services) != "DEGRADED" {
		t.Fatal("optional service")
	}
	services["gateway"] = false
	if projectReadiness(services) != "UNHEALTHY" {
		t.Fatal("gateway down")
	}
}
