package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type haTarget struct {
	Role        string `json:"role"`
	Host        string `json:"host"`
	Port        uint16 `json:"port"`
	User        string `json:"user"`
	Fingerprint string `json:"fingerprint"`
}

type haCredential struct {
	haTarget
	PrivateKey string `json:"privateKey"`
}

type haPlan struct {
	Targets  []haTarget `json:"targets"`
	Approval string     `json:"approval"`
	Expires  int64      `json:"expires"`
}

func (t *haCredential) UnmarshalJSON(data []byte) error {
	fields := map[string]any{"role": &t.Role, "host": &t.Host, "port": &t.Port, "user": &t.User, "fingerprint": &t.Fingerprint, "privateKey": &t.PrivateKey}
	if !decodeJoinFields(bytes.NewReader(data), fields) || len(fields) != 0 || !validJoinKey(t.PrivateKey) {
		return errors.New("invalid HA target")
	}
	return nil
}

func validJoinKey(key string) bool {
	return len(key) > 64 && len(key) < 32768 && strings.HasPrefix(key, "-----BEGIN ") && strings.Contains(key, "PRIVATE KEY-----")
}

func validHATargets(targets []haTarget) bool {
	if len(targets) < 1 || len(targets) > 2 || targets[len(targets)-1].Role != "witness" {
		return false
	}
	if len(targets) == 2 && (targets[0].Role != "mixed" || targets[0].Host == targets[1].Host || targets[0].Fingerprint == targets[1].Fingerprint) {
		return false
	}
	for _, t := range targets {
		ip, err := netip.ParseAddr(t.Host)
		if err != nil || !ip.Is4() || !ip.IsPrivate() || t.Port == 0 || t.User != "root" || !sshFingerprint.MatchString(t.Fingerprint) {
			return false
		}
	}
	return true
}

