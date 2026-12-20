package httpapi

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Only the local deployment agent knows the RAM profile and filesystem paths.
// Project mutations carry the digest of the plan displayed to the operator.
type aliyunCommand struct {
	Action       string  `json:"action"`
	Name         string  `json:"name,omitempty"`
	Region       string  `json:"region,omitempty"`
	Zone         string  `json:"zone,omitempty"`
	Existing     string  `json:"existing,omitempty"`
	Mode         string  `json:"mode,omitempty"`
	Origin       string  `json:"origin,omitempty"`
	InstanceType string  `json:"instanceType,omitempty"`
	Disk         *uint   `json:"diskGiB,omitempty"`
	Workers      *uint   `json:"maxWorkers,omitempty"`
	Budget       *uint64 `json:"budgetCents,omitempty"`
	Approval     string  `json:"approval,omitempty"`
}

var (
	aliyunName     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,18}[a-z0-9]$`)
	aliyunRegion   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)
	aliyunZone     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,78}$`)
	aliyunInstance = regexp.MustCompile(`^i-[a-z0-9]{1,62}$`)
	aliyunType     = regexp.MustCompile(`^ecs\.[a-z0-9][a-z0-9.-]{1,100}$`)
	aliyunApproval = regexp.MustCompile(`^[a-f0-9]{64}$`)
	aliyunDNSLabel = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
)

func (c aliyunCommand) valid() bool {
	if c.Action == "plan" {
		if !strings.HasPrefix(c.Origin, "https://") || len(c.Origin) > 261 {
			return false
		}
		for _, label := range strings.Split(strings.TrimPrefix(c.Origin, "https://"), ".") {
			if !aliyunDNSLabel.MatchString(label) {
				return false
			}
		}
		return c.Approval == "" && aliyunName.MatchString(c.Name) && aliyunRegion.MatchString(c.Region) &&
			(c.Zone == "" || aliyunZone.MatchString(c.Zone) && strings.HasPrefix(c.Zone, c.Region+"-")) &&
			aliyunInstance.MatchString(c.Existing) &&
			c.Mode == "single" && c.Workers != nil && *c.Workers == 0 && aliyunType.MatchString(c.InstanceType) &&
			c.Disk != nil && *c.Disk >= 20 && *c.Disk <= 500 && c.Workers != nil && *c.Workers <= 99 && c.Budget != nil && *c.Budget <= 1_000_000_000
	}
	want := aliyunCommand{Action: c.Action}
	switch c.Action {
	case "connect":
		if !aliyunRegion.MatchString(c.Region) {
			return false
		}
		want.Region = c.Region
	case "apply", "restart":
		if !aliyunApproval.MatchString(c.Approval) {
			return false
		}
		want.Approval = c.Approval
		fallthrough
	case "inspect":
		if !aliyunName.MatchString(c.Name) {
			return false
		}
		want.Name = c.Name
	case "disconnect":
	default:
		return false
	}
	return c == want
}

// Decode a flat command without ambiguous duplicate or case-folded fields.
func readAliyunCommand(r io.Reader, c *aliyunCommand) bool {
	fields := map[string]any{"action": &c.Action, "name": &c.Name, "region": &c.Region, "zone": &c.Zone,
		"existing": &c.Existing, "mode": &c.Mode, "origin": &c.Origin, "instanceType": &c.InstanceType,
		"diskGiB": &c.Disk, "maxWorkers": &c.Workers, "budgetCents": &c.Budget, "approval": &c.Approval}
	dec := json.NewDecoder(r)
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return false
	}
	for dec.More() {
		t, err := dec.Token()
		k, ok := t.(string)
		if err != nil || !ok || fields[k] == nil || dec.Decode(fields[k]) != nil {
			return false
		}
		delete(fields, k)
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return false
	}
	return dec.Decode(new(any)) == io.EOF && c.valid()
}

