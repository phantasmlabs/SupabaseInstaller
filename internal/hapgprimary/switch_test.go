package hapgprimary

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"supabase-manager/internal/contracts"
)

func TestSwitchRequiresRunningOwnedMember(t *testing.T) {
	for _, tc := range []struct{ seat, action, leader, target string }{
		{"A", "switch", "A", "B"}, {"B", "switch", "B", "A"}, {"A", "enable", "C", "A"},
		{"B", "enable", "A", "B"}, {"C", "exclude", "A", "B"}, {"B", "disable", "A", "A"},
		{"A", "disable", "B", "B"}, {"A", "enable", "A", "A"}, {"C", "ready", "C", "C"}, {"A", "inspect", "B", "B"},
	} {
		t.Run(tc.seat+"-"+tc.action, func(t *testing.T) {
			r := Runner{Root: t.TempDir(), Image: "sha256:" + strings.Repeat("e", 64)}
			p := standbyRequest(t, tc.seat)
			q := contracts.HASwitchRequest{ID: strings.Repeat("8", 32), Epoch: time.Now().UnixNano(), PrimaryID: p.PrimaryID, SeedID: p.SeedID, SystemID: p.SystemID, DCS: p.DCS, Action: tc.action, Leader: tc.leader, Target: tc.target}
			m := r.member(contracts.HAPrimaryRequest{ID: q.PrimaryID, SeedID: q.SeedID, SystemID: q.SystemID, DCS: q.DCS})
			binding := ""
			if tc.seat != "A" {
				m.asStandby(p)
				q.StandbyID = p.ID
				binding = standbyBinding(p)
			}
			var c container
			c.ID, c.Image, c.Name, c.Path, c.Args = strings.Repeat("d", 64), m.image, "/"+m.name, "/bin/bash", m.args
			c.Config.Labels = map[string]string{m.owner: m.label}
			c.NetworkSettings.Networks = map[string]struct {
				NetworkID string
				Aliases   []string
			}{m.scope: {"net", []string{m.alias}}}
			c.HostConfig.Mounts = slices.Clone(m.mounts)
			c.HostConfig.Tmpfs = map[string]string{runtimeDir: tmpfs}
			c.HostConfig.LogConfig.Type = "none"
			c.HostConfig.RestartPolicy.Name = "no"
			c.State.Running = true
			var execs int
			var failure error
			run := func(_ context.Context, input []byte, args ...string) ([]byte, error) {
				if input != nil {
					t.Fatal("unexpected payload")
				}
				switch args[0] + " " + args[1] {
				case "image inspect":
					return json.Marshal(map[string]string{"ID": r.Image})
				case "network inspect":
					return json.Marshal(map[string]any{"ID": "net", "Name": m.scope, "Internal": true, "Driver": "bridge"})
				case "container ls":
					if !slices.Contains(args, "label="+m.owner+"="+m.label) {
						t.Fatal("unexpected owner")
					}
					return []byte(c.ID), nil
				case "container inspect":
					return json.Marshal(c)
				case "container exec":
					execs++
					if !slices.Equal(args[2:], []string{c.ID, "python3", "-c", switchScript, q.SystemID, m.alias, tc.action, "pg-" + strings.ToLower(tc.leader), "pg-" + strings.ToLower(tc.target), "strict_sync", binding}) {
						t.Fatal("unbound exec")
					}
					return nil, failure
				default:
					t.Fatal("unexpected runtime mutation")
					return nil, nil
				}
			}
			observed := 0
			probe := func(ctx context.Context, input []byte, args ...string) ([]byte, error) {
				if args[0] != "container" || args[1] != "exec" {
					return run(ctx, input, args...)
				}
				observed++
				if input != nil || !slices.Equal(args[2:], []string{c.ID, "python3", "-c", restScript + "\n" + leadershipBody, q.SystemID, m.alias, q.DCS.Workspace.Scope, q.DCS.Workspace.Replication}) {
					t.Fatal("unbound leadership check")
				}
				return []byte(`{"cluster":42,"revision":88,"timeline":3,"lease":74}`), failure
			}
			if tc.action == "ready" {
				result, err := r.observeLeader(t.Context(), q, probe)
				if err != nil || result.Term().Seat != tc.seat || result.Term().Revision != 88 || result.Term().SystemID != q.SystemID || !result.strict || observed != 1 {
					t.Fatal("leadership observation", result, err)
				}
			} else if _, err := r.observeLeader(t.Context(), q, probe); err != ErrLeadershipUnknown || observed != 0 {
				t.Fatal("mutating or inspect request accepted")
			}
			apply := func() error { return r.switchMember(context.Background(), q, run) }
			if apply() != nil || execs != 1 {
				t.Fatal("valid member rejected")
			}
			failure = errors.New("secret")
			if apply() != unavailable || execs != 2 {
				t.Fatal("runtime failure leaked or ignored")
			}
			failure = nil
			c.State.Running = false
			if apply() == nil {
				t.Fatal("stopped member accepted")
			}
			c.State.Running = true
			c.HostConfig.Mounts[0].Source = "foreign"
			if apply() == nil {
				t.Fatal("foreign volume accepted")
			}
			c.HostConfig.Mounts[0] = m.mounts[0]
			c.Config.Labels[m.owner] = "foreign"
			if tc.action == "ready" {
				if _, err := r.observeLeader(t.Context(), q, probe); err != ErrLeadershipUnknown || observed != 1 {
					t.Fatal("foreign member probed")
				}
			}
			if apply() == nil || execs != 2 {
				t.Fatal("foreign owner accepted or exec attempted")
			}
		})
	}
}

