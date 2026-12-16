package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"supabase-manager/apps/provisioner/internal/health"
	"supabase-manager/internal/nodeidentity"
)

func stateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NODE_STATE_DIR", dir)
	t.Setenv("NODE_PROJECT_ROOT", t.TempDir())
	t.Setenv("NODE_ID", "test")
	t.Setenv("NODE_ADDRESS", "10.20.0.1:9443")
	return dir
}

func TestRuntimeRequiresOptInAndCheckDoesNotOpenProjectTree(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, ".node-test")
	t.Setenv("NODE_NGINX_TOKEN_FILE", "")
	t.Setenv("SUPABASE_RUNTIME_PROFILE", "compact")
	t.Setenv("PROVISIONER_IMAGE_REF", "supabase-provisioner:test")
	t.Setenv("NODE_ACTION", "serve")
	t.Setenv("NODE_RUNTIME", "")
	if handler, tls, closeRoot, err := runtimeHandler("test", dir, nil); err != nil || handler != nil || tls || closeRoot != nil {
		t.Fatalf("unexpected default runtime: %v", err)
	}
	t.Setenv("NODE_RUNTIME", "on")
	if _, _, _, err := runtimeHandler("test", dir, nil); err == nil {
		t.Fatal("accepted unknown mode")
	}
	t.Setenv("NODE_RUNTIME", "enabled")
	t.Setenv("NODE_ACTION", "check")
	token := filepath.Join(dir, "token")
	t.Setenv("NODE_NGINX_TOKEN_FILE", token)
	if err := os.WriteFile(token, []byte("NGINX_PROXY_TOKEN="+strings.Repeat("x", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := runtimeHandler("test", dir, nil); err == nil {
		t.Fatal("accepted environment file")
	}
	if err := os.WriteFile(token, []byte(strings.Repeat("x", 43)+"=\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(token, 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := runtimeHandler("test", dir, nil); err == nil {
		t.Fatal("accepted world-readable Nginx token")
	}
	if err := os.Chmod(token, 0600); err != nil {
		t.Fatal(err)
	}
	if handler, _, closeRoot, err := runtimeHandler("test", dir, nil); err != nil || handler != nil || closeRoot != nil {
		t.Fatalf("check created runtime: %v", err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("check mutated project tree: %v", err)
	}
	t.Setenv("NODE_ACTION", "serve")
	handler, managed, cleanup, err := runtimeHandler("test", dir, nil)
	if err != nil || !managed || handler == nil || cleanup == nil {
		t.Fatalf("runtime unavailable: %v", err)
	}
	defer cleanup()
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		t.Fatalf("missing isolated root: %v", err)
	}
}
func prepared(t *testing.T, dir string) string {
	t.Helper()
	t.Setenv("NODE_ACTION", "prepare")
	out := new(bytes.Buffer)
	if err := Setup(t.Context(), strings.NewReader(""), out); err != nil {
		t.Fatal(err)
	}
	var printed map[string]string
	if err := json.Unmarshal(out.Bytes(), &printed); err != nil || len(printed) != 3 || printed["id"] != "test" || printed["address"] != "10.20.0.1:9443" {
		t.Fatal("unexpected public fields")
	}
	st, err := load(dir, pending)
	if err != nil || printed["fingerprint"] != nodeidentity.Fingerprint(st.Pair.Certificate) {
		t.Fatal("incorrect pending key")
	}
	return printed["fingerprint"]
}
func writeCA(t *testing.T, server *httptest.Server) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trusted.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSetupAndRotationAreAtomicAndNeverPersistToken(t *testing.T) {
	dir := stateDir(t)
	ctx := t.Context()
	first := prepared(t, dir)
	if next := prepared(t, dir); first != next {
		t.Fatal("prepare replaced an unused key")
	}
	if _, _, err := Server(); err == nil {
		t.Fatal("served before registration")
	}
	manager, err := nodeidentity.NewManager("test", 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	token, err := nodeidentity.NewToken("test", 1)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e nodeidentity.Enrollment
		if r.Method != "POST" || r.URL.Path != nodeidentity.EnrollmentPath || json.NewDecoder(r.Body).Decode(&e) != nil || e.Token != token || e.Verify("10.20.0.1:9443", first, time.Now()) != nil {
			t.Error("invalid enrollment request")
			w.WriteHeader(400)
			return
		}
		json.NewEncoder(w).Encode(nodeidentity.Grant{NodeID: e.NodeID, Generation: e.Generation, ManagerCertificate: manager.Certificate})
	}))
	defer server.Close()
	t.Setenv("NODE_ACTION", "join")
	t.Setenv("NODE_MANAGER_URL", server.URL)
	t.Setenv("NODE_CA_FILE", writeCA(t, server))
	out := new(bytes.Buffer)
	if err := Setup(ctx, strings.NewReader(token+"\n"), out); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatal("unexpected join output")
	}
	if _, err := load(dir, pending); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("pending state left over")
	}
	filename := filepath.Join(dir, active)
	saved, err := os.ReadFile(filename)
	if err != nil || bytes.Contains(saved, []byte(token)) {
		t.Fatal("active state missing or contains invitation")
	}
	info, err := os.Stat(filename)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("state must be owner-only")
	}
	srv, cleanup, err := Server()
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil || srv.TLSConfig == nil || srv.Addr != "10.20.0.1:9443" {
		t.Fatalf("server: %v", err)
	}
	if _, err := prepare(dir, "other", "10.20.0.1:9443"); err == nil {
		t.Fatal("allowed identity replacement")
	}
	second := prepared(t, dir)
	if second == first {
		t.Fatal("rotation reused secret")
	}
	if err := join(ctx, dir, server.URL, "", strings.NewReader(token)); err == nil {
		t.Fatal("old generation reused")
	}
	next, _ := nodeidentity.NewToken("test", 2)
	if err := join(ctx, dir, "http://example.com", "", strings.NewReader(next)); err == nil {
		t.Fatal("allowed plaintext")
	}
	unchanged, err := os.ReadFile(filename)
	if err != nil || !bytes.Equal(saved, unchanged) {
		t.Fatal("failed rotation overwrote active credential")
	}
	if prepared(t, dir) != second {
		t.Fatal("lost staged identity on failure")
	}
}