type joinRequest struct {
	// Private socket fields. Never accept these in readJoinRequest.
	ControlProtocol int            `json:"controlProtocol,omitempty"`
	ControlRelease  string         `json:"controlRelease,omitempty"`
	AdminPassword   string         `json:"-"`
	EnvoyTotal      *uint          `json:"envoyTotal,omitempty"`
	EnvoyIdle       *uint          `json:"envoyIdle,omitempty"`
	RestRPS         *uint          `json:"restRps,omitempty"`
	FunctionsActive *uint          `json:"functionsActive,omitempty"`
	Operation       string         `json:"operation,omitempty"`
	Confirmation    string         `json:"confirmation,omitempty"`
	Targets         []haCredential `json:"targets,omitempty"`
	Role            string         `json:"role,omitempty"`
	Template        string         `json:"template,omitempty"`
	UpWindows       *uint          `json:"upWindows,omitempty"`
	DownWindows     *uint          `json:"downWindows,omitempty"`
	Cooldown        *uint          `json:"cooldown,omitempty"`
	Enabled         *bool          `json:"enabled,omitempty"`
	MinReplicas     *uint          `json:"minReplicas,omitempty"`
	MaxReplicas     *uint          `json:"maxReplicas,omitempty"`
	CpuPercent      *uint          `json:"cpuPercent,omitempty"`
	MaxWorkers      *uint          `json:"maxWorkers,omitempty"`
	BudgetCents     *uint          `json:"budgetCents,omitempty"`

	Node        string `json:"node,omitempty"`
	UID         string `json:"uid,omitempty"`
	Action      string `json:"action"`
	Provider    string `json:"provider,omitempty"`
	Host        string `json:"host,omitempty"`
	Port        uint16 `json:"port,omitempty"`
	User        string `json:"user,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Approval    string `json:"approval,omitempty"`
	PrivateKey  string `json:"privateKey,omitempty"`
}
type joinPlan struct {
	Role        string `json:"role,omitempty"`
	Provider    string `json:"provider"`
	Host        string `json:"host,omitempty"`
	Port        uint16 `json:"port,omitempty"`
	User        string `json:"user,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Approval    string `json:"approval"`
	Expires     int64  `json:"expires"`
}
type scalingPolicy struct {
	RestRPS         *uint  `json:"restRps,omitempty"`
	FunctionsActive *uint  `json:"functionsActive,omitempty"`
	Enabled         bool   `json:"enabled"`
	MinReplicas     uint   `json:"minReplicas"`
	MaxReplicas     uint   `json:"maxReplicas"`
	CpuPercent      uint   `json:"cpuPercent"`
	MaxWorkers      uint   `json:"maxWorkers"`
	BudgetCents     uint   `json:"budgetCents"`
	Approval        string `json:"approval,omitempty"`
	Expires         int64  `json:"expires,omitempty"`
}
type essPolicy struct {
	Enabled     bool   `json:"enabled"`
	Template    string `json:"template"`
	MaxWorkers  uint   `json:"maxWorkers"`
	BudgetCents uint   `json:"budgetCents"`
	UpWindows   uint   `json:"upWindows"`
	DownWindows uint   `json:"downWindows"`
	Cooldown    uint   `json:"cooldown"`
	Approval    string `json:"approval,omitempty"`
	Expires     int64  `json:"expires,omitempty"`
}
type essState struct {
	Configured      bool       `json:"configured"`
	EstimatedCents  uint       `json:"estimatedCents"`
	NextReservation uint       `json:"nextReservation"`
	Policy          essPolicy  `json:"policy"`
	Preview         *essPolicy `json:"preview,omitempty"`
	Region          string     `json:"region"`
	Workers         uint       `json:"workers"`
	Ceiling         uint       `json:"ceiling"`
	MonthlyCeiling  uint       `json:"monthlyCeiling"`
	Reserved        uint       `json:"reserved"`
	Pending         string     `json:"pending"`
	Templates       []struct {
		Label           string `json:"label"`
		InstanceType    string `json:"instanceType"`
		HourlyCents     uint   `json:"hourlyCents"`
		NextReservation uint   `json:"nextReservation"`
	} `json:"templates"`
}
type entryStatus struct {
	CacheTable string `json:"cacheTable,omitempty"`
	Managed    bool   `json:"managed,omitempty"`
	VIP        string `json:"vip,omitempty"`
	VIPMode    string `json:"vipMode,omitempty"`
	Holder     string `json:"holder,omitempty"`
	Phase      string `json:"phase"`
	Address    string `json:"address,omitempty"`
	Message    string `json:"message,omitempty"`
}

type starterStatus struct {
	Entry        *entryStatus `json:"entry,omitempty"`
	WitnessFirst bool         `json:"witnessFirst,omitempty"`
	Phase        string       `json:"phase"`
	Primary      string       `json:"primary,omitempty"`
	Standby      string       `json:"standby,omitempty"`
	Witness      string       `json:"witness,omitempty"`
	Synchronous  bool         `json:"synchronous"`
	Automatic    bool         `json:"automatic"`
	Available    bool         `json:"available"`
	Message      string       `json:"message,omitempty"`
}
type lifecycleResult struct {
	PairBlocked         string            `json:"pairBlocked,omitempty"`
	IdleCDCBlocked      string            `json:"idleCDCBlocked,omitempty"`
	Review              *runtimeReview    `json:"review,omitempty"`
	RealtimeMaintenance bool              `json:"realtimeMaintenance,omitempty"`
	Compensation        string            `json:"compensation,omitempty"`
	Previous            map[string]string `json:"previous,omitempty"`
	Operation           string            `json:"operation"`
	Approval            string            `json:"approval,omitempty"`
	Count               uint              `json:"count"`
	Updates             map[string]string `json:"updates,omitempty"`
}

// Health observations are display-only. They are never accepted as request fields.
type clusterHealth struct {
	ExternalCertificateDays *int            `json:"externalCertificateDays,omitempty"`
	Heartbeat               int64           `json:"heartbeat,omitempty"`
	Operations              *liveOperations `json:"operations,omitempty"`
	InventoryUnavailable    bool            `json:"inventoryUnavailable,omitempty"`
	Alerts                  []string        `json:"alerts,omitempty"`
	At                      int64           `json:"at"`
	Blocked                 string          `json:"blocked,omitempty"`
	Quorum                  string          `json:"quorum,omitempty"`
	Voters                  uint            `json:"voters,omitempty"`
	Controller              string          `json:"controller,omitempty"`
	Holder                  string          `json:"holder,omitempty"`
	Term                    uint64          `json:"term,omitempty"`
	Writer                  string          `json:"writer,omitempty"`
	Sync                    *uint           `json:"sync,omitempty"`
	Expected                *uint           `json:"expected,omitempty"`
	Gateway                 string          `json:"gateway,omitempty"`
	External                string          `json:"external,omitempty"`
	ExternalAt              int64           `json:"externalAt,omitempty"`
}

