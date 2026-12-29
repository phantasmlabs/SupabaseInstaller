package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
)

const aliyunPath = "/api/host/aliyun"

func TestAliyunCommands(t *testing.T) {
	approval := strings.Repeat("f", 64)
	plan := `{"action":"plan","name":"shop","region":"cn-hangzhou","mode":"single","origin":"https://shop.example.org","instanceType":"ecs.u1-c1m2.large","diskGiB":100,"maxWorkers":0,"budgetCents":0}`
	for _, raw := range []string{
		strings.TrimSuffix(plan, "}") + `,"zone":"cn-hangzhou-h","existing":"i-abc"}`,
		`{"action":"connect","region":"cn-hangzhou"}`,
		`{"action":"apply","name":"shop","approval":"` + approval + `"}`,
		`{"action":"inspect","name":"shop"}`,
		`{"action":"restart","name":"shop","approval":"` + approval + `"}`,
		`{"action":"disconnect"}`,
	} {
		var c aliyunCommand
		if !readAliyunCommand(strings.NewReader(raw), &c) {
			t.Fatalf("command rejected %s", raw)
		}
		if c.Action == "plan" {
			b, err := json.Marshal(c)
			if err != nil || !strings.Contains(string(b), `"maxWorkers":0,"budgetCents":0`) {
				t.Fatal("lost explicit zero limit")
			}
		}
	}
	for _, raw := range []string{
		plan, "null", "[]", plan + plan, `{"action":"status"}`, `{"action":"delete"}`, `{"action":"disconnect","profile":"admin"}`,
		`{"action":"disconnect","action":"disconnect"}`, `{"action":"disconnect","Action":"disconnect"}`,
		`{"action":"apply","name":"shop"}`, `{"action":"restart","name":"shop","approval":"stale"}`,
		`{"action":"inspect","name":"../shop"}`, `{"action":"disconnect","name":"shop"}`,
		strings.Replace(plan, "shop.example.org", "shop@example.org", 1),
		strings.Replace(plan, "https:", "http:", 1), strings.Replace(plan, "100", "501", 1),
		strings.Replace(plan, `"budgetCents":0`, `"budgetCents":-1`, 1),
		strings.Replace(plan, `"maxWorkers":0`, `"maxWorkers":100`, 1),
		strings.Replace(plan, `"maxWorkers":0,`, "", 1),
	} {
		if readAliyunCommand(strings.NewReader(raw), new(aliyunCommand)) {
			t.Fatalf("unexpected command accepted %s", raw)
		}
	}
}

func TestAliyunRoute(t *testing.T) {
	client, db, _ := newNodeHTTPClient(t)
	client.request(t, "GET", aliyunPath, nil, 404, "")
	dir, err := os.MkdirTemp("/tmp", "sbi-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "aliyun.sock")
	hasher := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	client.handler = NewRouter(RouterOptions{AliyunSocket: sock, Auth: AuthOptions{Service: auth.NewService(db, hasher, rand.Reader, time.Now), PublicOrigin: nodeTestOrigin}})
	anon := nodeHTTPClient{handler: client.handler, origin: nodeTestOrigin}
	anon.request(t, "GET", aliyunPath, nil, 401, "UNAUTHENTICATED")
	anon.request(t, "POST", aliyunPath, nil, 403, "INVALID_CSRF")
	foreign := client
	foreign.origin = "https://other.example"
	foreign.request(t, "POST", aliyunPath, nil, 403, "INVALID_ORIGIN")
	client.request(t, "POST", aliyunPath, `{"action":"disconnect","accessKey":"x"}`, 400, "INVALID_ALIYUN_REQUEST")
	client.request(t, "POST", aliyunPath, `{"action":"disconnect"}`+strings.Repeat(" ", 4096), 400, "INVALID_ALIYUN_REQUEST")
	client.request(t, "GET", aliyunPath, nil, 503, "ALIYUN_OFFLINE")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	results := []string{
		`{"connected":true,"busy":false,"projects":[{"name":"shop","key":"secret","health":{"services":[{"name":"rest","token":"secret"}],"issues":[]}}],"password":"secret"}`,
		`{"connected":true,"busy":true,"action":"inspect","projects":[]}`,
		`{"blocked":true,"error":"secret"}`,
		`{"connected":true,"busy":false,"projects":[],"error":"secret\ntraceback"}`,
		`{}`,
		strings.Repeat(" ", (4<<20)+1) + `{"connected":true,"busy":false,"projects":[]}`,
	}
	calls := make(chan aliyunCommand, len(results))
	go func() {
		for _, res := range results {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var cmd aliyunCommand
			json.NewDecoder(conn).Decode(&cmd)
			calls <- cmd
			fmt.Fprintln(conn, res)
			conn.Close()
		}
	}()
	for i, want := range []int{200, 200, 409, 503, 503, 503} {
		method, expected := "GET", aliyunCommand{Action: "status"}
		var body any
		if i == 1 {
			method = "POST"
			expected = aliyunCommand{Action: "inspect", Name: "shop"}
			body = expected
		}
		res := client.request(t, method, aliyunPath, body, want, "")
		if <-calls != expected || strings.Contains(res.Body.String(), "secret") || !strings.Contains(res.Header().Get("Cache-Control"), "no-store") {
			t.Fatal("unexpected socket request or unsafe response")
		}
		if i == 0 && !strings.Contains(res.Body.String(), `"name":"rest"`) {
			t.Fatal("missing nested health data")
		}
	}
	session := client.request(t, "GET", "/api/session", nil, 200, "")
	if !strings.Contains(session.Body.String(), `"aliyun":true`) {
		t.Fatal("missing session capability")
	}
}