// Explicit projection prevents e.g. a provider's credentials or a raw ROS
// template in a future controller response from appearing in the web API.
type cloudInstance struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Zone   string `json:"zone"`
	IP     string `json:"ip"`
	Status string `json:"status,omitempty"`
}
type aliyunState struct {
	Inventory      []cloudInstance `json:"inventory"`
	InventoryAt    int64           `json:"inventoryAt,omitempty"`
	InventoryError bool            `json:"inventoryError,omitempty"`

	SingleOnly    bool   `json:"singleOnly,omitempty"`
	PlanOnly      bool   `json:"planOnly,omitempty"`
	InventoryOnly bool   `json:"inventoryOnly,omitempty"`
	Connected     *bool  `json:"connected"`
	Busy          *bool  `json:"busy"`
	AccountID     string `json:"accountId,omitempty"`
	Region        string `json:"region,omitempty"`
	Action        string `json:"action,omitempty"`
	Target        string `json:"target,omitempty"`
	Error         string `json:"error,omitempty"`
	Blocked       bool   `json:"blocked,omitempty"`
	Hosts         []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Zone string `json:"zone"`
		IP   string `json:"ip"`
	} `json:"hosts,omitempty"`
	Projects []struct {
		Name         string   `json:"name"`
		Region       string   `json:"region"`
		Zone         string   `json:"zone"`
		Mode         string   `json:"mode"`
		Origin       string   `json:"origin"`
		Existing     string   `json:"existing,omitempty"`
		InstanceType string   `json:"instanceType"`
		Disk         uint     `json:"diskGiB"`
		Workers      uint     `json:"maxWorkers"`
		Budget       uint64   `json:"budgetCents"`
		Fixed        uint64   `json:"fixedCents"`
		Peak         uint64   `json:"peakCents"`
		Hourly       uint64   `json:"hourlyCents"`
		Nodes        []string `json:"nodes"`
		Approval     string   `json:"approval"`
		Expires      int64    `json:"expires"`
		Stage        string   `json:"stage"`
		Health       *struct {
			Healthy    bool     `json:"healthy"`
			CheckedAt  int64    `json:"checkedAt"`
			Nodes      uint     `json:"nodes"`
			ReadyNodes uint     `json:"readyNodes"`
			Workers    uint     `json:"workers"`
			MaxWorkers uint     `json:"maxWorkers"`
			GroupState string   `json:"groupState"`
			Issues     []string `json:"issues"`
			Services   []struct {
				Name    string `json:"name"`
				Ready   uint   `json:"ready"`
				Desired uint   `json:"desired"`
			} `json:"services"`
		} `json:"health,omitempty"`
	} `json:"projects"`
}

func safeAliyunMessage(s string) bool {
	return len(s) <= 256 && !strings.ContainsAny(s, "\r\n\x00")
}

func aliyunHandler(socket string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if user, ok := IdentityFromContext(r.Context()); !ok || user.MustChangePassword {
			writeError(w, 403, "PASSWORD_CHANGE_REQUIRED", "Change your password before managing cloud resources")
			return
		}
		var cmd aliyunCommand
		if r.Method == http.MethodPost {
			if !readAliyunCommand(http.MaxBytesReader(w, r.Body, 4096), &cmd) {
				writeError(w, 400, "INVALID_ALIYUN_REQUEST", "Invalid cloud operation")
				return
			}
		} else {
			cmd.Action = "status"
		}
		offline := func() {
			writeError(w, 503, "ALIYUN_OFFLINE", "Cloud controller unavailable. Check status before retrying.")
		}
		if !filepath.IsAbs(socket) {
			offline()
			return
		}
		dialer := net.Dialer{Timeout: time.Second}
		conn, err := dialer.DialContext(r.Context(), "unix", socket)
		if err != nil {
			offline()
			return
		}
		defer conn.Close()
		if conn.SetDeadline(time.Now().Add(5*time.Second)) != nil || json.NewEncoder(conn).Encode(cmd) != nil {
			offline()
			return
		}
		var state aliyunState
		// A complete inventory may contain 2,000 hosts with JSON-escaped names.
		line, err := bufio.NewReader(io.LimitReader(conn, 4<<20)).ReadBytes('\n')
		if err != nil || json.Unmarshal(line, &state) != nil || !safeAliyunMessage(state.Error) {
			offline()
			return
		}
		if state.Blocked {
			writeError(w, 409, "ALIYUN_BLOCKED", "Operation blocked. Refresh the cloud status and review the plan.")
			return
		}
		if state.Connected == nil || state.Busy == nil || state.Projects == nil {
			offline()
			return
		}
		for _, p := range state.Projects {
			if p.Health != nil {
				for _, issue := range p.Health.Issues {
					if !safeAliyunMessage(issue) {
						offline()
						return
					}
				}
			}
		}
		writeJSON(w, 200, state)
	}
}
