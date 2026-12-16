package haappgateway

// A budget is per configured seat on one Envoy. Pending includes streams
// waiting on a particular upstream, even if other upstreams have capacity.
type readBudget struct {
	active, pending, floor, ceiling int
}

func (mode readMode) budget() readBudget {
	if mode == burstReaders {
		// Leave queue headroom for uneven per-host connection reuse.
		// Adaptive admission caps aggregate streams below active + pending.
		return readBudget{active: 40, pending: 24, floor: 43, ceiling: 56}
	}
	return readBudget{active: 20, pending: 8, floor: 22, ceiling: 28}
}

// Each Envoy has its own budgets. Bound both active HTTP/1 connections and
// outstanding requests, and allow only a short queue while connections open.
// Saturation returns a local 503. No writes are replayed. Capacity returns
// immediately as requests finish, independent of the upstream health checks.
func cluster(name, probe string, endpoints []object) object {
	return boundedCluster(name, probe, endpoints, adaptiveReaders.budget())
}

func previousCluster(name, probe string, endpoints []object) object {
	return boundedCluster(name, probe, endpoints, readBudget{})
}

func boundedCluster(name, probe string, endpoints []object, reads readBudget) object {
	c := legacyCluster(name, probe, endpoints)
	if name != "rest" && name != "rest-ro" {
		return c
	}
	replicas := max(1, min(len(endpoints), 3))
	retries := 0
	if name == "rest-ro" {
		// Only safe reads may retry a replica rejection on the writer.
		retries = replicas
	}
	active, pending := 12*replicas, 4*replicas
	if name == "rest-ro" && reads.active > 0 {
		// Equal-weight least request avoids piling up work on a slower
		// standby. The fallback shares this budget, never the write retry policy.
		c["lb_policy"] = "LEAST_REQUEST"
		active, pending = reads.active*replicas, reads.pending*replicas
	}
	var thresholds []object
	for _, priority := range []string{"DEFAULT", "HIGH"} {
		thresholds = append(thresholds, object{
			"priority": priority, "max_connections": active,
			"max_requests": active, "max_pending_requests": pending,
			"max_retries": retries,
		})
	}
	c["circuit_breakers"] = object{"thresholds": thresholds}
	return c
}

const adaptiveFilter = "envoy.filters.http.adaptive_concurrency"

// The controller counts streams including those waiting for connections.
// Never share its RTT samples or admission budget with writes or other APIs.
// During RTT recalibration keep some headroom above active requests.
// Upstream breakers still bound connections independently of this filter.
func (limit readBudget) addReadAdmission(manager object, routes []object, seats int) {
	for _, r := range routes {
		if r["route"].(object)["cluster"] != "rest-ro" {
			r["typed_per_filter_config"] = object{adaptiveFilter: object{
				"@type": "type.googleapis.com/envoy.config.route.v3.FilterConfig", "disabled": true,
			}}
		}
	}
	filter := object{
		"name": adaptiveFilter,
		"typed_config": object{
			"@type": "type.googleapis.com/envoy.extensions.filters.http.adaptive_concurrency.v3.AdaptiveConcurrency",
			"gradient_controller_config": object{
				"sample_aggregate_percentile": object{"value": 90},
				"concurrency_limit_params": object{
					"max_concurrency_limit": limit.ceiling * seats, "concurrency_update_interval": "0.5s",
				},
				"min_rtt_calc_params": object{
					"interval": "30s", "request_count": 100, "jitter": object{"value": 20},
					"min_concurrency": limit.floor * seats, "buffer": object{"value": 50},
				},
			},
		},
	}
	manager["http_filters"] = append([]object{filter}, manager["http_filters"].([]object)...)
}
