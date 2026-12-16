package haapp

import "fmt"

// GatewayConfig is exclusively for the private HTTP lab. Its two public
// probe paths expose upstream addresses to let the lab check every replica.
// The caller must run on an internal Docker network without port publishing.
func GatewayConfig() string {
	return fmt.Sprintf(`{
  "static_resources": {
    "listeners": [{
      "name": "lab_http",
      "address": {"socket_address":{"address":"0.0.0.0","port_value":8080}},
      "filter_chains": [{"filters": [{
        "name": "envoy.filters.network.http_connection_manager",
        "typed_config": {
          "@type": "type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager",
          "stat_prefix": "lab_http",
          "route_config": {
            "name": "lab",
            "virtual_hosts": [{
              "name": "probes",
              "domains": ["*"],
              "routes": [%s,%s]
            }]
          },
          "http_filters": [{
            "name": "envoy.filters.http.router",
            "typed_config": {"@type":"type.googleapis.com/envoy.extensions.filters.http.router.v3.Router"}
          }]
        }
      }]}]
    }],
    "clusters": [%s,%s]
  }
}`, gatewayRoute("rest", "/rest/", "/"), gatewayRoute("functions", "/functions/health", "/health"),
		gatewayCluster("rest", 3000, "/"), gatewayCluster("functions", 9000, "/health"))
}

func gatewayRoute(service, path, upstream string) string {
	return fmt.Sprintf(`{
  "match": {"path":%q,"headers":[{"name":":method","string_match":{"exact":"GET"}}]},
  "route": {"cluster":%q,"prefix_rewrite":%q,"timeout":"3s"},
  "response_headers_to_add": [{
    "header":{"key":"x-lab-upstream","value":"%%UPSTREAM_HOST%%"},
    "append_action":"OVERWRITE_IF_EXISTS_OR_ADD"
  }]
}`, path, service, upstream)
}

func gatewayCluster(service string, port int, path string) string {
	return fmt.Sprintf(`{
  "name": %q,
  "type": "STRICT_DNS",
  "dns_lookup_family": "V4_ONLY",
  "dns_refresh_rate": "1s",
  "dns_failure_refresh_rate": {"base_interval":"1s","max_interval":"2s"},
  "connect_timeout": "1s",
  "lb_policy": "ROUND_ROBIN",
  "common_lb_config": {"healthy_panic_threshold":{"value":0}},
  "close_connections_on_host_health_failure": true,
  "load_assignment": {
    "cluster_name": %q,
    "endpoints": [{"lb_endpoints":[{"endpoint":{"address":{"socket_address":{
      "address":%q,"port_value":%d
    }}}}]}]
  },
  "health_checks": [{
    "timeout":"1s","interval":"1s","no_traffic_interval":"1s",
    "healthy_threshold":1,"unhealthy_threshold":1,
    "reuse_connection":false,
    "http_health_check":{"path":%q,"expected_statuses":[{"start":200,"end":201}]}
  }]
}`, service, service, service, port, path)
}