func TestJoinRequiresTrustedManagerAndRejectsRedirects(t *testing.T) {
	dir := stateDir(t)
	prepared(t, dir)
	token, _ := nodeidentity.NewToken("test", 1)
	var hit atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Add(1)
		http.Redirect(w, r, "/other", 307)
	}))
	defer server.Close()
	ca := writeCA(t, server)
	for _, origin := range []string{"http://localhost", "https://user@example.com", server.URL + "/arbitrary", server.URL + "?x=y", server.URL + "#fragment"} {
		if err := join(t.Context(), dir, origin, ca, strings.NewReader(token)); err == nil {
			t.Fatal("invalid Manager origin accepted")
		}
	}
	if err := join(t.Context(), dir, server.URL, "", strings.NewReader(token)); err == nil || hit.Load() != 0 {
		t.Fatal("untrusted Manager received invitation")
	}
	if err := join(t.Context(), dir, server.URL, ca, strings.NewReader(token)); err == nil || hit.Load() != 1 {
		t.Fatal("redirect followed")
	}
	if _, err := os.Stat(filepath.Join(dir, active)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published credentials on failure")
	}
}

func TestStateProtection(t *testing.T) {
	dir := stateDir(t)
	if err := withLock(dir, func() error {
		if withLock(dir, func() error { return nil }) == nil {
			t.Fatal("concurrent setup allowed")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NODE_ACTION", "prepare")
	if err := Setup(t.Context(), strings.NewReader(""), io.Discard); err == nil {
		t.Fatal("world-readable directory")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, pending)); err != nil {
		t.Fatal(err)
	}
	if err := Setup(t.Context(), strings.NewReader(""), io.Discard); err == nil {
		t.Fatal("symlink followed")
	}
}

func TestPortProbeNativeDockerAndFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	published := port + 1
	if published > 65535 {
		published = port - 1
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || !strings.HasSuffix(r.URL.Path, "/containers/json") {
			t.Error("unexpected Docker API request")
		}
		fmt.Fprintf(w, `[{"Ports":[{"PublicPort":%d,"Type":"tcp"}]}]`, published)
	}))
	defer server.Close()
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	source := health.NewDockerSourceWithClient(&http.Client{Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true}})
	h := localHost{source}
	for _, p := range []int{port, published} {
		if ok, err := h.HostPortAvailable(t.Context(), p); ok || err != nil {
			t.Fatalf("busy port %d: %v %v", p, ok, err)
		}
	}
	server.Close()
	if ok, err := h.HostPortAvailable(t.Context(), port); ok || err == nil {
		t.Fatal("missing Docker treated as available")
	}
}

func TestNodeBackupRepositoryCheckedBeforeStartup(t *testing.T) {
	root := t.TempDir()
	t.Setenv("NODE_RUNTIME", "enabled")
	t.Setenv("NODE_ACTION", "check")
	t.Setenv("NODE_NGINX_TOKEN_FILE", "")
	t.Setenv("SUPABASE_RUNTIME_PROFILE", "compact")
	t.Setenv("PROVISIONER_IMAGE_REF", "test:local")
	dir, key := t.TempDir(), filepath.Join(t.TempDir(), "key")
	if os.Chmod(dir, 0700) != nil || os.WriteFile(key, []byte(strings.Repeat("01", 32)), 0600) != nil {
		t.Fatal("repository fixture")
	}
	t.Setenv("DATABASE_BACKUP_ROOT", dir)
	t.Setenv("DATABASE_BACKUP_KEY_FILE", "")
	if _, _, _, err := runtimeHandler("agent", root, nil); err == nil {
		t.Fatal("missing key")
	}
	t.Setenv("DATABASE_BACKUP_KEY_FILE", key)
	if _, _, _, err := runtimeHandler("agent", root, nil); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
		t.Fatal("check mutated projects")
	}
	if err := os.Chmod(key, 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := runtimeHandler("agent", root, nil); err == nil {
		t.Fatal("public key accepted")
	}
}
