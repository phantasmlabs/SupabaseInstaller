//go:build integration

package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	agent "supabase-manager/apps/provisioner/integration"
	"supabase-manager/internal/contracts"
)

func (f *stageFaults) interceptTrust(t *testing.T, handler http.Handler, w http.ResponseWriter, r *http.Request) bool {
	if f.legacy.Load() {
		http.NotFound(w, r)
		return true
	}
	b, err := io.ReadAll(r.Body)
	var req struct {
		Action string `json:"action"`
	}
	if err != nil || json.Unmarshal(b, &req) != nil {
		t.Error("invalid certificate body")
		return true
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	if req.Action == "remove" && f.blockCleanup.Load() {
		w.WriteHeader(503)
		return true
	}
	if (req.Action != "install" && req.Action != "prepare") || !f.loseReply.Swap(false) {
		return false
	}
	reply := httptest.NewRecorder()
	handler.ServeHTTP(reply, r)
	if reply.Code != 204 {
		t.Errorf("file delivery before lost response: %d", reply.Code)
	}
	http.Error(w, "private-agent-detail", 503)
	return true
}

func checkTrustDelivery(t *testing.T, admin *nodeHTTPClient, reopen func() http.Handler, heartbeat func(), faults *stageFaults, server contracts.HAServer, agents [3]*agent.Agent, dbPath string) {
	t.Helper()
	const list = "/api/ha/trust"
	target := serverList + "/" + server.ID
	install := target + "/trust"
	attempts := func(want int) []contracts.HATrust {
		t.Helper()
		rows := bootstrapReply[struct{ Trust []contracts.HATrust }](t, admin.request(t, "GET", list, nil, 200, "")).Trust
		if len(rows) != want {
			t.Fatalf("got %d operations, want %d", len(rows), want)
		}
		return rows
	}
	directory := func(i int, id string) string {
		return filepath.Join(agents[i].Root, ".ha-trust-"+server.Members[i].NodeID, id)
	}
	absent := func(i int, id string) {
		t.Helper()
		if _, err := os.Lstat(directory(i, id)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected certificate path for seat %d", i)
		}
	}
	heartbeat()
	faults.legacy.Store(true)
	admin.request(t, "POST", install, nil, 409, "HA_TRUST_UNSUPPORTED")
	faults.legacy.Store(false)
	attempts(0)
	for i := range agents {
		absent(i, "")
	}

	faults.loseReply.Store(true)
	faults.blockCleanup.Store(true)
	res := admin.request(t, "POST", install, nil, 503, "HA_TRUST_CLEANUP_PENDING")
	if faults.loseReply.Load() || bytes.Contains(res.Body.Bytes(), []byte("private-agent-detail")) {
		t.Fatal("lost response was not safely handled")
	}
	failed := attempts(1)[0]
	if failed.State != "removing" || failed.Members[2].State == "removed" {
		t.Fatal("incorrectly confirmed cleanup")
	}
	for i := 0; i < 2; i++ {
		absent(i, failed.ID)
	}
	if _, err := os.Stat(filepath.Join(directory(2, failed.ID), "gateway.key")); err != nil {
		t.Fatal("missing unacknowledged file")
	}
	admin.request(t, "DELETE", target, nil, 409, "HA_SERVER_CONFLICT")
	admin.request(t, "POST", install, nil, 409, "HA_TRUST_CONFLICT")
	admin.handler = reopen()
	heartbeat()
	if attempts(1)[0] != failed {
		t.Fatal("lost unfinished cleanup after restart")
	}
	faults.blockCleanup.Store(false)
	admin.request(t, "DELETE", list+"/"+failed.ID, nil, 204, "")
	attempts(0)
	for i := range agents {
		absent(i, failed.ID)
	}

	created := admin.request(t, "POST", install, nil, 201, "")
	op := bootstrapReply[contracts.HATrust](t, created)
	if op != attempts(1)[0] || op.ID == failed.ID || op.State != "installed" || op.ManifestSHA256 != server.ManifestSHA256 {
		t.Fatal("bad installation receipt")
	}
	path := list + "/" + op.ID
	admin.handler = reopen()
	heartbeat()
	admin.request(t, "DELETE", target, nil, 409, "HA_SERVER_CONFLICT")
	admin.request(t, "DELETE", list+"/"+failed.ID, nil, 204, "")
	for _, url := range []string{install, path + "/verify"} {
		if checked := bootstrapReply[contracts.HATrust](t, admin.request(t, "POST", url, nil, 200, "")); checked != op {
			t.Fatal("unexpected key rotation")
		}
	}

	// Confirm only each seat's identity left the Manager, and the private
	// buffers aren't embedded in the public response or SQLite journals.
	bodies := [][]byte{created.Body.Bytes(), admin.request(t, "GET", list, nil, 200, "").Body.Bytes()}
	for _, suffix := range []string{"", "-wal", "-journal"} {
		b, err := os.ReadFile(dbPath + suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, b)
	}
	for i, m := range op.Members {
		files := map[string][]byte{}
		for _, name := range contracts.HATrustFileNames(len(contracts.HATrustFiles) + len(contracts.HAPostgresTrustFiles)) {
			base := directory(i, op.ID)
			if name[:3] == "pg-" {
				base = filepath.Join(base, "postgres")
			}
			data, err := os.ReadFile(filepath.Join(base, name))
			if err != nil {
				t.Fatal(err)
			}
			files[name] = data
			for _, b := range bodies {
				if bytes.Contains(b, data) || bytes.Contains(b, []byte(base64.StdEncoding.EncodeToString(data))) {
					t.Fatal("credential in Manager response or storage")
				}
			}
		}
		req := contracts.HATrustRequest{Seat: m.Seat, SHA256: m.SHA256, Scope: server.Scope, ExpiresAt: op.ExpiresAt}
		if !req.VerifyFiles(files, time.Now()) || m.State != "verified" {
			t.Fatal("incorrect seat certificate")
		}
	}
	file := filepath.Join(directory(1, op.ID), "postgres", "pg-server.key")
	if err := os.WriteFile(file, []byte("corrupted"), 0600); err != nil {
		t.Fatal(err)
	}
	admin.request(t, "POST", path+"/verify", nil, 409, "HA_TRUST_CHANGED")
	admin.request(t, "POST", install, nil, 409, "HA_TRUST_CHANGED")
	admin.request(t, "DELETE", path, nil, 204, "")
	attempts(0)
	for i := range agents {
		absent(i, op.ID)
	}
}
