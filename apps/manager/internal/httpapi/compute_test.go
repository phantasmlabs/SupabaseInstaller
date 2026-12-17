package httpapi

import (
	"crypto/rand"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/apps/manager/internal/auth"
)

func TestComputeAccess(t *testing.T) {
	const path = "/api/host/compute"
	client, db, _ := newNodeHTTPClient(t)
	client.request(t, "GET", path, nil, 404, "")
	dir, err := os.MkdirTemp("/tmp", "sbi-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "control.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	hasher := auth.NewPasswordHasher(auth.Params{Memory: 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	client.handler = NewRouter(RouterOptions{ComputeSocket: socket, Auth: AuthOptions{Service: auth.NewService(db, hasher, rand.Reader, time.Now), PublicOrigin: nodeTestOrigin}})
	anon := nodeHTTPClient{handler: client.handler, origin: nodeTestOrigin}
	anon.request(t, "GET", path, nil, 401, "UNAUTHENTICATED")
	anon.request(t, "POST", path, nil, 403, "INVALID_CSRF")
	client.request(t, "POST", path, `{"action":"delete"}`, 400, "INVALID_POLICY")
	op := strings.Repeat("a", 32)
	received := make(chan string, 2)
	go func() {
		for i := 0; i < 2; i++ {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			var cmd computeRequest
			json.NewDecoder(conn).Decode(&cmd)
			received <- cmd.Action
			json.NewEncoder(conn).Encode(map[string]any{"application": "shop", "operation": op, "maxNodes": 2, "ceiling": 3, "paused": i == 1, "secret": "omit-me"})
			conn.Close()
		}
	}()
	res := client.request(t, "GET", path, nil, 200, "")
	if strings.Contains(res.Body.String(), "omit-me") || <-received != "status" {
		t.Fatal("unexpected status")
	}
	res = client.request(t, "POST", path, map[string]any{"operation": op, "revision": 0, "action": "pause"}, 200, "")
	if !strings.Contains(res.Body.String(), `"paused":true`) || <-received != "pause" {
		t.Fatal("expected pause")
	}
}
