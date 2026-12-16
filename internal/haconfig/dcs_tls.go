package haconfig

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"strings"
)

var errDCSPreview = errors.New("DCS TLS requires an unmodified three-member database preview")

// WithDCSTLS derives a private etcd transport configuration without changing
// the preview that was originally verified and hashed. Each container must
// supply its own certificates and keys at the indicated paths.
func WithDCSTLS(p *Preview) (*Preview, error) {
	return withDCSTLS(p, "/opt/lab/tls/")
}

// WorkspaceTLS selects a fixed in-container mount, independent of the
// Agent root and of the certificate operation that will supply it.
func WorkspaceTLS(p *Preview) (*Preview, error) {
	return withDCSTLS(p, "/run/supabase-ha/tls/")
}

func withDCSTLS(p *Preview, dir string) (*Preview, error) {
	if p == nil {
		return nil, errDCSPreview
	}
	var seats [3]Placement
	for i, m := range p.Members {
		seats[i] = Placement{NodeID: m.NodeID, WriterPort: m.WriterPort}
	}
	// Decode only the renderer input here. A JSON round trip changes int
	// values inside Patroni's maps to float64; never truncate a fractional limit.
	pg, _ := p.Members[0].Patroni["postgresql"].(map[string]any)
	params, _ := pg["parameters"].(map[string]any)
	raw, err := json.Marshal(params["max_connections"])
	var limit int
	if err != nil || json.Unmarshal(raw, &limit) != nil {
		return nil, errDCSPreview
	}
	out, err := Render(p.Scope, p.Replication, limit, p.Members[0].Initialization == "restore", seats)
	if err != nil || !samePreview(p, out) {
		return nil, errDCSPreview
	}

	// Only rewrite our own freshly rendered values. No supplied arguments,
	// hooks or maps are copied into the executable configuration.
	for i := range out.Members {
		m := &out.Members[i]
		for j := range m.EtcdArgs {
			m.EtcdArgs[j] = strings.ReplaceAll(m.EtcdArgs[j], "http://", "https://")
		}
		m.EtcdArgs = append(m.EtcdArgs,
			"--cert-file", dir+"server.crt", "--key-file", dir+"server.key",
			"--trusted-ca-file", dir+"client-ca.crt", "--client-cert-auth=true",
			// The embedded gateway also dials this listener as a client.
			"--client-cert-file", dir+"gateway.crt", "--client-key-file", dir+"gateway.key",
			"--peer-cert-file", dir+"peer.crt", "--peer-key-file", dir+"peer.key",
			"--peer-trusted-ca-file", dir+"peer-ca.crt", "--peer-client-cert-auth=true",
		)
		etcd := m.Patroni["etcd3"].(map[string]any)
		etcd["protocol"] = "https"
		etcd["cacert"] = dir + "server-ca.crt"
		etcd["cert"] = dir + "client.crt"
		etcd["key"] = dir + "client.key"
	}
	return out, nil
}

// Compare the entire wire document, including embedded raw Envoy JSON.
// Canonicalization permits formatting and object-key order changes while
// rejecting duplicate keys and preserving the meaning of ordered arguments.
func samePreview(a, b *Preview) bool {
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	if err != nil {
		return false
	}
	x, y := jsontext.Value(left), jsontext.Value(right)
	return x.Canonicalize() == nil && y.Canonicalize() == nil && bytes.Equal(x, y)
}