func TestSwitchStatusOnPrivateTLS(t *testing.T) {
	for _, seat := range []string{"A", "B", "C"} {
		p := standbyRequest(t, seat)
		raw, err := config(contracts.HAPrimaryRequest{DCS: p.DCS, Password: sample(t).Password})
		var cfg map[string]any
		if err != nil || json.Unmarshal(raw, &cfg) != nil {
			t.Fatal("bad config")
		}
		rest := cfg["restapi"].(map[string]any)
		ctl := cfg["ctl"].(map[string]any)
		allowed := rest["allowlist"].([]any)
		if rest["connect_address"] != "pg-"+strings.ToLower(seat)+":8008" || rest["certfile"] != runtimeDir+"/tls/pg-server.crt" || rest["keyfile"] != runtimeDir+"/tls/pg-server.key" || ctl["cacert"] != runtimeDir+"/tls/pg-ca.crt" || ctl["insecure"] != false || ctl["auth"] != "status:" || len(allowed) != 1 || allowed[0] != "127.0.0.1/32" || rest["allowlist_include_members"] != false || rest["authentication"].(map[string]any)["password"] != sample(t).Password {
			t.Fatal("unsafe peer or administration settings")
		}
	}
}

// Exercise the in-container client against real loopback HTTPS. The
// certificate SAN is deliberately different from the dialled address.
func TestLoopbackTLS(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires python3")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if errors.Is(err, os.ErrPermission) {
		t.Skip("loopback listener restricted")
	}
	if err != nil {
		t.Fatal(err)
	}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() != "/reload" || r.Method != http.MethodPost || r.Host == "" {
			t.Error("unexpected request")
		}
		if user, password, ok := r.BasicAuth(); !ok || user != "admin" || password != "dummy" {
			t.Error("missing authorization")
		}
		w.WriteHeader(http.StatusAccepted)
	})}}
	server.StartTLS()
	defer server.Close()
	cert := server.Certificate()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer("8008", port, `"/run/supabase-ha/tls/pg-ca.crt"`, "sys.argv[1]").Replace(restScript)
	script += "\nrest('/reload', {'username':'admin', 'password':'dummy'})"
	call := func(host string) ([]byte, error) {
		return exec.Command(python, "-I", "-c", script, ca, host).CombinedOutput()
	}
	if b, err := call(cert.DNSNames[0]); err != nil {
		t.Fatalf("loopback TLS failed: %v %s", err, b)
	}
	if _, err := call("wrong.invalid"); err == nil {
		t.Fatal("wrong TLS identity accepted")
	}
}

func TestSwitchHandoffConditions(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires python3")
	}
	if out, err := exec.Command(python, "-I", "-B", "testdata/switch.py").CombinedOutput(); err != nil {
		t.Fatalf("handoff checks: %v %s", err, out)
	}
}

func TestSwitchWireProtocol(t *testing.T) {
	now := time.Now()
	p := standbyRequest(t, "B")
	q := contracts.HASwitchRequest{ID: strings.Repeat("8", 32), Epoch: now.UnixNano(), PrimaryID: p.PrimaryID, SeedID: p.SeedID, StandbyID: p.ID, SystemID: p.SystemID, DCS: p.DCS, Action: "enable", Leader: "A", Target: "B"}
	raw, _ := json.Marshal(q)
	if _, ok := contracts.DecodeHASwitchRequest(raw, now); !ok {
		t.Fatal("rejected valid candidate")
	}
	for _, bad := range [][]byte{append(raw, ' '), append([]byte(`{"action":"switch",`), raw[1:]...), append([]byte(`{"password":"unexpected",`), raw[1:]...)} {
		if _, ok := contracts.DecodeHASwitchRequest(bad, now); ok {
			t.Fatal("accepted ambiguous request")
		}
	}
	for _, edit := range []func(*contracts.HASwitchRequest){
		func(r *contracts.HASwitchRequest) { r.ID = r.StandbyID },
		func(r *contracts.HASwitchRequest) { r.StandbyID = "" },
		func(r *contracts.HASwitchRequest) { r.SystemID = "0" },
		func(r *contracts.HASwitchRequest) { r.Epoch = 0 },
		func(r *contracts.HASwitchRequest) { r.Epoch = now.Add(6 * time.Minute).UnixNano() },
		func(r *contracts.HASwitchRequest) { r.Leader = "C" },
		func(r *contracts.HASwitchRequest) { r.Target = "C" },
		func(r *contracts.HASwitchRequest) { r.Action = "switch" },
		func(r *contracts.HASwitchRequest) { r.Action = "exclude" },
		func(r *contracts.HASwitchRequest) { r.Action = "ready" },
		func(r *contracts.HASwitchRequest) { r.Action = "disable"; r.Leader = "B" },
		func(r *contracts.HASwitchRequest) { r.DCS.Action = "stop" },
		func(r *contracts.HASwitchRequest) { r.DCS.Trust.ExpiresAt = now.Add(-time.Second) },
	} {
		bad := q
		edit(&bad)
		if bad.ValidAt(now) {
			t.Fatalf("accepted invalid %s on seat B", bad.Action)
		}
	}
}