func (s joinState) validHealth() bool {
	h := s.Health
	if h == nil {
		return true
	}
	known := func(name string) bool {
		count := 0
		for _, n := range s.Nodes {
			if n.Name == name {
				count++
			}
		}
		return count == 1 && name != "" && len(name) <= 253 && safeAliyunMessage(name)
	}
	oneOf := func(v, choices string) bool {
		return v == "" || (!strings.Contains(v, " ") && strings.Contains(" "+choices+" ", " "+v+" "))
	}
	elected := h.Controller == "recorded" || h.Controller == "busy"
	return h.validOperations(known) && h.At > 0 &&
		(h.ExternalCertificateDays == nil || *h.ExternalCertificateDays >= -1 && *h.ExternalCertificateDays <= 3650 && h.ExternalAt > 0 && h.At-h.ExternalAt <= 60 && h.ExternalAt <= h.At+2 && (h.External == "ready" || h.External == "failed")) &&
		oneOf(h.Blocked, "identity quorum controller writer sync gateway external") &&
		oneOf(h.Quorum, "ready unknown failed") && oneOf(h.Controller, "disabled unknown vacant recorded busy") &&
		oneOf(h.Gateway, "absent starting ready degraded") && oneOf(h.External, "ready failed stale unknown") &&
		((elected && known(h.Holder) && h.Term > 0) || (!elected && h.Holder == "" && h.Term == 0)) &&
		(h.Writer == "" || known(h.Writer)) && (h.Expected == nil || *h.Expected <= 2) &&
		(h.Sync == nil || (h.Expected != nil && *h.Sync <= *h.Expected && h.Writer != "")) &&
		(h.Blocked != "" || (h.Quorum != "" && h.Controller != "" && h.Sync != nil && h.Gateway != "" && h.External != ""))
}

// ProjectControl is emitted only after the project server and node guard agree.
// An older installation can still report inventory without this handshake.
type ProjectControl struct {
	Protocol int      `json:"protocol"`
	Release  string   `json:"release"`
	Features []string `json:"features"`
}

func (c *ProjectControl) Matches(pin string) bool {
	return c != nil && c.Protocol == 1 && aliyunApproval.MatchString(c.Release) &&
		(pin == "" || c.Release == pin) && slices.Equal(c.Features, []string{"lifecycle", "releases", "realtime", "envoy"})
}

type joinState struct {
	Control      *ProjectControl  `json:"control,omitempty"`
	ReadOnly     bool             `json:"readOnly,omitempty"`
	Health       *clusterHealth   `json:"health,omitempty"`
	RuntimeState string           `json:"runtimeState,omitempty"`
	Lifecycle    *lifecycleResult `json:"lifecycle,omitempty"`
	HAPlan       *haPlan          `json:"haPlan,omitempty"`
	HAStage      string           `json:"haStage,omitempty"`
	Starter      *starterStatus   `json:"starter,omitempty"`
	ESS          *essState        `json:"ess,omitempty"`
	Policy       *scalingPolicy   `json:"policy,omitempty"`
	Preview      *scalingPolicy   `json:"preview,omitempty"`
	Cluster      string           `json:"cluster"`
	Busy         bool             `json:"busy"`
	SSH          bool             `json:"ssh"`
	Aliyun       bool             `json:"aliyun"`
	ResumeUID    string           `json:"resumeUID,omitempty"`
	Progress     string           `json:"progress,omitempty"`
	Phase        string           `json:"phase"`
	Error        string           `json:"error,omitempty"`
	Fingerprint  string           `json:"fingerprint,omitempty"`
	Plan         *joinPlan        `json:"plan,omitempty"`
	Nodes        []struct {
		Role        string `json:"role,omitempty"`
		UID         string `json:"uid,omitempty"`
		Drainable   bool   `json:"drainable,omitempty"`
		Removable   bool   `json:"removable,omitempty"`
		Control     bool   `json:"control"`
		Schedulable bool   `json:"schedulable"`
		Name        string `json:"name"`
		IP          string `json:"ip"`
		Ready       bool   `json:"ready"`
		Workloads   *[]struct {
			Role    string `json:"role"`
			Running uint   `json:"running"`
			Ready   uint   `json:"ready"`
		} `json:"workloads,omitempty"`
	} `json:"nodes"`
}

