package contracts

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"supabase-manager/internal/haconfig"
)

func TestWorkspaceClosedProtocol(t *testing.T) {
	id := strings.Repeat("1", 32)
	for i, seat := range []string{"A", "B", "C"} {
		r := HAWorkspaceRequest{ID: strings.Repeat("2", 32), ServerID: id, Scope: "sbi-ha-" + id, ManifestSHA256: strings.Repeat("c", 64),
			Seat: seat, NodeID: strings.ToLower(seat), Generation: 2, Action: "prepare", Replication: "strict_sync", MaxConnections: 80,
			Placements: [3]haconfig.Placement{{NodeID: "a", WriterPort: 6200}, {NodeID: "b", WriterPort: 6201}, {NodeID: "c"}}}
		files, err := r.Files()
		if err != nil {
			t.Fatal(err)
		}
		r.SHA256 = HAWorkspaceDigest(files)
		if !r.Valid() {
			t.Fatal("invalid prepared workspace")
		}
		purge := HAPurgeRequest{Workspace: r, RunID: strings.Repeat("3", 32), SeedID: strings.Repeat("4", 32), SystemID: "123", HoldID: strings.Repeat("5", 32), Action: "purge"}
		if purge.Valid() {
			t.Fatal("prepare must never authorize deletion")
		}
		purge.Workspace.Action = "check"
		for _, action := range []string{"purge", "probe"} {
			purge.Action = action
			raw, _ := json.Marshal(purge)
			if decoded, ok := DecodeHAPurgeRequest(raw); !ok || decoded != purge {
				t.Fatal("bad purge encoding")
			}
			for _, extra := range []string{`,"action":"purge"}`, `,"path":"/tmp"}`, `,"force":true}`} {
				if _, ok := DecodeHAPurgeRequest(append(bytes.Clone(raw[:len(raw)-1]), extra...)); ok {
					t.Fatal("accepted extra fields")
				}
			}
		}
		purge.HoldID = purge.RunID
		if purge.Valid() {
			t.Fatal("accepted a run as a maintenance token")
		}
		role := "standby_clone"
		if i == 0 {
			role = "bootstrap"
		}
		if !bytes.Contains(files["member.json"], []byte(role)) || (files["writer.json"] != nil) != (i != 2) {
			t.Fatal("incorrect runtime role")
		}
		if bytes.Contains(files["etcd.json"], []byte("http://")) || !bytes.Contains(files["etcd.json"], []byte("/run/supabase-ha/tls/peer.key")) ||
			!bytes.Contains(files["patroni.json"], []byte("/run/supabase-ha/tls/client.key")) || bytes.Contains(files["patroni.json"], []byte("password")) {
			t.Fatal("unexpected credentials or listeners")
		}
		for _, action := range []string{"probe", "prepare", "check", "remove"} {
			r.Action = action
			raw, _ := json.Marshal(r)
			if got, ok := DecodeHAWorkspaceRequest(raw); !ok || got != r {
				t.Fatal("rejected valid request")
			}
			for _, field := range []string{`,"action":"remove"}`, `,"files":{}}`, `,"path":"/tmp"}`, `,"scope":null}`, `}{}`} {
				b := append(bytes.Clone(raw[:len(raw)-1]), field...)
				if _, ok := DecodeHAWorkspaceRequest(b); ok {
					t.Fatal("accepted invalid field")
				}
			}
		}
		for _, change := range []func(*HAWorkspaceRequest){
			func(v *HAWorkspaceRequest) { v.ID = id },
			func(v *HAWorkspaceRequest) { v.Action = "start" },
			func(v *HAWorkspaceRequest) { v.Generation++ },
			func(v *HAWorkspaceRequest) { v.ManifestSHA256 = strings.Repeat("0", 64) },
			func(v *HAWorkspaceRequest) { v.Scope = "sbi-ha-" + v.ID },
			func(v *HAWorkspaceRequest) { v.MaxConnections++ },
			func(v *HAWorkspaceRequest) { v.NodeID = "other" },
			func(v *HAWorkspaceRequest) { v.Replication = "async" },
			func(v *HAWorkspaceRequest) { v.Placements[i].NodeID = "local" },
		} {
			other := r
			change(&other)
			if other.Valid() {
				t.Fatal("changed identity or renderer accepted")
			}
		}
		bad := maps.Clone(files)
		bad["extra.json"] = []byte("{}")
		if HAWorkspaceDigest(bad) != "" {
			t.Fatal("extra file accepted")
		}
	}
}
