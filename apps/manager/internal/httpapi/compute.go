package httpapi

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"time"
)

type computeRequest struct {
	Template  string  `json:"template,omitempty"`
	Action    string  `json:"action"`
	Operation string  `json:"operation"`
	Revision  *uint64 `json:"revision"`
	MaxNodes  *uint   `json:"maxNodes,omitempty"`
	Monthly   *uint64 `json:"monthly,omitempty"`
}

type computeTemplate struct {
	Label         string `json:"label"`
	Region        string `json:"region"`
	Zone          string `json:"zone"`
	InstanceType  string `json:"instanceType"`
	Switch        string `json:"vSwitchId"`
	SecurityGroup string `json:"securityGroupId"`
	Image         string `json:"imageId"`
	Disk          uint   `json:"systemDiskGiB"`
	Hourly        uint64 `json:"maxHourlyCents"`
}

type computeView struct {
	Templates       []computeTemplate `json:"templates"`
	Template        string            `json:"template"`
	Currency        string            `json:"currency"`
	Region          string            `json:"region"`
	InstanceType    string            `json:"instanceType"`
	Signal          string            `json:"signal"`
	NextReservation uint64            `json:"nextReservation"`
	Purchases       bool              `json:"purchases"`
	Application     string            `json:"application"`
	Namespace       string            `json:"namespace"`
	Operation       string            `json:"operation"`
	Revision        uint64            `json:"revision"`
	Paused          bool              `json:"paused"`
	Cloud           bool              `json:"cloud"`
	MinNodes        uint              `json:"minNodes"`
	MaxNodes        uint              `json:"maxNodes"`
	Ceiling         uint              `json:"ceiling"`
	Monthly         uint64            `json:"monthly"`
	MonthlyCeiling  uint64            `json:"monthlyCeiling"`
	Reserved        uint64            `json:"reserved"`
	Month           string            `json:"month"`
	Workers         uint              `json:"workers"`
	Pending         string            `json:"pending"`
	Events          []struct {
		At     int64  `json:"at"`
		Action string `json:"action"`
	} `json:"events"`
	Blocked bool `json:"blocked,omitempty"`
}

func computeHandler(socket string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		req := computeRequest{Action: "status"}
		if r.Method == http.MethodPost {
			if user, ok := IdentityFromContext(r.Context()); !ok || user.MustChangePassword {
				writeError(w, 403, "PASSWORD_CHANGE_REQUIRED", "Change your password before managing compute")
				return
			}
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
			dec.DisallowUnknownFields()
			if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.Revision == nil || len(req.Operation) != 32 ||
				!(req.Action == "template" && len(req.Template) > 0 && len(req.Template) <= 63 || req.Action == "revoke" || req.Action == "pause" || req.Action == "resume" || req.Action == "limits" && req.MaxNodes != nil && req.Monthly != nil) {
				writeError(w, 400, "INVALID_POLICY", "Invalid compute policy request")
				return
			}
		}
		fail := func() { writeError(w, 503, "COMPUTE_OFFLINE", "Compute controller unavailable") }
		if !filepath.IsAbs(socket) {
			fail()
			return
		}
		conn, err := net.DialTimeout("unix", socket, time.Second)
		if err != nil {
			fail()
			return
		}
		defer conn.Close()
		var result computeView
		if conn.SetDeadline(time.Now().Add(4*time.Second)) != nil || json.NewEncoder(conn).Encode(req) != nil ||
			json.NewDecoder(io.LimitReader(conn, 16384)).Decode(&result) != nil {
			fail()
			return
		}
		if result.Blocked {
			writeError(w, 409, "COMPUTE_BLOCKED", "Busy, stale or outside operator limits. Refresh and retry.")
			return
		}
		if result.Application == "" || len(result.Operation) != 32 || result.MaxNodes < 1 || result.MaxNodes > result.Ceiling || result.Monthly > result.MonthlyCeiling {
			fail()
			return
		}
		writeJSON(w, 200, result)
	}
}
