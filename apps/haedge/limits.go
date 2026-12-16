package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"supabase-manager/internal/haedge"
)

func edgeLimits(get func(string) string) (haedge.Limits, error) {
	var limits haedge.Limits
	var ms, projectInflight, projectSeat, projectRPS int
	for name, field := range map[string]*int{
		"HA_EDGE_PROJECT_MAX_INFLIGHT": &projectInflight,
		"HA_EDGE_PROJECT_MAX_PER_SEAT": &projectSeat,
		"HA_EDGE_PROJECT_MAX_RPS":      &projectRPS,
		"HA_EDGE_MAX_INFLIGHT":         &limits.MaxInflight,
		"HA_EDGE_MAX_PER_SEAT":         &limits.MaxPerSeat,
		"HA_EDGE_MAX_QUEUE":            &limits.MaxQueue,
		"HA_EDGE_QUEUE_TIMEOUT_MS":     &ms,
	} {
		raw := get(name)
		if raw == "" {
			continue
		}
		value, err := strconv.ParseUint(raw, 10, 31)
		if err != nil {
			return limits, fmt.Errorf("invalid %s", name)
		}
		*field = int(value)
	}
	if projectInflight > 0 || projectSeat > 0 || projectRPS > 0 {
		slot := get("HA_EDGE_PROJECT_SLOT")
		if slot != "single" && slot != "first" && slot != "second" {
			return limits, fmt.Errorf("project limits require a configured HA_EDGE_PROJECT_SLOT")
		}
		if projectRPS > haedge.MaxProjectRPS {
			return limits, fmt.Errorf("invalid HA_EDGE_PROJECT_MAX_RPS")
		}
		// Never turn a zero share into an unlimited quota on the other edge.
		if slot != "single" && (projectInflight == 1 || projectSeat == 1 || projectRPS == 1) {
			return limits, fmt.Errorf("dual Edge requires project limits of at least two")
		}
		share := func(local, total int) int {
			if total == 0 {
				return local
			}
			if slot == "first" {
				total = total/2 + total%2
			} else if slot == "second" {
				total /= 2
			}
			if local > 0 {
				return min(local, total)
			}
			return total
		}
		limits.MaxInflight = share(limits.MaxInflight, projectInflight)
		limits.MaxPerSeat = share(limits.MaxPerSeat, projectSeat)
		limits.MaxRPS = share(0, projectRPS)
	}
	limits.QueueTimeout = time.Duration(ms) * time.Millisecond
	if !limits.Valid() {
		return limits, fmt.Errorf("HA Edge queue requires positive queue size, timeout and a concurrency limit")
	}
	if raw := get("HA_EDGE_PROBE_SERVICES"); raw != "" {
		for _, name := range strings.Split(raw, ",") {
			switch name {
			case "auth":
				limits.ProbeAuth = true
			case "storage":
				limits.ProbeStorage = true
			default:
				return limits, fmt.Errorf("invalid HA_EDGE_PROBE_SERVICES")
			}
		}
	}
	return limits, nil
}