func decodeJoinFields(r io.Reader, fields map[string]any) bool {
	d := json.NewDecoder(r)
	if tok, e := d.Token(); e != nil || tok != json.Delim('{') {
		return false
	}
	for d.More() {
		t, e := d.Token()
		k, ok := t.(string)
		if e != nil || !ok || fields[k] == nil || d.Decode(fields[k]) != nil {
			return false
		}
		delete(fields, k)
	}
	if t, e := d.Token(); e != nil || t != json.Delim('}') || d.Decode(new(any)) != io.EOF {
		return false
	}
	return true
}

func readJoinRequest(r io.Reader, c *joinRequest) bool {
	fields := map[string]any{
		"envoyTotal": &c.EnvoyTotal, "envoyIdle": &c.EnvoyIdle,
		"adminPassword": &c.AdminPassword, "restRps": &c.RestRPS, "functionsActive": &c.FunctionsActive,
		"operation": &c.Operation, "confirmation": &c.Confirmation, "targets": &c.Targets, "role": &c.Role,
		"template": &c.Template, "upWindows": &c.UpWindows, "downWindows": &c.DownWindows, "cooldown": &c.Cooldown,
		"node": &c.Node, "uid": &c.UID, "enabled": &c.Enabled, "minReplicas": &c.MinReplicas, "maxReplicas": &c.MaxReplicas, "cpuPercent": &c.CpuPercent, "maxWorkers": &c.MaxWorkers, "budgetCents": &c.BudgetCents, "action": &c.Action, "provider": &c.Provider, "host": &c.Host, "port": &c.Port, "user": &c.User, "fingerprint": &c.Fingerprint, "approval": &c.Approval, "privateKey": &c.PrivateKey}
	total := len(fields)
	if !decodeJoinFields(r, fields) {
		return false
	}
	key := validJoinKey(c.PrivateKey)
	ip, e := netip.ParseAddr(c.Host)
	target := e == nil && ip.Is4() && ip.IsPrivate() && c.Port > 0
	used := total - len(fields)
	_, noTotal := fields["envoyTotal"]
	_, noIdle := fields["envoyIdle"]
	if !noTotal || !noIdle {
		if c.Action != "lifecyclePlan" || c.Operation != "envoyConfigure" || c.EnvoyTotal == nil || c.EnvoyIdle == nil ||
			!validEnvoyBudget(*c.EnvoyTotal, *c.EnvoyIdle) {
			return false
		}
		used -= 2
	}
	if _, missing := fields["adminPassword"]; !missing {
		if c.Action != "lifecycleApply" || len(c.AdminPassword) > 1024 {
			return false
		}
		used--
	}
	for k, v := range map[string]*uint{"restRps": c.RestRPS, "functionsActive": c.FunctionsActive} {
		if _, missing := fields[k]; !missing {
			if c.Action != "scalingPlan" || v == nil || *v < 1 || *v > 100000 {
				return false
			}
			used--
		}
	}
	pinned := len(c.Node) > 0 && len(c.Node) <= 253 && len(c.UID) > 0 && len(c.UID) <= 64 && e == nil && ip.Is4() && ip.IsPrivate()
	for _, label := range strings.Split(c.Node, ".") {
		pinned = pinned && aliyunDNSLabel.MatchString(label)
	}
	if _, absent := fields["role"]; !absent {
		if c.Action != "plan" || (c.Role != "worker" && c.Role != "standby" && c.Role != "mixed" && c.Role != "witness") {
			return false
		}
		used--
	}
	switch c.Action {
	case "haPlan", "haApply":
		targets := make([]haTarget, len(c.Targets))
		for i, t := range c.Targets {
			targets[i] = t.haTarget
		}
		return validHATargets(targets) && ((c.Action == "haPlan" && used == 2) || (c.Action == "haApply" && used == 3 && aliyunApproval.MatchString(c.Approval)))
	case "entryDeploy":
		return used == 2 && aliyunDNSLabel.MatchString(c.UID)
	case "drainFingerprint":
		return used == 5 && pinned && target
	case "drain":
		return used == 8 && pinned && target && key && sshLogin.MatchString(c.User) && sshFingerprint.MatchString(c.Fingerprint)
	case "forgetReleased", "drainFinish":
		return used == 4 && pinned
	case "essPlan":
		return used == 8 && c.Enabled != nil && (c.Template == "default" || aliyunType.MatchString(c.Template)) && c.MaxWorkers != nil && *c.MaxWorkers >= 1 && *c.MaxWorkers <= 99 &&
			c.BudgetCents != nil && *c.BudgetCents <= 9007199254740991 && c.UpWindows != nil && *c.UpWindows >= 1 && *c.UpWindows <= 60 &&
			c.DownWindows != nil && *c.DownWindows >= 1 && *c.DownWindows <= 120 && c.Cooldown != nil && *c.Cooldown <= 3600
	case "lifecyclePlan", "lifecycleApply":
		switch c.Operation {
		case "start", "stop", "restart", "update", "appsRollback", "services", "rollback", "clean", "delete", "restore":
		default:
			if !managedOperation(c.Operation) {
				return false
			}
		}
		if c.Action == "lifecyclePlan" {
			return used == 2 && (c.Operation != "envoyConfigure" || c.EnvoyTotal != nil && c.EnvoyIdle != nil)
		}
		if c.Operation == "realtimeInspect" || c.Operation == "envoyInspect" {
			return false
		}
		if !aliyunApproval.MatchString(c.Approval) {
			return false
		}
		if c.Operation == "delete" {
			return used == 4 && c.Confirmation != ""
		}
		return used == 3
	case "scalingStatus", "essStatus":
		return used == 1
	case "scalingApply", "essApply":
		return used == 2 && aliyunApproval.MatchString(c.Approval)
	case "scalingPlan":
		return used == 7 && c.Enabled != nil && c.MinReplicas != nil && c.MaxReplicas != nil && c.CpuPercent != nil && c.MaxWorkers != nil && c.BudgetCents != nil &&
			*c.MinReplicas >= 1 && *c.MinReplicas <= *c.MaxReplicas && *c.MaxReplicas <= 8 && *c.CpuPercent >= 30 && *c.CpuPercent <= 90 && *c.MaxWorkers == 0 && *c.BudgetCents == 0
	case "fingerprint":
		return used == 3 && target
	case "plan":
		return used == 7 && c.Provider == "ssh" && target && key && sshLogin.MatchString(c.User) && sshFingerprint.MatchString(c.Fingerprint)
	case "apply":
		return aliyunApproval.MatchString(c.Approval) && used == 3 && key
	}
	return false
}

