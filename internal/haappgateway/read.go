package haappgateway

// Only explicitly opted-in GET and HEAD requests for a single relation
// qualify. RPCs and writes retain the default route without retries.
func readRoute() object {
	return object{
		"match": object{
			"safe_regex": object{"regex": "/rest/v1/[A-Za-z_][A-Za-z0-9_]*"},
			"headers": []object{
				{"name": ":method", "string_match": object{"safe_regex": object{"regex": "GET|HEAD"}}},
				{"name": "x-sbi-read-consistency", "string_match": object{"exact": "eventual"}},
				{"name": "x-http-method-override", "present_match": false},
			},
		},
		"route": object{
			"cluster": "rest-ro", "timeout": "30s",
			"regex_rewrite": object{"pattern": object{"regex": "^/rest/v1/"}, "substitution": "/"},
			// A standby may be promoted or paused after the last health check.
			// Retry once on a different priority, never on the same stale host.
			"retry_policy": object{
				"retry_on": "connect-failure,retriable-status-codes", "retriable_status_codes": []int{503}, "num_retries": 1,
				"retry_priority": object{"name": "envoy.retry_priorities.previous_priorities", "typed_config": object{
					"@type": "type.googleapis.com/envoy.extensions.retry.priority.previous_priorities.v3.PreviousPrioritiesConfig", "update_frequency": 1}},
			},
		},
	}
}

func readCluster(c object, readers, writers []object) object {
	assignment := c["load_assignment"].(object)
	assignment["endpoints"] = []object{{"lb_endpoints": readers}, {"priority": 1, "lb_endpoints": writers}}
	// At most three seats. A single healthy standby can take all read traffic.
	assignment["policy"] = object{"overprovisioning_factor": 400}
	return c
}
