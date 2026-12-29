package haapps

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestFunctionReleaseSelection(t *testing.T) {
	r := Runner{Root: t.TempDir()}
	q := request(t)
	server := q.DCS.Workspace.ServerID
	src := []byte("Deno.serve(()=>new Response('private-code'))")
	for _, name := range []string{"main", "health", "../outside", "BAD", "a/b", "'};echo"} {
		if _, err := r.StageFunction(server, name, src); err == nil {
			t.Fatal("bad name", name)
		}
	}
	if _, err := r.StageFunction("../bad", "echo", src); err == nil {
		t.Fatal("bad server")
	}
	for _, v := range [][]byte{nil, []byte(" "), {0}, {255}} {
		if _, err := r.StageFunction(server, "echo", v); err == nil {
			t.Fatal("bad source")
		}
	}
	f, err := r.StageFunction(server, "echo", src)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := r.StageFunction(server, "echo", src); err != nil || again != f {
		t.Fatal("stage retry", err)
	}
	f2, err := r.StageFunction(server, "abc", src)
	if err != nil {
		t.Fatal(err)
	}
	health := r.member(q, "functions", 1)
	rest := r.member(q, "rest", 1)
	r.Functions = []FunctionRelease{f, f2}
	selected, err := r.prepareFunctions(server, false)
	if err != nil {
		t.Fatal(err)
	}
	if selected.Functions[0] != f2 || r.Functions[0] != f {
		t.Fatal("order")
	}
	m := selected.member(q, "functions", 1)
	env, args := m.create(q)
	line := strings.Join(args, " ")
	if len(env) != 0 || strings.Contains(line, "private-code") || !strings.Contains(line, `["abc","echo"]`) || !strings.Contains(line, "dst=/home/deno/functions/echo/index.ts,readonly") || health.label == m.label || rest.label != selected.member(q, "rest", 1).label {
		t.Fatal("incorrect mounts or identity")
	}
	if _, err := r.prepareFunctions(strings.Repeat("a", 32), false); err == nil {
		t.Fatal("cross server")
	}
	r.Functions = []FunctionRelease{f, f}
	if _, err := r.prepareFunctions(server, true); err == nil {
		t.Fatal("duplicate")
	}
	r.Functions = []FunctionRelease{f}
	path := filepath.Join(r.Root, ".ha-functions-"+server, f.filename())
	if err := os.WriteFile(path, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.prepareFunctions(server, false); err == nil {
		t.Fatal("tampered source")
	}
	if _, err := r.StageFunction(server, "echo", src); err == nil {
		t.Fatal("overwrote tampered source")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f2.filename(), path); err != nil {
		t.Fatal(err)
	}
	if _, err := r.prepareFunctions(server, false); err == nil {
		t.Fatal("symlink")
	}
	if _, err := r.prepareFunctions(server, true); err != nil {
		t.Fatal("blocked cleanup")
	}
}

func TestAppReleaseWire(t *testing.T) {
	q := request(t)
	now := time.Now()
	release := func(name string, src []byte) contracts.HAFunctionRelease {
		return contracts.HAFunctionRelease{Name: name, SHA256: fmt.Sprintf("%x", sha256.Sum256(src)), Source: src}
	}
	src := bytes.Repeat([]byte("x"), contracts.MaxHAFunctionSourceBytes)
	for i := 0; i < contracts.MaxHAFunctionReleases; i++ {
		q.Releases = append(q.Releases, release(fmt.Sprintf("worker-%d", i), src))
	}
	raw, err := json.Marshal(q)
	if err != nil || len(raw) > 192<<10 {
		t.Fatal("maximum payload exceeds app endpoint")
	}
	if _, ok := contracts.DecodeHAAppRequest(raw, now); !ok {
		t.Fatal("valid selection rejected")
	}
	if strings.Contains(fmt.Sprintf("%#v %v %v", q, q.Releases[0], q.Releases[0].LogValue()), "xxx") {
		t.Fatal("logged source")
	}
	for _, bad := range [][]contracts.HAFunctionRelease{
		append(slices.Clone(q.Releases), release("worker-8", src)),
		{q.Releases[0], q.Releases[0]},
		{q.Releases[1], q.Releases[0]},
		{release("health", src)}, {release("main", src)}, {release("../other", src)},
		{release("worker", nil)}, {release("worker", []byte{0xff})}, {release("worker", []byte{1, 0})},
		{release("worker", []byte("   "))}, {release("worker", append(src, 'x'))},
		{{Name: "worker", SHA256: q.Releases[0].SHA256, Source: []byte("other")}},
	} {
		wrong := q
		wrong.Releases = bad
		if wrong.ValidAt(now) {
			t.Fatal("accepted invalid function release")
		}
	}
	q.JWTSecret, q.Password = "", ""
	for _, action := range []string{"probe", "check", "stop"} {
		q.Action = action
		if action == "stop" {
			q.DCS.Action = "stop"
		}
		if q.ValidAt(now) {
			t.Fatal("accepted source with", action)
		}
		metadata := q
		metadata.Releases = slices.Clone(q.Releases)
		for i := range metadata.Releases {
			metadata.Releases[i].Source = nil
		}
		if !metadata.ValidAt(now) {
			t.Fatal("metadata rejected", action)
		}
		metadata.Releases[0].SHA256 = strings.Repeat("A", 64)
		if metadata.ValidAt(now) {
			t.Fatal("accepted noncanonical digest", action)
		}
	}
}

func TestJWTDispatcherIdentityAndSecretBoundary(t *testing.T) {
	q := request(t)
	q.RequireJWT = true
	if q.ValidAt(time.Now()) {
		t.Fatal("JWT requested without any function")
	}
	src := []byte("Deno.serve(()=>new Response('ok'))")
	q.Releases = []contracts.HAFunctionRelease{{Name: "echo", SHA256: fmt.Sprintf("%x", sha256.Sum256(src)), Source: src}}
	if !q.ValidAt(time.Now()) {
		t.Fatal("valid JWT release rejected")
	}
	r, err := (Runner{Root: t.TempDir()}).provisionFunctions(q)
	if err != nil {
		t.Fatal(err)
	}
	secure := r.member(q, "functions", 1)
	env, args := secure.create(q)
	line := strings.Join(args, " ")
	if !slices.Equal(env, []string{"HA_EDGE_JWT_SECRET=" + q.JWTSecret}) || !strings.Contains(line, "envVars:[]") || !strings.Contains(line, "crypto.subtle.verify") || strings.Contains(line, q.JWTSecret) || strings.Contains(line, q.Password) {
		t.Fatal("unexpected dispatcher environment")
	}
	q.RequireJWT = false
	legacy := r.member(q, "functions", 1)
	if env, _ := legacy.create(q); len(env) > 0 || secure.label == legacy.label || slices.Equal(secure.args, legacy.args) || strings.Contains(legacy.args[1], "HA_EDGE_JWT_SECRET") {
		t.Fatal("legacy cleanup identity changed or shared with authenticated runtime")
	}
}

func TestModuleMountIntegrity(t *testing.T) {
	q := request(t)
	r := Runner{Root: t.TempDir()}
	id := q.DCS.Workspace.ServerID
	src, err := contracts.PackHAFunction(map[string]string{"index.ts": "import './helper.ts'", "helper.ts": "export const value=1"})
	if err != nil {
		t.Fatal(err)
	}
	f, err := r.StageFunction(id, "demo", src)
	if err != nil {
		t.Fatal(err)
	}
	q.Releases = []contracts.HAFunctionRelease{{Name: f.Name, SHA256: f.SHA256, Source: src}}
	ready, err := r.provisionFunctions(q)
	if err != nil {
		t.Fatal(err)
	}
	mounts := ready.member(q, "functions", 1).mounts
	if len(mounts) != 2 || mounts[0].Target != "/home/deno/functions/demo/helper.ts" || !mounts[0].ReadOnly || !mounts[1].ReadOnly {
		t.Fatal(mounts)
	}
	if err := os.WriteFile(mounts[0].Source, []byte("wrong"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = r.provisionFunctions(q); err == nil {
		t.Fatal("overwrote damaged module")
	}
	q.Action = "check"
	q.Releases[0].Source = nil
	if _, err = r.provisionFunctions(q); err == nil {
		t.Fatal("trusted damaged module")
	}
	q.Action = "stop"
	if _, err = r.provisionFunctions(q); err != nil {
		t.Fatal(err)
	}
}
