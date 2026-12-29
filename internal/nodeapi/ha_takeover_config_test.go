package nodeapi

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgprimary"
	"supabase-manager/internal/hapki"
	"supabase-manager/internal/nodeidentity"
)

func takeoverFixture(t *testing.T, controller, localReplica bool) (string, takeoverDocument) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	put := func(name string, b []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	q := ownershipRequest(t)
	now := time.Now()
	scope := q.DCS.Workspace.Scope
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	doc := takeoverDocument{Role: "replica", NodeID: "b", Generation: q.DCS.Workspace.Generation, Previous: hapgprimary.LeaderTerm{Scope: scope, Cluster: 9, Seat: "A", Timeline: 3, Revision: 12, Lease: 32, SystemID: q.SystemID}, Witness: pub, DCSMember: "dcs-b", DCSHosts: map[string]string{"dcs-a": "10.1.1.1", "dcs-b": "10.1.1.2", "dcs-c": "10.1.1.3"}, ExpiresAt: now.Truncate(time.Second).UTC().Add(time.Hour)}
	issue := func(prefix string, client bool) *hapki.Bundle {
		b, e := hapki.Issue(scope, now)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(b.Clear)
		if client {
			for _, name := range []string{"client.key", "client.crt", "server-ca.crt"} {
				put(prefix+"-"+name, b.Probe[name])
			}
		}
		return b
	}
	fingerprint := func(b []byte) string { block, _ := pem.Decode(b); return nodeidentity.Fingerprint(block.Bytes) }
	endpoint := func(b *hapki.Bundle, i, port int) takeoverEndpoint {
		return takeoverEndpoint{Address: fmt.Sprintf("127.0.0.1:%d", port), ServerName: "dcs-" + string("abc"[i]), PeerSHA256: fingerprint(b.Members[i].Etcd["server.crt"])}
	}
	issue("dcs", true)
	doc.Fence = endpoint(issue("fence", true), 0, 36100)
	samples := issue("sample", controller)
	if localReplica {
		for _, name := range []string{"server.key", "server.crt", "client-ca.crt"} {
			put("sample-"+name, samples.Members[1].Etcd[name])
		}
		doc.Replica = &takeoverReplica{Request: q, Address: "127.0.0.1:36201", ControllerSHA256: fingerprint(samples.Probe["client.crt"])}
	}
	if controller {
		doc.Role = "controller"
		if !localReplica {
			doc.NodeID = "supervisor"
		}
		grants := issue("grant", true)
		_, signer, e := ed25519.GenerateKey(nil)
		if e != nil {
			t.Fatal(e)
		}
		put("grant-signer.key", []byte(base64.StdEncoding.EncodeToString(signer.Seed())+"\n"))
		for i := 1; i <= 2; i++ {
			request := q
			w := &request.DCS.Workspace
			w.Seat, w.NodeID = string("ABC"[i]), string("abc"[i])
			request.DCS.Trust.Seat, request.DCS.Trust.NodeID = w.Seat, w.NodeID
			files, e := w.Files()
			if e != nil {
				t.Fatal(e)
			}
			w.SHA256 = contracts.HAWorkspaceDigest(files)
			doc.Standbys = append(doc.Standbys, takeoverStandby{Request: request, Sample: endpoint(samples, i, 36200+i), Writer: endpoint(grants, i, 36300+i)})
		}
	}
	data, e := json.Marshal(doc)
	if e != nil {
		t.Fatal(e)
	}
	put("takeover.json", data)
	return dir, doc
}

func TestTakeoverConfigRoles(t *testing.T) {
	for _, roles := range [][2]bool{{true, false}, {false, true}, {true, true}} {
		controller, local := roles[0], roles[1]
		dir, d := takeoverFixture(t, controller, local)
		c, e := LoadTakeoverConfig(dir, d.NodeID, d.Generation)
		if e != nil {
			t.Fatalf("controller=%t local=%t: %v", controller, local, e)
		}
		if (c.Controller != nil) != controller || (c.Replica != nil) != local || c.DCS.Previous != d.Previous || c.DCS.Hosts["dcs-b"] != "10.1.1.2" || c.Verify() != nil {
			t.Fatal("role misbinding")
		}
		if local && (c.Replica.Fence == nil || c.Replica.TLS.Address.String() != d.Replica.Address) {
			t.Fatal("replica missing enrollment")
		}
		if controller {
			if len(c.Signer) != ed25519.PrivateKeySize || !c.Controller.Writers[1].Key.Equal(c.Signer.Public()) || c.Controller.Standbys[0].Request.Epoch != d.Standbys[0].Request.Epoch {
				t.Fatal("wrong signer or request")
			}
		} else if c.Signer != nil {
			t.Fatal("replica obtained signer")
		}
		if _, e = LoadTakeoverConfig(dir, "other", d.Generation); e == nil {
			t.Fatal("wrong host accepted")
		}
		if _, e = LoadTakeoverConfig(dir, d.NodeID, d.Generation+1); e == nil {
			t.Fatal("wrong generation accepted")
		}
		encoded, e := json.Marshal(c)
		if e != nil || !bytes.Equal(encoded, []byte("{}")) || !strings.Contains(fmt.Sprintf("%#v", c), "redacted") {
			t.Fatal("configuration not redacted")
		}
	}
}

