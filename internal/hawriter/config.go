// Package hawriter manages an Envoy TCP listener in a single isolated
// database network. Only the workspace renderer supplies the base config.
package hawriter

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strings"
)

const caPath = "/etc/pg-ca.crt"

var unavailable = errors.New("HA writer unavailable")

type object = map[string]any

// Preserve the workspace's TCP listener and fail-closed balancing policy.
// Only /primary health checks use Envoy-side TLS. PostgreSQL negotiates
// TLS end-to-end with its client, including the initial SSLRequest packet.
func routeConfig(raw []byte, gates [3]netip.AddrPort) (string, error) {
	var doc struct {
		Static struct {
			Listeners json.RawMessage `json:"listeners"`
			Clusters  []object        `json:"clusters"`
		} `json:"static_resources"`
		Admin object `json:"admin"`
	}
	if json.Unmarshal(raw, &doc) != nil || len(doc.Static.Clusters) != 1 {
		return "", unavailable
	}
	cluster := doc.Static.Clusters[0]
	checks, _ := cluster["health_checks"].([]any)
	if len(checks) != 1 {
		return "", unavailable
	}
	check, _ := checks[0].(object)
	if check == nil {
		return "", unavailable
	}
	doc.Admin = object{"address": object{"socket_address": object{"address": "127.0.0.1", "port_value": 9901}}}
	if gates != ([3]netip.AddrPort{}) {
		// A standby can still accept TCP and immediately close it. Require a
		// PostgreSQL SSLRequest 'S' response through the very same gated port.
		// Never send credentials, start a transaction or reuse the probe session.
		endpoints := make([]object, 0, len(gates))
		for i, gate := range gates {
			endpoints = append(endpoints, object{"endpoint": object{"hostname": "pg-" + string(rune('a'+i)),
				"address": object{"socket_address": object{"address": gate.Addr().String(), "port_value": gate.Port()}}}})
		}
		doc.Static.Clusters[0] = object{
			"name": "primary", "type": "STATIC", "connect_timeout": "1s",
			"common_lb_config":                         object{"healthy_panic_threshold": object{"value": 0}, "update_merge_window": "0s"},
			"close_connections_on_host_health_failure": true,
			"load_assignment":                          object{"cluster_name": "primary", "endpoints": []object{{"lb_endpoints": endpoints}}},
			"health_checks": []object{{"timeout": "1s", "interval": "1s", "no_traffic_interval": "1s", "reuse_connection": false,
				"healthy_threshold": 1, "unhealthy_threshold": 1,
				"tcp_health_check": object{"send": object{"text": "0000000804d2162f"}, "receive": []object{{"text": "53"}}}}},
		}
		data, err := json.Marshal(doc)
		return string(data), err
	}
	check["transport_socket_match_criteria"] = object{"probe": true}
	check["no_traffic_interval"] = "1s"
	check["reuse_connection"] = false
	tls := object{
		"@type":                   "type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.UpstreamTlsContext",
		"auto_host_sni":           true,
		"auto_sni_san_validation": true,
		"common_tls_context":      object{"validation_context": object{"trusted_ca": object{"filename": caPath}}},
	}
	cluster["transport_socket_matches"] = []object{{
		"name":             "patroni",
		"match":            object{"probe": true},
		"transport_socket": object{"name": "envoy.transport_sockets.tls", "typed_config": tls},
	}}
	data, err := json.Marshal(doc)
	return string(data), err
}

// Envoy admin is available only via loopback inside this container. Query a
// fixed path without DNS or caller-controlled shell input.
const stats = `set -eu
exec 3<>/dev/tcp/127.0.0.1/9901
printf 'GET /clusters?format=json HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n' >&3
exec /usr/bin/cat <&3`

func healthy(raw []byte, leader string) bool {
	if len(raw) > 64<<10 || leader != "A" && leader != "B" && leader != "C" {
		return false
	}
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(raw)), nil)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 {
		return false
	}
	var result struct {
		Clusters []struct {
			Name  string
			Hosts []struct {
				Hostname string
				Health   struct {
					Failed bool   `json:"failed_active_health_check"`
					State  string `json:"eds_health_status"`
				} `json:"health_status"`
			} `json:"host_statuses"`
		} `json:"cluster_statuses"`
	}
	if json.Unmarshal(body, &result) != nil || len(result.Clusters) != 1 || result.Clusters[0].Name != "primary" || len(result.Clusters[0].Hosts) != 3 {
		return false
	}
	target := "pg-" + strings.ToLower(leader)
	seen := map[string]bool{}
	for _, h := range result.Clusters[0].Hosts {
		if seen[h.Hostname] || h.Hostname != "pg-a" && h.Hostname != "pg-b" && h.Hostname != "pg-c" {
			return false
		}
		if h.Health.State != "HEALTHY" || h.Health.Failed == (h.Hostname == target) {
			return false
		}
		seen[h.Hostname] = true
	}
	return true
}