func projectServersHandler(socket string, b map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if r.PathValue("id") != b["id"] {
			http.NotFound(w, r)
			return
		}
		if u, ok := IdentityFromContext(r.Context()); !ok || u.MustChangePassword {
			writeError(w, 403, "PASSWORD_CHANGE_REQUIRED", "Change your password first.")
			return
		}
		var req joinRequest
		if r.Method == http.MethodPost {
			if !readJoinRequest(http.MaxBytesReader(w, r.Body, 96<<10), &req) || (req.Operation == "delete" && req.Action == "lifecycleApply" && req.Confirmation != b["name"]) {
				writeError(w, 400, "INVALID_JOIN", "Check the private address, credentials and approval.")
				return
			}
		} else {
			req.Action = "status"
		}
		fail := func() {
			writeError(w, 503, "JOIN_OFFLINE", "Project server management unavailable. Check the cluster binding.")
		}
		pin := os.Getenv("SBI_PROJECT_CONTROL")
		if !filepath.IsAbs(socket) || (pin != "" && !aliyunApproval.MatchString(pin)) {
			fail()
			return
		}
		// Old consoles require an exact request shape and reject the additional
		// protocol field before dispatch. The guard checks the release again on apply.
		if req.Action == "lifecyclePlan" || req.Action == "lifecycleApply" {
			req.ControlProtocol, req.ControlRelease = 1, pin
		}
		dial := net.Dialer{Timeout: 2 * time.Second}
		conn, err := dial.DialContext(r.Context(), "unix", socket)
		if err != nil {
			fail()
			return
		}
		defer conn.Close()
		msg := map[string]any{"cluster": b["cluster"], "namespace": b["namespace"], "project": b["name"], "id": b["id"], "request": req}
		timeout := 90 * time.Second
		if requiresRuntimeConfirmation(req.Operation) && req.Operation != "delete" {
			timeout = 4 * time.Minute
			if req.Action == "lifecycleApply" {
				timeout = 91 * time.Minute
			}
		} else if req.Action == "lifecycleApply" {
			timeout = 11 * time.Minute
		} else if req.Action == "haPlan" {
			timeout = 10 * time.Minute
		} else if req.Action == "entryDeploy" || req.Action == "essApply" || (req.Action == "plan" && req.Role != "" && req.Role != "worker") {
			timeout = 5 * time.Minute
		}
		if conn.SetDeadline(time.Now().Add(timeout)) != nil || json.NewEncoder(conn).Encode(msg) != nil {
			fail()
			return
		}
		var s joinState
		if json.NewDecoder(io.LimitReader(conn, 256<<10)).Decode(&s) != nil || s.Cluster != b["cluster"] || !s.validHealth() || !safeAliyunMessage(s.Error) || !safeAliyunMessage(s.Progress) {
			fail()
			return
		}
		if (s.Control != nil || req.ControlProtocol != 0 || (pin != "" && req.Action == "status" && !s.Busy)) && !s.Control.Matches(pin) {
			writeError(w, 409, "CONTROL_MISMATCH", "Project server and node guard capabilities could not be verified. Check the Installer release.")
			return
		}
		if s.Lifecycle != nil && (s.Lifecycle.IdleCDCBlocked != "" || s.Lifecycle.PairBlocked != "") {
			message := s.Lifecycle.capacityMessage(req)
			if message == "" {
				fail()
				return
			}
			code := "IDLE_CDC_BLOCKED"
			if s.Lifecycle.PairBlocked != "" {
				code = "REALTIME_PAIR_BLOCKED"
			}
			writeError(w, 409, code, message)
			return
		}
		if s.Lifecycle != nil && s.Lifecycle.Compensation != "" {
			if audit, ok := r.Context().Value(eventKey{}).(*observation); ok && audit.event != nil {
				switch s.Lifecycle.Compensation {
				case "blocked", "verified":
					audit.event.Details = "Compensation " + s.Lifecycle.Compensation
				}
			}
			writeError(w, 409, "RELEASE_BLOCKED", "Release stopped. Check the compensation receipt in operation history.")
			return
		}
		if req.Action == "lifecyclePlan" || req.Action == "lifecycleApply" {
			if s.Lifecycle == nil || s.Lifecycle.Operation != req.Operation || s.Nodes == nil || !s.Lifecycle.validReview(req) ||
				(req.Action == "lifecyclePlan" && !aliyunApproval.MatchString(s.Lifecycle.Approval)) ||
				(req.Action == "lifecycleApply" && s.Lifecycle.Approval != "") {
				if managedOperation(req.Operation) {
					writeError(w, 409, "RUNTIME_BLOCKED", "Operation not confirmed. Check project identity, member health, credentials, routing and the latest runtime receipt before retrying.")
					return
				}
				if requiresRuntimeConfirmation(req.Operation) && req.Operation != "delete" {
					writeError(w, 409, "RELEASE_BLOCKED", "Release not confirmed. Check the controller term, database identity, registered replicas, local images and rollback point before retrying.")
					return
				}
				writeError(w, 409, "LIFECYCLE_BLOCKED", "Operation not confirmed. Refresh and check ownership, workload health, autoscaling, local images and preview expiry.")
				return
			}
		}
		if s.Lifecycle != nil {
			versionEvidence(r.Context(), s.Lifecycle)
		}
		if s.Starter != nil && s.Starter.Entry != nil && (!safeAliyunMessage(s.Starter.Entry.Message) || !safeAliyunMessage(s.Starter.Entry.Address)) {
			fail()
			return
		}
		if req.Action == "entryDeploy" && (s.Nodes == nil || s.Starter == nil || s.Starter.Entry == nil || (s.Starter.Entry.Phase != "ready" && s.Starter.Entry.Phase != "deploying")) {
			message := "Private ingress could not be verified. Check replication, quorum, and gateway readiness."
			if s.Error != "" {
				message = s.Error
			} else if s.Lifecycle != nil {
				versionEvidence(r.Context(), s.Lifecycle)
			}
			if s.Starter != nil && s.Starter.Entry != nil && s.Starter.Entry.Message != "" {
				message = s.Starter.Entry.Message
			}
			writeError(w, 409, "ENTRY_BLOCKED", message)
			return
		}
		if strings.HasPrefix(req.Action, "ess") && s.ESS == nil {
			if s.Error == "" {
				s.Error = "Check the ESS controller, project limits and preview expiry."
			}
			writeError(w, 409, "ESS_BLOCKED", s.Error)
			return
		}
		if s.Nodes == nil {
			if (req.Action == "haPlan" || req.Action == "haApply" || req.Action == "plan" || req.Action == "apply" || req.Action == "fingerprint") && s.Error != "" {
				writeError(w, 409, "JOIN_BLOCKED", s.Error)
				return
			}
			if req.Action == "drain" || req.Action == "drainFingerprint" {
				writeError(w, 409, "DRAIN_BLOCKED", "Only a verified project worker can leave. Refresh the node list and check its identity.")
				return
			}
			writeError(w, 409, "JOIN_BLOCKED", "Check the server identity, cluster readiness, or plan expiry.")
			return
		}
		if s.Fingerprint != "" && !sshFingerprint.MatchString(s.Fingerprint) {
			fail()
			return
		}
		if s.Plan != nil && (!aliyunApproval.MatchString(s.Plan.Approval) || s.Phase != "planned") {
			fail()
			return
		}
		switch s.HAStage {
		case "", "mixed", "witness", "entry", "complete":
		default:
			fail()
			return
		}
		if (req.Action == "haPlan" && s.HAPlan == nil) || (s.HAPlan != nil && (s.Phase != "planned" || s.Plan != nil || !aliyunApproval.MatchString(s.HAPlan.Approval) || !validHATargets(s.HAPlan.Targets))) {
			fail()
			return
		}
		if audit, ok := r.Context().Value(eventKey{}).(*observation); ok {
			s.ReadOnly = audit.readOnly
			if audit.event != nil {
				if s.Error != "" || s.Phase == "failed" {
					audit.event.Outcome = "unconfirmed"
					audit.event.Details = "Worker reported a failure"
				} else if s.Busy || s.Phase == "joining" || s.Phase == "draining" {
					audit.event.Outcome = "accepted"
				}
			}
		}
		if req.Action == "status" && !s.Busy && s.Health != nil {
			limits, e := sampleLimits(r.Context())
			if e != nil {
				fail()
				return
			}
			if obs, ok := r.Context().Value(eventKey{}).(*observation); ok && obs.policy != nil {
				obs.policy.markMissing(s.Health)
			}
			s.Health.Alerts = s.Health.alarmsWith(time.Now().Unix(), limits)
			if recordHealth(r.Context(), s.Health) != nil {
				fail()
				return
			}
			if obs, ok := r.Context().Value(eventKey{}).(*observation); ok && businessAlerts(r.Context(), obs.db, obs.project, s.Health) != nil {
				fail()
				return
			}
		}
		writeJSON(w, 200, s)
	}
}
