//go:build integration

package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	agent "supabase-manager/apps/provisioner/integration"
	"supabase-manager/internal/contracts"
	"supabase-manager/internal/haconfig"
)

func workspaceDir(a *agent.Agent, m contracts.HAWorkspaceMember, id string) string {
	return filepath.Join(a.Root, ".ha-work-"+m.NodeID, id)
}

// The isolated runner receives no credentials or host paths. Only use
// the exact configuration read from the three temporary Agent roots.
func readWorkspace(t *testing.T, server contracts.HAServer, w contracts.HAWorkspace, agents [3]*agent.Agent, base *haconfig.Preview) *haconfig.Preview {
	t.Helper()
	expected, err := haconfig.WorkspaceTLS(base)
	if err != nil || w.State != "ready" || w.ServerID != server.ID || w.ManifestSHA256 != server.ManifestSHA256 {
		t.Fatal("invalid workspace")
	}
	out := *expected
	out.Writer = nil
	for i, seat := range w.Members {
		if seat.State != "verified" || seat.NodeID != server.Members[i].NodeID || seat.Seat != server.Members[i].Seat {
			t.Fatal("incorrect seat")
		}
		root := workspaceDir(agents[i], seat, w.ID)
		for _, name := range []string{"pgdata", "pgconfig", "etcd"} {
			entries, err := os.ReadDir(filepath.Join(root, name))
			if err != nil || len(entries) != 0 {
				t.Fatal("storage not empty")
			}
		}
		files := map[string][]byte{}
		names := []string{"member.json", "etcd.json", "patroni.json"}
		m := &out.Members[i]
		if m.WriterPort != 0 {
			names = append(names, "writer.json")
		}
		for _, name := range names {
			data, err := os.ReadFile(filepath.Join(root, name))
			if err != nil {
				t.Fatal("missing configuration")
			}
			files[name] = data
		}
		if contracts.HAWorkspaceDigest(files) != seat.SHA256 {
			t.Fatal("workspace digest mismatch")
		}
		var metadata struct{ Initialization, WorkspaceID, ManifestSHA256, NodeID string }
		if json.Unmarshal(files["member.json"], &metadata) != nil || metadata.Initialization != server.Members[i].Initialization ||
			metadata.NodeID != seat.NodeID || metadata.WorkspaceID != w.ID || metadata.ManifestSHA256 != server.ManifestSHA256 {
			t.Fatal("incorrect initialization role")
		}
		m.EtcdArgs = nil
		m.Patroni = nil
		if json.Unmarshal(files["etcd.json"], &m.EtcdArgs) != nil || json.Unmarshal(files["patroni.json"], &m.Patroni) != nil {
			t.Fatal("invalid runtime config")
		}
		if m.WriterPort != 0 {
			if !bytes.Equal(expected.Writer, files["writer.json"]) {
				t.Fatal("wrong writer configuration")
			}
			out.Writer = files["writer.json"]
		}
	}
	got, err := json.Marshal(out)
	want, other := json.Marshal(expected)
	if err != nil || other != nil || !bytes.Equal(got, want) {
		t.Fatal("workspace differs from approved configuration")
	}
	return &out
}

func checkWorkspaceRouting(t *testing.T, admin *nodeHTTPClient, reopen func() http.Handler, heartbeat func(), faults *stageFaults, server contracts.HAServer, agents [3]*agent.Agent, base *haconfig.Preview) {
	t.Helper()
	const list = "/api/ha/workspaces"
	target := serverList + "/" + server.ID
	create := target + "/workspace"
	rows := func(n int) []contracts.HAWorkspace {
		t.Helper()
		result := bootstrapReply[struct{ Workspaces []contracts.HAWorkspace }](t, admin.request(t, "GET", list, nil, 200, "")).Workspaces
		if len(result) != n {
			t.Fatalf("got %d workspaces, want %d", len(result), n)
		}
		return result
	}
	heartbeat()
	faults.legacy.Store(true)
	admin.request(t, "POST", create, nil, 409, "HA_WORKSPACE_UNSUPPORTED")
	faults.legacy.Store(false)
	rows(0)
	faults.loseReply.Store(true)
	faults.blockCleanup.Store(true)
	failed := admin.request(t, "POST", create, nil, 503, "HA_WORKSPACE_CLEANUP_PENDING")
	if faults.loseReply.Load() || bytes.Contains(failed.Body.Bytes(), []byte("private-agent-detail")) {
		t.Fatal("unhandled response loss")
	}
	interrupted := rows(1)[0]
	if interrupted.State != "removing" || interrupted.Members[2].State == "removed" {
		t.Fatal("false cleanup acknowledgement")
	}
	admin.request(t, "DELETE", target, nil, 409, "HA_SERVER_CONFLICT")
	admin.request(t, "POST", create, nil, 409, "HA_WORKSPACE_CONFLICT")
	admin.handler = reopen()
	heartbeat()
	faults.blockCleanup.Store(false)
	if rows(1)[0] != interrupted {
		t.Fatal("lost cleanup progress")
	}
	previous := list + "/" + interrupted.ID
	admin.request(t, "DELETE", previous, nil, 204, "")
	rows(0)
	op := bootstrapReply[contracts.HAWorkspace](t, admin.request(t, "POST", create, nil, 201, ""))
	path := list + "/" + op.ID
	if op.ID == interrupted.ID || op != rows(1)[0] {
		t.Fatal("workspace not persisted")
	}
	admin.handler = reopen()
	heartbeat()
	admin.request(t, "DELETE", previous, nil, 204, "")
	admin.request(t, "DELETE", target, nil, 409, "HA_SERVER_CONFLICT")
	for _, url := range []string{create, path + "/verify"} {
		if op != bootstrapReply[contracts.HAWorkspace](t, admin.request(t, "POST", url, nil, 200, "")) {
			t.Fatal("workspace changed on replay")
		}
	}
	readWorkspace(t, server, op, agents, base)
	// Occupy the last seat. Refuse the operation before removing any of A/B.
	marker := filepath.Join(workspaceDir(agents[2], op.Members[2], op.ID), "pgdata", "PG_VERSION")
	if err := os.WriteFile(marker, []byte("17"), 0600); err != nil {
		t.Fatal(err)
	}
	admin.request(t, "POST", path+"/verify", nil, 409, "HA_WORKSPACE_CHANGED")
	admin.request(t, "DELETE", path, nil, 409, "HA_WORKSPACE_CHANGED")
	if data, err := os.ReadFile(marker); err != nil || string(data) != "17" || rows(1)[0] != op {
		t.Fatal("data or record lost")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	readWorkspace(t, server, op, agents, base)
	admin.request(t, "DELETE", path, nil, 204, "")
	admin.request(t, "DELETE", path, nil, 204, "")
	for i, m := range op.Members {
		if _, err := os.Lstat(workspaceDir(agents[i], m, op.ID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("workspace not removed")
		}
	}
	rows(0)
}
