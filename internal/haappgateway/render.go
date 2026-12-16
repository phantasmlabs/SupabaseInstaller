// Package haappgateway renders a private Envoy bootstrap for the application's
// own isolated network. There is no public listener, key authentication or TLS
// termination here. The caller must never publish this container's ports.
package haappgateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/nodeidentity"
)

const Port = 8080

var invalid = errors.New("invalid HA application gateway placement")
var operationID = regexp.MustCompile("^[0-9a-f]{32}$")

// Render accepts a nonempty subset of the running seats from a single
// deployment. Endpoint names are always derived from seat and replica number,
// never from externally supplied hostnames. Receipt order does not affect DNS
// order or the digest of the resulting JSON.
func Render(apps []contracts.HAApp) ([]byte, error) {
	return render(apps, false)
}

func render(apps []contracts.HAApp, managedDrain bool) ([]byte, error) {
	return renderBootstrap(apps, managedDrain, noReaders, cluster)
}

func renderLegacy(apps []contracts.HAApp, managedDrain bool) ([]byte, error) {
	return renderBootstrap(apps, managedDrain, noReaders, legacyCluster)
}

// RenderWithReaders enables explicit eventual consistency for table reads.
func RenderWithReaders(apps []contracts.HAApp) ([]byte, error) {
	return renderWithReaders(apps, false)
}

func renderWithReaders(apps []contracts.HAApp, managedDrain bool) ([]byte, error) {
	return renderBootstrap(apps, managedDrain, adaptiveReaders, cluster)
}

func renderBurstReaders(apps []contracts.HAApp, drain bool) ([]byte, error) {
	return renderBootstrap(apps, drain, burstReaders, cluster)
}

func previousReaders(apps []contracts.HAApp, drain bool) ([]byte, error) {
	return renderBootstrap(apps, drain, staticReaders, previousCluster)
}

func priorStaticReaders(apps []contracts.HAApp, drain bool) ([]byte, error) {
	return renderBootstrap(apps, drain, staticReaders, cluster)
}

type readMode uint8

const (
	noReaders readMode = iota
	staticReaders
	adaptiveReaders
	burstReaders
)