func TestTakeoverConfigRejectsCrossBinding(t *testing.T) {
	dir, d := takeoverFixture(t, true, true)
	path := filepath.Join(dir, "takeover.json")
	original, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	reject := func(t *testing.T, raw []byte, id string) {
		t.Helper()
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if c, e := LoadTakeoverConfig(dir, id, d.Generation); e == nil || c != nil {
			t.Fatal("invalid trust accepted")
		}
	}
	for name, change := range map[string]func(*takeoverDocument){
		"unknown role":             func(d *takeoverDocument) { d.Role = "auto" },
		"controller on A":          func(d *takeoverDocument) { d.NodeID = "a"; d.Replica = nil },
		"mismatched local request": func(d *takeoverDocument) { d.Replica.Request.Epoch++ },
		"mismatched local address": func(d *takeoverDocument) { d.Replica.Address = "127.0.0.1:45112" },
		"mismatched sample leaf":   func(d *takeoverDocument) { d.Standbys[0].Sample.PeerSHA256 = strings.Repeat("e", 64) },
		"wrong local controller":   func(d *takeoverDocument) { d.Replica.ControllerSHA256 = strings.Repeat("c", 64) },
		"unknown DCS member":       func(d *takeoverDocument) { d.DCSMember = "dcs-z" },
		"public DCS":               func(d *takeoverDocument) { d.DCSHosts["dcs-b"] = "203.0.113.4" },
		"duplicate DCS":            func(d *takeoverDocument) { d.DCSHosts["dcs-b"] = d.DCSHosts["dcs-a"] },
		"expired":                  func(d *takeoverDocument) { d.ExpiresAt = time.Now().Add(-time.Minute) },
		"stale revision":           func(d *takeoverDocument) { d.Previous.Revision = 0 },
		"old primary mismatch":     func(d *takeoverDocument) { d.Previous.SystemID = "456" },
		"foreign prior lease":      func(d *takeoverDocument) { d.Previous.Seat = "B" },
		"repeated seat":            func(d *takeoverDocument) { d.Standbys[1].Request = d.Standbys[0].Request },
		"repeated grant cert":      func(d *takeoverDocument) { d.Standbys[1].Writer.PeerSHA256 = d.Standbys[0].Writer.PeerSHA256 },
		"fence and sample overlap": func(d *takeoverDocument) { d.Fence.Address = d.Replica.Address },
		"public writer":            func(d *takeoverDocument) { d.Standbys[1].Writer.Address = "198.51.100.8:8080" },
		"bad witness":              func(d *takeoverDocument) { d.Witness = make([]byte, 32) },
		"missing standby":          func(d *takeoverDocument) { d.Standbys = d.Standbys[:1] },
	} {
		t.Run(name, func(t *testing.T) {
			var doc takeoverDocument
			if err := json.Unmarshal(original, &doc); err != nil {
				t.Fatal(err)
			}
			change(&doc)
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			reject(t, raw, doc.NodeID)
		})
	}
	reject(t, append([]byte(`{"opaque":2,`), original[1:]...), d.NodeID)
	reject(t, append([]byte(`{"role":"controller",`), original[1:]...), d.NodeID)
}

