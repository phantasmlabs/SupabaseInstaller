package httpapi

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"time"
)

type joinRequest struct {
	Role        string `json:"role,omitempty"`
	Template    string `json:"template,omitempty"`
	UpWindows   *uint  `json:"upWindows,omitempty"`
	DownWindows *uint  `json:"downWindows,omitempty"`
	Cooldown    *uint  `json:"cooldown,omitempty"`
	Enabled     *bool  `json:"enabled,omitempty"`
	MinReplicas *uint  `json:"minReplicas,omitempty"`
	MaxReplicas *uint  `json:"maxReplicas,omitempty"`
	CpuPercent  *uint  `json:"cpuPercent,omitempty"`
	MaxWorkers  *uint  `json:"maxWorkers,omitempty"`
	BudgetCents *uint  `json:"budgetCents,omitempty"`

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
	Enabled     bool   `json:"enabled"`
	MinReplicas uint   `json:"minReplicas"`
	MaxReplicas uint   `json:"maxReplicas"`
	CpuPercent  uint   `json:"cpuPercent"`
	MaxWorkers  uint   `json:"maxWorkers"`
	BudgetCents uint   `json:"budgetCents"`
	Approval    string `json:"approval,omitempty"`
	Expires     int64  `json:"expires,omitempty"`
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
type joinState struct {
	Starter     *starterStatus `json:"starter,omitempty"`
	ESS         *essState      `json:"ess,omitempty"`
	Policy      *scalingPolicy `json:"policy,omitempty"`
	Preview     *scalingPolicy `json:"preview,omitempty"`
	Cluster     string         `json:"cluster"`
	Busy        bool           `json:"busy"`
	SSH         bool           `json:"ssh"`
	Aliyun      bool           `json:"aliyun"`
	ResumeUID   string         `json:"resumeUID,omitempty"`
	Progress    string         `json:"progress,omitempty"`
	Phase       string         `json:"phase"`
	Error       string         `json:"error,omitempty"`
	Fingerprint string         `json:"fingerprint,omitempty"`
	Plan        *joinPlan      `json:"plan,omitempty"`
	Nodes       []struct {
		Role        string `json:"role,omitempty"`
		UID         string `json:"uid,omitempty"`
		Drainable   bool   `json:"drainable,omitempty"`
		Removable   bool   `json:"removable,omitempty"`
		Control     bool   `json:"control"`
		Schedulable bool   `json:"schedulable"`
		Name        string `json:"name"`
		IP          string `json:"ip"`
		Ready       bool   `json:"ready"`
	} `json:"nodes"`
}

func readJoinRequest(r io.Reader, c *joinRequest) bool {
	d := json.NewDecoder(r)
	fields := map[string]any{
		"role":     &c.Role,
		"template": &c.Template, "upWindows": &c.UpWindows, "downWindows": &c.DownWindows, "cooldown": &c.Cooldown,
		"node": &c.Node, "uid": &c.UID, "enabled": &c.Enabled, "minReplicas": &c.MinReplicas, "maxReplicas": &c.MaxReplicas, "cpuPercent": &c.CpuPercent, "maxWorkers": &c.MaxWorkers, "budgetCents": &c.BudgetCents, "action": &c.Action, "provider": &c.Provider, "host": &c.Host, "port": &c.Port, "user": &c.User, "fingerprint": &c.Fingerprint, "approval": &c.Approval, "privateKey": &c.PrivateKey}
	total := len(fields)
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
	key := len(c.PrivateKey) > 64 && len(c.PrivateKey) < 32768 && strings.HasPrefix(c.PrivateKey, "-----BEGIN ") && strings.Contains(c.PrivateKey, "PRIVATE KEY-----")
	ip, e := netip.ParseAddr(c.Host)
	target := e == nil && ip.Is4() && ip.IsPrivate() && c.Port > 0
	used := total - len(fields)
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
			if !readJoinRequest(http.MaxBytesReader(w, r.Body, 48<<10), &req) {
				writeError(w, 400, "INVALID_JOIN", "Check the private address, credentials and approval.")
				return
			}
		} else {
			req.Action = "status"
		}
		fail := func() {
			writeError(w, 503, "JOIN_OFFLINE", "Project server management unavailable. Check the cluster binding.")
		}
		if !filepath.IsAbs(socket) {
			fail()
			return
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
		if req.Action == "entryDeploy" || req.Action == "essApply" || (req.Action == "plan" && req.Role != "" && req.Role != "worker") {
			timeout = 5 * time.Minute
		}
		if conn.SetDeadline(time.Now().Add(timeout)) != nil || json.NewEncoder(conn).Encode(msg) != nil {
			fail()
			return
		}
		var s joinState
		if json.NewDecoder(io.LimitReader(conn, 256<<10)).Decode(&s) != nil || s.Cluster != b["cluster"] || !safeAliyunMessage(s.Error) || !safeAliyunMessage(s.Progress) {
			fail()
			return
		}
		if s.Starter != nil && s.Starter.Entry != nil && (!safeAliyunMessage(s.Starter.Entry.Message) || !safeAliyunMessage(s.Starter.Entry.Address)) {
			fail()
			return
		}
		if req.Action == "entryDeploy" && (s.Nodes == nil || s.Starter == nil || s.Starter.Entry == nil || (s.Starter.Entry.Phase != "ready" && s.Starter.Entry.Phase != "deploying")) {
			message := "Private ingress could not be verified. Check replication, quorum, and gateway readiness."
			if s.Error != "" {
				message = s.Error
			} else if s.Starter != nil && s.Starter.Entry != nil && s.Starter.Entry.Message != "" {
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
			if (req.Action == "plan" || req.Action == "apply" || req.Action == "fingerprint") && s.Error != "" {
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
		writeJSON(w, 200, s)
	}
}