func renderBootstrap(apps []contracts.HAApp, managedDrain bool, readers readMode, makeCluster func(string, string, []object) object) ([]byte, error) {
	if len(apps) == 0 || len(apps) > 3 {
		return nil, invalid
	}
	first := apps[0]
	if !contracts.ValidPGSystemID(first.SystemID) || !nodeidentity.ValidFingerprint(first.ManifestSHA256) {
		return nil, invalid
	}
	ids, nodes := map[string]bool{}, map[string]bool{}
	for _, id := range []string{first.PrimaryID, first.SeedID, first.DCSID, first.WorkspaceID, first.ServerID} {
		if !operationID.MatchString(id) || ids[id] {
			return nil, invalid
		}
		ids[id] = true
	}
	var seats [3]contracts.HAApp
	for _, a := range apps {
		if a.Auth < 0 || a.Auth > 100 || a.Storage < 0 || a.Storage > 100 || a.ServerID != first.ServerID || a.PrimaryID != first.PrimaryID || a.SeedID != first.SeedID ||
			a.DCSID != first.DCSID || a.WorkspaceID != first.WorkspaceID || a.SystemID != first.SystemID ||
			a.ManifestSHA256 != first.ManifestSHA256 || a.State != "running" ||
			!operationID.MatchString(a.ID) || ids[a.ID] || nodes[a.NodeID] ||
			!nodeidentity.ValidName(a.NodeID) || a.NodeID == contracts.LocalNodeID ||
			(a.Seat != "A" && a.Seat != "B" && a.Seat != "C") ||
			a.Rest < 1 || a.Rest > 100 || a.Functions < 1 || a.Functions > 100 {
			return nil, invalid
		}
		index := a.Seat[0] - 'A'
		if seats[index].ID != "" {
			return nil, invalid
		}
		ids[a.ID], nodes[a.NodeID], seats[index] = true, true, a
	}
	var rest, functions, auth, storage []object
	for _, a := range seats {
		auth = appendReplicas(auth, "auth", a.Seat, a.Auth, 9999)
		storage = appendReplicas(storage, "storage", a.Seat, a.Storage, 5000)
		rest = appendReplicas(rest, "rest", a.Seat, a.Rest, 3000)
		functions = appendReplicas(functions, "functions", a.Seat, a.Functions, 9000)
	}
	routes := []object{route("rest"), route("functions")}
	clusters := []object{makeCluster("rest", "/", rest), makeCluster("functions", "/health", functions)}
	if len(auth) > 0 {
		routes = append(routes, route("auth"))
		clusters = append(clusters, makeCluster("auth", "/health", auth))
	}
	if len(storage) > 0 {
		routes = append(routes, route("storage"))
		clusters = append(clusters, makeCluster("storage", "/status", storage))
	}
	if readers != noReaders {
		var replicas []object
		for _, a := range seats {
			if a.ID != "" {
				replicas = appendReplicas(replicas, "rest-ro", a.Seat, 1, 3000)
			}
		}
		routes = append([]object{readRoute()}, routes...)
		const probe = "/rpc/sbi_replica_health"
		var ro object
		if readers == burstReaders {
			ro = boundedCluster("rest-ro", probe, replicas, readers.budget())
		} else {
			ro = makeCluster("rest-ro", probe, replicas)
		}
		clusters = append(clusters, readCluster(ro, replicas, rest))
	}
	host := object{
		"name": "private_apps", "domains": []string{"*"},
		"routes": routes,
	}
	manager := object{
		"@type":       "type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager",
		"stat_prefix": "private_http", "use_remote_address": true,
		"normalize_path": true, "path_with_escaped_slashes_action": "REJECT_REQUEST",
		"route_config": object{"name": "private_http", "virtual_hosts": []object{host}},
		"http_filters": []object{{
			"name":         "envoy.filters.http.router",
			"typed_config": object{"@type": "type.googleapis.com/envoy.extensions.filters.http.router.v3.Router"},
		}},
	}
	if readers == adaptiveReaders || readers == burstReaders {
		readers.budget().addReadAdmission(manager, routes, len(apps))
	}
	filter := object{"name": "envoy.filters.network.http_connection_manager", "typed_config": manager}
	listener := object{
		"name": "private_http", "address": address("0.0.0.0", Port),
		"filter_chains": []object{{"filters": []object{filter}}},
	}
	root := object{"static_resources": object{
		"listeners": []object{listener},
		"clusters":  clusters,
	}}
	if managedDrain {
		// The downloadable bootstrap and existing containers have no admin
		// listener. Only the managed runtime calls this loopback-only endpoint.
		root["admin"] = object{"address": address("127.0.0.1", 9901)}
		manager["common_http_protocol_options"] = object{"idle_timeout": "15s"}
	}
	return json.Marshal(root)
}

type object = map[string]any

func route(service string) object {
	return object{
		"match": object{"prefix": "/" + service + "/v1/"},
		"route": object{"cluster": service, "prefix_rewrite": "/", "timeout": "30s"},
	}
}

func address(host string, port int) object {
	return object{"socket_address": object{"address": host, "port_value": port}}
}

func appendReplicas(out []object, service, seat string, n, port int) []object {
	for i := 1; i <= n; i++ {
		host := fmt.Sprintf("%s-%s-%d", service, strings.ToLower(seat), i)
		out = append(out, object{"endpoint": object{"address": address(host, port)}})
	}
	return out
}

func legacyCluster(name, probe string, endpoints []object) object {
	return object{
		"name": name, "type": "STRICT_DNS", "dns_lookup_family": "V4_ONLY",
		"dns_refresh_rate": "1s", "dns_failure_refresh_rate": object{"base_interval": "1s", "max_interval": "2s"},
		"connect_timeout": "1s", "lb_policy": "ROUND_ROBIN",
		// If every replica is down, fail closed instead of falling back to
		// the unhealthy set via Envoy's default panic mode.
		"common_lb_config":                         object{"healthy_panic_threshold": object{"value": 0}},
		"close_connections_on_host_health_failure": true,
		"load_assignment":                          object{"cluster_name": name, "endpoints": []object{{"lb_endpoints": endpoints}}},
		"health_checks": []object{{
			"timeout": "1s", "interval": "1s", "no_traffic_interval": "1s",
			"healthy_threshold": 1, "unhealthy_threshold": 1, "reuse_connection": false,
			"http_health_check": object{"path": probe, "expected_statuses": []object{{"start": 200, "end": 201}}},
		}},
	}
}
