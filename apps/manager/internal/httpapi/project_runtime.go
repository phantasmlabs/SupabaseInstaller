package httpapi

import "strings"

// The privileged guard keeps manifests, Pod credentials, UIDs and secrets on the host.
type runtimeReview struct {
	Phase        string   `json:"phase"`
	Members      []string `json:"members,omitempty"`
	Expires      int64    `json:"expires,omitempty"`
	Registered   bool     `json:"registered,omitempty"`
	Parked       bool     `json:"parked,omitempty"`
	Active       string   `json:"active,omitempty"`
	Candidate    string   `json:"candidate,omitempty"`
	TotalSeconds uint     `json:"totalSeconds,omitempty"`
	IdleSeconds  uint     `json:"idleSeconds,omitempty"`
}

func managedOperation(op string) bool {
	switch op {
	case "realtimeInspect", "realtimeRegister", "realtimePair", "realtimeSingle", "realtimeMaintenance",
		"realtimeResume", "realtimeRenew", "realtimeRepair", "realtimeRecover",
		"envoyInspect", "envoyStage", "envoyConfigure", "envoySwitch", "envoyRollback", "envoyRestore":
		return true
	}
	return false
}

func requiresRuntimeConfirmation(op string) bool {
	return op == "update" || op == "appsRollback" || op == "services" || op == "rollback" || op == "delete" || managedOperation(op)
}

func validEnvoyBudget(total, idle uint) bool {
	return total >= 410 && total <= 3600 && idle >= 160 && idle <= total
}

func (result lifecycleResult) validReview(req joinRequest) bool {
	if result.RealtimeMaintenance && req.Operation != "services" && req.Operation != "rollback" {
		return false
	}
	r := result.Review
	if !managedOperation(req.Operation) {
		return r == nil
	}
	if r == nil || len(result.Updates)+len(result.Previous) != 0 || result.Count > 1 ||
		(req.Action == "lifecycleApply" && result.Count != 1) ||
		(strings.HasSuffix(req.Operation, "Inspect") && result.Count != 0) {
		return false
	}
	if strings.HasPrefix(req.Operation, "realtime") {
		switch r.Phase {
		case "single", "paired", "maintenance", "closing", "draining", "stopping", "offline", "provisioning", "starting", "restoring", "opening":
		default:
			return false
		}
		if len(r.Members) > 2 || r.Expires < 0 || r.Expires > 253402300799 ||
			(r.Parked && r.Phase != "maintenance") || r.Active != "" || r.Candidate != "" || r.TotalSeconds != 0 || r.IdleSeconds != 0 {
			return false
		}
		for i, member := range r.Members {
			if len(member) > 253 || strings.ToLower(member) != member || (i > 0 && member <= r.Members[i-1]) {
				return false
			}
			for _, part := range strings.Split(member, ".") {
				if !aliyunDNSLabel.MatchString(part) {
					return false
				}
			}
		}
		return true
	}
	switch r.Phase {
	case "nginx", "staged", "envoy", "switching", "blocked", "reverted":
	default:
		return false
	}
	return len(r.Members) == 0 && r.Expires == 0 && !r.Registered && !r.Parked &&
		(r.Active == "nginx" || inventoryDigest.MatchString(r.Active)) &&
		(r.Candidate == "" || inventoryDigest.MatchString(r.Candidate)) && validEnvoyBudget(r.TotalSeconds, r.IdleSeconds)
}