func TestTakeoverConfigRejectsFileChanges(t *testing.T) {
	for _, mode := range []string{"mode", "symlink", "hardlink", "extra secret", "wrong key", "tampered pin", "changed trust", "replaced directory"} {
		t.Run(mode, func(t *testing.T) {
			dir, d := takeoverFixture(t, true, true)
			cfg, e := LoadTakeoverConfig(dir, d.NodeID, d.Generation)
			if e != nil {
				t.Fatal(e)
			}
			defer clear(cfg.Signer)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			key := filepath.Join(dir, "grant-signer.key")
			switch mode {
			case "mode":
				must(os.Chmod(key, 0644))
			case "symlink":
				dest := filepath.Join(t.TempDir(), "key")
				must(os.Rename(key, dest))
				must(os.Symlink(dest, key))
			case "hardlink":
				must(os.Link(key, filepath.Join(t.TempDir(), "link")))
			case "extra secret":
				must(os.WriteFile(filepath.Join(dir, "extra.key"), []byte("wrong"), 0600))
			case "wrong key":
				must(os.WriteFile(key, []byte("malformed"), 0600))
			case "tampered pin":
				d.Replica.ControllerSHA256 = strings.Repeat("b", 64)
				raw, e := json.Marshal(d)
				must(e)
				must(os.WriteFile(filepath.Join(dir, "takeover.json"), raw, 0600))
			case "changed trust":
				alt, e := os.ReadFile(filepath.Join(dir, "grant-server-ca.crt"))
				must(e)
				must(os.WriteFile(filepath.Join(dir, "sample-client-ca.crt"), alt, 0600))
			case "replaced directory":
				old := filepath.Join(t.TempDir(), "old")
				must(os.Rename(dir, old))
				must(os.Mkdir(dir, 0700))
				for n := range cfg.digests {
					b, e := os.ReadFile(filepath.Join(old, n))
					must(e)
					must(os.WriteFile(filepath.Join(dir, n), b, 0600))
				}
			}
			if cfg.Verify() == nil {
				t.Fatal("accepted replacement")
			}
			if mode != "replaced directory" {
				if _, e := LoadTakeoverConfig(dir, d.NodeID, d.Generation); e == nil {
					t.Fatal("accepted malformed enrollment")
				}
			}
		})
	}
}

func TestTakeoverAfterReenrollment(t *testing.T) {
	for _, leader := range []string{"B", "C"} {
		t.Run(leader, func(t *testing.T) {
			dir, d := takeoverFixture(t, true, false)
			d.Previous.Seat = leader
			for i := range d.Standbys {
				q := &d.Standbys[i].Request
				q.Leader, q.Target = leader, leader
				w := &q.DCS.Workspace
				if w.Seat == leader {
					w.NodeID, w.Seat = "a", "A"
					q.DCS.Trust.Seat, q.DCS.Trust.NodeID = "A", "a"
					q.StandbyID = ""
					files, e := w.Files()
					if e != nil {
						t.Fatal(e)
					}
					w.SHA256 = contracts.HAWorkspaceDigest(files)
					image := "sha256:" + strings.Repeat("b", 64)
					for _, name := range []string{"SEED", "STANDBY", "ETCD", "PRIMARY"} {
						t.Setenv("NODE_HA_"+name+"_IMAGE", image)
					}
					if r, _, e := takeoverOwnership(t.TempDir(), *q); e != nil || r.SeedImage != image {
						t.Fatal("recovered A ownership", e)
					}
					t.Setenv("NODE_HA_PRIMARY_IMAGE", "")
					if _, _, e := takeoverOwnership(t.TempDir(), *q); e == nil {
						t.Fatal("missing original image")
					}
				}
			}
			data, e := json.Marshal(d)
			if e != nil {
				t.Fatal(e)
			}
			if e = os.WriteFile(filepath.Join(dir, "takeover.json"), data, 0600); e != nil {
				t.Fatal(e)
			}
			cfg, e := LoadTakeoverConfig(dir, d.NodeID, d.Generation)
			if e != nil {
				t.Fatal(e)
			}
			defer clear(cfg.Signer)
			if cfg.Controller == nil || cfg.DCS.Previous != d.Previous {
				t.Fatal("wrong source term")
			}
			d.Previous.Seat = "A"
			if d.valid(d.NodeID, d.Generation, time.Now()) {
				t.Fatal("stale enrollment")
			}
		})
	}
}

func TestSamplerRejoinOptIn(t *testing.T) {
	dir, d := takeoverFixture(t, false, true)
	for _, enabled := range []bool{false, true} {
		d.Replica.AutoRejoin = enabled
		data, e := json.Marshal(d)
		if e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(filepath.Join(dir, "takeover.json"), data, 0600); e != nil {
			t.Fatal(e)
		}
		cfg, e := LoadTakeoverConfig(dir, d.NodeID, d.Generation)
		if e != nil || (cfg.Replica.OnRejoin != nil) != enabled {
			t.Fatal(enabled, e)
		}
	}
}

