package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"supabase-manager/apps/manager/internal/auth"
	"testing"
	"time"
)

func TestSSHDeploymentRequests(t *testing.T) {
	key := "-----BEGIN OPENSSH PRIVATE KEY-----" + strings.Repeat("s", 80)
	fp := "SHA256:" + strings.Repeat("b", 43)
	valid := []sshRequest{
		{Action: "fingerprint", Host: "10.0.1.3", Port: 22},
		{Action: "plan", Host: "10.0.1.3", Port: 22, Name: "shop", User: "ubuntu", PrivateKey: key, Origin: "https://shop.example.com", Fingerprint: fp},
		{Action: "apply", Name: "shop", PrivateKey: key, Approval: strings.Repeat("a", 64), S3: map[string]string{"endpoint": "https://example.org", "region": "us-east-1", "bucket": "test", "accessKeyId": "id", "secretAccessKey": "key"}},
		{Action: "inspect", Name: "shop", PrivateKey: key},
	}
	for _, req := range valid {
		raw, _ := json.Marshal(req)
		var got sshRequest
		if !readSSHRequest(strings.NewReader(string(raw)), &got) || got.Action != req.Action {
			t.Fatal(req.Action)
		}
		for _, invalid := range []string{string(raw) + "{}", `{"action":"plan",` + string(raw)[1:], `{"path":"bad",` + string(raw)[1:]} {
			if readSSHRequest(strings.NewReader(invalid), new(sshRequest)) {
				t.Fatal("extra field accepted")
			}
		}
	}
	for _, row := range []string{`{"action":"status"}`, `{"action":"fingerprint","host":"127.0.0.1","port":22}`, `{"action":"fingerprint","host":"169.254.169.254","port":22}`, `{"action":"apply","name":"ab"}`, `{"action":"fingerprint","host":"10.0.0.1","port":22,"name":null}`} {
		if readSSHRequest(strings.NewReader(row), new(sshRequest)) {
			t.Fatal("unsafe request")
		}
	}
}
func TestSSHDeploymentBridge(t *testing.T) {
	const path = "/api/host/ssh-deploy"
	client, db, _ := newNodeHTTPClient(t)
	client.request(t, "GET", path, nil, 404, "")
	dir, err := os.MkdirTemp("/tmp", "ssh-test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "deploy.sock")
	h := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	client.handler = NewRouter(RouterOptions{SSHDeploySocket: sock, Auth: AuthOptions{Service: auth.NewService(db, h, rand.Reader, time.Now), PublicOrigin: nodeTestOrigin}})
	anon := nodeHTTPClient{handler: client.handler, origin: nodeTestOrigin}
	anon.request(t, "GET", path, nil, 401, "UNAUTHENTICATED")
	anon.request(t, "POST", path, nil, 403, "INVALID_CSRF")
	client.request(t, "GET", path, nil, 503, "SSH_DEPLOY_OFFLINE")
	client.request(t, "POST", path, `{"action":"delete"}`, 400, "INVALID_SSH_REQUEST")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for _, reply := range []string{`{"busy":false,"ready":true,"projects":[],"privateKey":"invisible"}`, `{"error":"Invalid deployment request"}`} {
			c, e := l.Accept()
			if e != nil {
				return
			}
			var cmd sshRequest
			if json.NewDecoder(c).Decode(&cmd) == nil {
				fmt.Fprintln(c, reply)
			}
			c.Close()
		}
	}()
	response := client.request(t, "GET", path, nil, 200, "")
	if strings.Contains(response.Body.String(), "invisible") {
		t.Fatal("leaked credential")
	}
	client.request(t, "POST", path, `{"action":"fingerprint","host":"10.0.0.1","port":22}`, 409, "SSH_DEPLOY_BLOCKED")
}

