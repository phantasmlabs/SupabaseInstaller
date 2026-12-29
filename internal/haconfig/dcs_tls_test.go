package haconfig

import (
	"bytes"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func dcsPreview(t *testing.T, policy string, restore bool) *Preview {
	t.Helper()
	p, err := Render("sbi-ha-tls", policy, 320, restore, [3]Placement{
		{NodeID: "east", WriterPort: 6543}, {NodeID: "north"}, {NodeID: "west", WriterPort: 6543},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func previewJSON(t *testing.T, p *Preview) []byte {
	t.Helper()
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func roundTripPreview(t *testing.T, p *Preview) *Preview {
	t.Helper()
	// Simulate a JSON consumer that reorders all object properties, including
	// the embedded raw writer configuration.
	var doc any
	if err := json.Unmarshal(previewJSON(t, p), &doc); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Preview
	if err = json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	return &decoded
}

func TestWithDCSTLSAllMembers(t *testing.T) {
	for _, policy := range []string{"async", "strict_sync"} {
		for _, restore := range []bool{false, true} {
			original := dcsPreview(t, policy, restore)
			for _, base := range []*Preview{original, roundTripPreview(t, original)} {
				before := previewJSON(t, base)
				got, err := WithDCSTLS(base)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(before, previewJSON(t, base)) {
					t.Fatal("TLS derivation mutated the original preview")
				}
				if got.Scope != original.Scope || got.Isolation != original.Isolation || got.Replication != policy || !bytes.Equal(got.Writer, original.Writer) {
					t.Fatal("database policy or writer was changed")
				}
				for i, m := range got.Members {
					node := "dcs-" + string(rune('a'+i))
					expect := map[string]string{
						"--name": node, "--data-dir": "/dcs", "--initial-cluster-token": original.Scope,
						"--listen-client-urls": "https://0.0.0.0:2379", "--advertise-client-urls": "https://" + node + ":2379",
						"--listen-peer-urls": "https://0.0.0.0:2380", "--initial-advertise-peer-urls": "https://" + node + ":2380",
						"--initial-cluster": "dcs-a=https://dcs-a:2380,dcs-b=https://dcs-b:2380,dcs-c=https://dcs-c:2380",
						"--cert-file":       "/opt/lab/tls/server.crt", "--key-file": "/opt/lab/tls/server.key",
						"--trusted-ca-file":  "/opt/lab/tls/client-ca.crt",
						"--client-cert-file": "/opt/lab/tls/gateway.crt", "--client-key-file": "/opt/lab/tls/gateway.key",
						"--peer-cert-file": "/opt/lab/tls/peer.crt", "--peer-key-file": "/opt/lab/tls/peer.key",
						"--peer-trusted-ca-file": "/opt/lab/tls/peer-ca.crt",
					}
					for flag, want := range expect {
						pos := slices.Index(m.EtcdArgs, flag)
						if pos < 0 || pos+1 >= len(m.EtcdArgs) || m.EtcdArgs[pos+1] != want {
							t.Fatalf("%s has wrong %s", node, flag)
						}
					}
					if len(m.EtcdArgs) != len(original.Members[i].EtcdArgs)+18 ||
						!slices.Contains(m.EtcdArgs, "--client-cert-auth=true") || !slices.Contains(m.EtcdArgs, "--peer-client-cert-auth=true") ||
						strings.Contains(strings.Join(m.EtcdArgs, " "), "http://") {
						t.Fatalf("incomplete mTLS arguments for %s", node)
					}
					client := map[string]any{
						"hosts": []string{"dcs-a:2379", "dcs-b:2379", "dcs-c:2379"}, "protocol": "https",
						"cacert": "/opt/lab/tls/server-ca.crt", "cert": "/opt/lab/tls/client.crt", "key": "/opt/lab/tls/client.key",
					}
					if !reflect.DeepEqual(m.Patroni["etcd3"], client) {
						t.Fatalf("invalid Patroni mTLS for %s", node)
					}
					// Revert just the two transport fields on the derived value.
					// The remaining member must still match the original renderer.
					m.EtcdArgs = original.Members[i].EtcdArgs
					m.Patroni["etcd3"] = original.Members[i].Patroni["etcd3"]
					if !reflect.DeepEqual(m, original.Members[i]) {
						t.Fatalf("changed unrelated member configuration on %s", node)
					}
				}
			}
		}
	}
}

func TestWithDCSTLSDerivationsAreIndependent(t *testing.T) {
	base := dcsPreview(t, "strict_sync", false)
	before := previewJSON(t, base)
	first, err := WithDCSTLS(base)
	if err != nil {
		t.Fatal(err)
	}
	second, err := WithDCSTLS(base)
	if err != nil {
		t.Fatal(err)
	}
	wire := previewJSON(t, second)
	if !bytes.Equal(previewJSON(t, first), wire) {
		t.Fatal("nondeterministic TLS settings")
	}
	for _, value := range []string{"BEGIN PRIVATE KEY", "BEGIN CERTIFICATE", `"password"`, `"authentication"`} {
		if bytes.Contains(wire, []byte(value)) {
			t.Fatal("unexpected credentials in TLS preview")
		}
	}
	if next, err := WithDCSTLS(first); err == nil || next != nil {
		t.Fatal("accepted an already transformed preview")
	}
	first.Writer[0] = ' '
	first.Members[0].EtcdArgs[1] = "changed"
	first.Members[0].Patroni["etcd3"].(map[string]any)["hosts"].([]string)[0] = "other"
	first.Members[1].Patroni["postgresql"].(map[string]any)["parameters"].(map[string]any)["max_connections"] = 1
	if !bytes.Equal(before, previewJSON(t, base)) || !bytes.Equal(wire, previewJSON(t, second)) {
		t.Fatal("shared mutable configuration")
	}
}

func TestWithDCSTLSRejectsDrift(t *testing.T) {
	for _, p := range []*Preview{nil, {}} {
		if out, err := WithDCSTLS(p); err == nil || out != nil {
			t.Fatal("accepted missing preview")
		}
	}
	for name, edit := range map[string]func(*Preview){
		"invalid scope":    func(p *Preview) { p.Scope = "../sbi" },
		"renamed scope":    func(p *Preview) { p.Scope = "sbi-ha-new" },
		"duplicate host":   func(p *Preview) { p.Members[2].NodeID = p.Members[1].NodeID },
		"local host":       func(p *Preview) { p.Members[0].NodeID = "local" },
		"empty host":       func(p *Preview) { p.Members[0].NodeID = "" },
		"changed seat":     func(p *Preview) { p.Members[2].Seat = "B" },
		"moved seat":       func(p *Preview) { p.Members[0], p.Members[2] = p.Members[2], p.Members[0] },
		"second bootstrap": func(p *Preview) { p.Members[1].Initialization = "bootstrap" },
		"single writer":    func(p *Preview) { p.Members[0].WriterPort = 0 },
		"wrong policy":     func(p *Preview) { p.Replication = "strict_sync" },
		"shared volume":    func(p *Preview) { p.Members[2].EtcdVolume = p.Members[1].EtcdVolume },
		"missing Patroni":  func(p *Preview) { p.Members[0].Patroni = nil },
		"fractional limit": func(p *Preview) {
			p.Members[0].Patroni["postgresql"].(map[string]any)["parameters"].(map[string]any)["max_connections"] = 320.5
		},
		"unknown client":   func(p *Preview) { p.Members[1].Patroni["etcd3"].(map[string]any)["protocol"] = "http" },
		"unknown callback": func(p *Preview) { p.Members[2].Patroni["postgresql"].(map[string]any)["callbacks"] = "untrusted-value" },
		"wrong endpoint":   func(p *Preview) { p.Members[0].Patroni["etcd3"].(map[string]any)["hosts"] = []string{"outside:2379"} },
		"mixed peers": func(p *Preview) {
			p.Members[1].EtcdArgs[15] = strings.Replace(p.Members[1].EtcdArgs[15], "http://", "https://", 1)
		},
		"mixed listener":     func(p *Preview) { p.Members[2].EtcdArgs[7] = "https://0.0.0.0:2379" },
		"duplicate argument": func(p *Preview) { p.Members[1].EtcdArgs = append(p.Members[1].EtcdArgs, "--name", "dcs-b") },
		"extra argument":     func(p *Preview) { p.Members[2].EtcdArgs = append(p.Members[2].EtcdArgs, "--client-cert-auth=false") },
		"unknown writer":     func(p *Preview) { p.Writer = json.RawMessage(`{"untrusted-value":true}`) },
		"duplicate writer key": func(p *Preview) {
			p.Writer = bytes.Replace(p.Writer, []byte(`"static_resources":`), []byte(`"static_resources":{}, "static_resources":`), 1)
		},
		"invalid JSON": func(p *Preview) { p.Members[2].Patroni["injected"] = math.NaN() },
	} {
		t.Run(name, func(t *testing.T) {
			p := dcsPreview(t, "async", false)
			edit(p)
			if result, err := WithDCSTLS(p); result != nil || err == nil || strings.Contains(err.Error(), "untrusted-value") {
				t.Fatal("unsafe topology accepted or leaked")
			}
		})
	}
}