func TestReplacementEnrollment(t *testing.T) {
	dir, d := takeoverFixture(t, false, true)
	write := func(name string, b []byte) {
		t.Helper()
		if e := os.WriteFile(filepath.Join(dir, name), b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	store := func() {
		raw, e := json.Marshal(d)
		if e != nil {
			t.Fatal(e)
		}
		write("takeover.json", raw)
	}
	for _, name := range []string{"server.crt", "server.key", "client-ca.crt"} {
		if e := os.Rename(filepath.Join(dir, "sample-"+name), filepath.Join(dir, "rejoin-"+name)); e != nil {
			t.Fatal(e)
		}
	}
	d.Replica.Export = &replacementExport{Address: "127.0.0.1:36209", ClientSHA256: d.Fence.PeerSHA256, MaxBytes: 1 << 30}
	d.Replica.AutoRejoin = true
	for _, name := range []string{"server.crt", "server.key", "client-ca.crt"} {
		data, e := os.ReadFile(filepath.Join(dir, "rejoin-"+name))
		if e != nil {
			t.Fatal(e)
		}
		write("sample-"+name, data)
	}
	store()
	cfg, e := LoadTakeoverConfig(dir, d.NodeID, d.Generation)
	if e != nil || cfg.Replica.Export == nil {
		t.Fatal(e)
	}
	d.Replica.AutoRejoin = false
	store()
	if _, e = LoadTakeoverConfig(dir, d.NodeID, d.Generation); e == nil {
		t.Fatal("export without staging")
	}
	dir, d = takeoverFixture(t, false, false)
	q := ownershipRequest(t)
	q.Action = "ready"
	q.Leader, q.Target = "B", "B"
	d.Previous.Seat = "B"
	d.Role = "replacement"
	b, e := hapki.Issue(q.DCS.Workspace.Scope, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	defer b.Clear()
	for _, name := range []string{"client.crt", "client.key", "server-ca.crt"} {
		write("rejoin-"+name, b.Probe[name])
	}
	write("rejoin.password", []byte(base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))))
	write("rejoin.root-key", bytes.Repeat([]byte("a"), 64))
	d.Replacement = &replacementDocument{Request: q, MaxBytes: 1 << 30}
	for _, i := range []int{0, 2} {
		cert, _ := pem.Decode(b.Members[i].Etcd["server.crt"])
		d.Replacement.Sources = append(d.Replacement.Sources, replacementSource{Seat: string("ABC"[i]), Peer: takeoverEndpoint{Address: fmt.Sprintf("127.0.0.1:%d", 36210+i), ServerName: "dcs-" + string("abc"[i]), PeerSHA256: nodeidentity.Fingerprint(cert.Bytes)}})
	}
	store()
	cfg, e = LoadTakeoverConfig(dir, d.NodeID, d.Generation)
	if e != nil || cfg.replacement == nil || len(cfg.replacement.transfers) != 2 {
		t.Fatal(e)
	}
	defer cfg.replacement.clear()
	d.Replacement.Sources[1].Seat = "A"
	store()
	if _, e = LoadTakeoverConfig(dir, d.NodeID, d.Generation); e == nil {
		t.Fatal("duplicate source")
	}
}

func TestReplacementDurableClaim(t *testing.T) {
	root := t.TempDir()
	q := ownershipRequest(t)
	w := q.DCS.Workspace
	dir := filepath.Join(root, ".ha-work-"+w.NodeID)
	if e := os.Mkdir(dir, 0700); e != nil {
		t.Fatal(e)
	}
	cfg := &TakeoverConfig{replacement: &replacementService{request: q}}
	service := TakeoverService{cfg: cfg, runner: hapgprimary.Runner{Root: root}}
	offer := hapgprimary.RejoinOffer{Standby: hapgprimary.CleanStandby{Binding: strings.Repeat("a", 64)}}
	if e := service.claimReplacement(offer); e != nil {
		t.Fatal(e)
	}
	restarted := TakeoverService{cfg: cfg, runner: service.runner}
	if restarted.claimReplacement(offer) == nil {
		t.Fatal("duplicate replacement after restart")
	}
	offer.Standby.Binding = strings.Repeat("b", 64)
	if restarted.claimReplacement(offer) == nil {
		t.Fatal("conflicting volume")
	}
}