func TestProjectJoinBound(t *testing.T) {
	id := "ha.k3s-" + strings.Repeat("a", 32)
	path := "/api/projects/" + id + "/servers"
	client, db, _ := newNodeHTTPClient(t)
	dir, err := os.MkdirTemp("/tmp", "join-test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "control.sock")
	h := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	client.handler = NewRouter(RouterOptions{ClusterAudit: db, ProjectServersSocket: sock, Auth: AuthOptions{Service: auth.NewService(db, h, rand.Reader, time.Now), PublicOrigin: nodeTestOrigin, k3sSocial: map[string]string{"cluster": "cluster", "name": "shop", "namespace": "sbi-shop", "id": id}}})
	client.request(t, "GET", path, nil, 503, "JOIN_OFFLINE")
	client.request(t, "GET", "/api/projects/other/servers", nil, 404, "")
	for _, bad := range []string{`{"action":"plan","provider":"aliyun"}`, `{"action":"scalingStatus","enabled":true}`, `{"action":"plan","provider":"ssh","provider":"aliyun"}`, `{"action":"fingerprint","host":"100.100.100.200","port":22}`, `{"action":"apply"}`} {
		client.request(t, "POST", path, bad, 400, "INVALID_JOIN")
	}
	l, e := net.Listen("unix", sock)
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	go func() {
		c, e := l.Accept()
		if e != nil {
			return
		}
		defer c.Close()
		var req map[string]any
		if json.NewDecoder(c).Decode(&req) == nil && req["id"] == id && req["project"] == "shop" {
			fmt.Fprintln(c, `{"cluster":"cluster","nodes":[],"privateKey":"hidden","phase":"idle","ssh":true}`)
		}
	}()
	res := client.request(t, "POST", path, `{"action":"scalingStatus"}`, 200, "")
	if strings.Contains(res.Body.String(), "hidden") {
		t.Fatal("private response")
	}
	go func() {
		for _, reply := range []string{
			`{"cluster":"cluster","nodes":[],"starter":{"entry":{"phase":"ready","address":"internal.svc","secret":"hidden"}}}`,
			`{"cluster":"cluster","nodes":[],"starter":{"entry":{"phase":"blocked","message":"Check witness"}}}`,
		} {
			c, err := l.Accept()
			if err != nil {
				return
			}
			var msg struct {
				ID      string      `json:"id"`
				Request joinRequest `json:"request"`
			}
			if json.NewDecoder(c).Decode(&msg) == nil && msg.ID == id && msg.Request.Action == "entryDeploy" && msg.Request.UID == "witness-1" {
				fmt.Fprintln(c, reply)
			}
			c.Close()
		}
	}()
	body := `{"action":"entryDeploy","uid":"witness-1"}`
	res = client.request(t, "POST", path, body, 200, "")
	if !strings.Contains(res.Body.String(), "internal.svc") || strings.Contains(res.Body.String(), "hidden") {
		t.Fatal(res.Body.String())
	}
	client.request(t, "POST", path, body, 409, "ENTRY_BLOCKED")
	// A genuine guard mismatch always wins over the capacity explanation.
	pin := strings.Repeat("a", 64)
	t.Setenv("SBI_PROJECT_CONTROL", pin)
	for _, tc := range []struct {
		operation, release, reason string
		status                     int
		code                       string
	}{
		{"realtimeRepair", pin, "cpu", 409, "IDLE_CDC_BLOCKED"},
		{"realtimeRepair", pin, "memory", 409, "IDLE_CDC_BLOCKED"},
		{"realtimeRepair", pin, "sample", 409, "IDLE_CDC_BLOCKED"},
		{"realtimeRepair", strings.Repeat("b", 64), "cpu", 409, "CONTROL_MISMATCH"},
		{"realtimeRepair", pin, "untrusted detail", 503, "JOIN_OFFLINE"},
		{"realtimePair", pin, "cpu", 409, "REALTIME_PAIR_BLOCKED"},
		{"realtimePair", pin, "memory", 409, "REALTIME_PAIR_BLOCKED"},
		{"realtimePair", pin, "sample", 409, "REALTIME_PAIR_BLOCKED"},
		{"realtimePair", strings.Repeat("b", 64), "cpu", 409, "CONTROL_MISMATCH"},
		{"realtimePair", pin, "untrusted detail", 503, "JOIN_OFFLINE"},
	} {
		go func() {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			var msg struct {
				Request joinRequest `json:"request"`
			}
			if json.NewDecoder(c).Decode(&msg) != nil || msg.Request.ControlRelease != pin || msg.Request.Operation != tc.operation {
				return
			}
			result := &lifecycleResult{Operation: tc.operation}
			if tc.operation == "realtimePair" {
				result.PairBlocked = tc.reason
			} else {
				result.IdleCDCBlocked = tc.reason
			}
			json.NewEncoder(c).Encode(joinState{Cluster: "cluster", Control: &ProjectControl{Protocol: 1, Release: tc.release, Features: []string{"lifecycle", "releases", "realtime", "envoy"}},
				Lifecycle: result})
		}()
		reply := client.request(t, "POST", path, fmt.Sprintf(`{"action":"lifecyclePlan","operation":%q}`, tc.operation), tc.status, tc.code)
		if strings.Contains(reply.Body.String(), "untrusted detail") || strings.Contains(reply.Body.String(), "approval") {
			t.Fatal("refusal disclosed details")
		}
	}
}

func TestScalingLimits(t *testing.T) {
	raw := `{"action":"scalingPlan","enabled":false,"minReplicas":1,"maxReplicas":3,"cpuPercent":70,"maxWorkers":0,"budgetCents":0}`
	var c joinRequest
	if !readJoinRequest(strings.NewReader(raw), &c) {
		t.Fatal("policy rejected")
	}
	data, _ := json.Marshal(c)
	if string(data) != raw && !strings.Contains(string(data), `"enabled":false`) {
		t.Fatal("disabled flag missing")
	}
	for _, bad := range []string{strings.Replace(raw, "false", "null", 1), strings.Replace(raw, ":0", ":1", 1), strings.Replace(raw, ":3", ":9", 1), strings.Replace(raw, ":70", ":2", 1)} {
		if readJoinRequest(strings.NewReader(bad), new(joinRequest)) {
			t.Fatal("unsafe policy")
		}
	}
}

func TestForgetReleasedRequiresIdentity(t *testing.T) {
	raw := `{"action":"forgetReleased","node":"worker","uid":"pinned","host":"172.25.162.241"}`
	for i, s := range []string{raw, strings.Replace(raw, "pinned", "", 1), strings.Replace(raw, "worker", "../other", 1), strings.Replace(raw, "172.25.162.241", "8.8.8.8", 1)} {
		if readJoinRequest(strings.NewReader(s), new(joinRequest)) != (i == 0) {
			t.Fatal("incorrect worker pin validation")
		}
	}
}

func TestDrainCommands(t *testing.T) {
	fingerprint := "SHA256:" + strings.Repeat("a", 43)
	req := joinRequest{Action: "drainFingerprint", Node: "worker.example", UID: "stable", Host: "10.1.2.3", Port: 22}
	check := func(cmd joinRequest, want bool) {
		raw, _ := json.Marshal(cmd)
		if readJoinRequest(strings.NewReader(string(raw)), new(joinRequest)) != want {
			t.Fatal("invalid worker command validation")
		}
	}
	check(req, true)
	req.Action = "drain"
	check(req, false)
	req.User = "root"
	req.Fingerprint = fingerprint
	req.PrivateKey = "-----BEGIN PRIVATE KEY-----" + strings.Repeat("x", 90)
	check(req, true)
	for _, field := range []*string{&req.User, &req.Node, &req.UID, &req.Host, &req.Fingerprint, &req.PrivateKey} {
		old := *field
		*field = ""
		check(req, false)
		*field = old
	}
	req.Provider = "aliyun"
	check(req, false)
}

func TestStarterRoleIsBoundAtPreview(t *testing.T) {
	base := `{"action":"plan","provider":"ssh","host":"10.0.0.2","port":22,"user":"root","fingerprint":"SHA256:` + strings.Repeat("a", 43) + `","privateKey":"-----BEGIN PRIVATE KEY-----` + strings.Repeat("a", 64) + `"`
	for _, role := range []string{"worker", "mixed", "standby", "witness", "primary", "", "admin"} {
		var c joinRequest
		ok := readJoinRequest(strings.NewReader(base+`,"role":"`+role+`"}`), &c)
		if ok != (role == "worker" || role == "mixed" || role == "standby" || role == "witness") {
			t.Fatal(role)
		}
	}
	for _, body := range []string{base + `,"role":null}`, base + `,"role":"mixed","role":"worker"}`, `{"action":"apply","role":"mixed","approval":"` + strings.Repeat("a", 64) + `","privateKey":"-----BEGIN PRIVATE KEY-----` + strings.Repeat("a", 64) + `"}`} {
		if readJoinRequest(strings.NewReader(body), new(joinRequest)) {
			t.Fatal("unbound role")
		}
	}
}

func TestProjectServerRoleDiscovery(t *testing.T) {
	for _, raw := range []string{
		`{"phase":"single","available":true,"witnessFirst":true}`,
		`{"phase":"awaiting-witness","available":true,"standby":"b","synchronous":true}`,
	} {
		var state joinState
		if err := json.Unmarshal([]byte(`{"starter":`+raw+`}`), &state); err != nil {
			t.Fatal(err)
		}
		status := state.Starter
		if status == nil || !status.Available || status.Automatic ||
			(status.Phase == "single") != status.WitnessFirst ||
			(status.Phase == "awaiting-witness") != (status.Standby == "b" && status.Synchronous) {
			t.Fatalf("invalid starter role state: %+v", status)
		}
	}
}

func TestEntryDeploymentRequest(t *testing.T) {
	for _, bad := range []string{
		`{"action":"entryDeploy"}`,
		`{"action":"entryDeploy","uid":" "}`,
		`{"action":"entryDeploy","uid":"abc","uid":"def"}`,
		`{"action":"entryDeploy","uid":"abc","host":"10.0.0.1"}`,
		`{"action":"entryDeploy","uid":"abc","provider":"aliyun"}`,
		`{"action":"entryDeploy","uid":"abc","privateKey":"unused"}`,
	} {
		if readJoinRequest(strings.NewReader(bad), &joinRequest{}) {
			t.Fatal(bad)
		}
	}
	var req joinRequest
	if !readJoinRequest(strings.NewReader(`{"action":"entryDeploy","uid":"witness-1"}`), &req) || req.UID != "witness-1" {
		t.Fatal(req)
	}
	var state joinState
	if err := json.Unmarshal([]byte(`{"starter":{"phase":"protected","entry":{"phase":"ready","address":"gateway.local","privateKey":"hidden"}}}`), &state); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(state)
	if state.Starter.Entry.Address != "gateway.local" || strings.Contains(string(data), "hidden") {
		t.Fatal(string(data))
	}
}

func TestIndependentClusterHealth(t *testing.T) {
	var s joinState
	if err := json.Unmarshal([]byte(`{"nodes":[{"name":"a"},{"name":"b"}],"health":{"at":1,"quorum":"ready","voters":2,"controller":"recorded","holder":"b","term":7,"writer":"a","sync":1,"expected":1,"gateway":"ready","external":"failed"}}`), &s); err != nil || !s.validHealth() {
		t.Fatal("independent status rejected")
	}
	s.Health.Holder = "foreign"
	if s.validHealth() {
		t.Fatal("foreign controller")
	}
	s.Health.Holder = "b"
	s.Health.Writer = "other"
	if s.validHealth() {
		t.Fatal("foreign writer")
	}
	if readJoinRequest(strings.NewReader(`{"action":"status","health":{"quorum":"ready"}}`), &joinRequest{}) {
		t.Fatal("client supplied health")
	}
}
