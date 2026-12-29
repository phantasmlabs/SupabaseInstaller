package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// Keep raw checkpoints, kubeconfig, cloud policy, node addresses and errors
// outside the API. The only input is an operator-configured, read-only file.
type elasticSnapshot struct {
	Infrastructure []struct {
		Role      string   `json:"role"`
		Instances []string `json:"instances"`
		Desired   uint     `json:"desired"`
	} `json:"infrastructure,omitempty"`
	Controller string `json:"controller,omitempty"`
	Metrics    []struct {
		Name    string  `json:"name"`
		Service string  `json:"service"`
		CPU     float64 `json:"cpu"`
		Memory  float64 `json:"memory"`
	} `json:"metrics,omitempty"`

	Runtime     string `json:"runtime,omitempty"`
	At          int64  `json:"at"`
	Cluster     string `json:"cluster"`
	Namespace   string `json:"namespace"`
	Application string `json:"application"`
	Signal      string `json:"signal"`
	Reason      string `json:"reason"`
	Pending     uint   `json:"pending"`
	Nodes       []struct {
		Name        string `json:"name"`
		Ready       bool   `json:"ready"`
		Control     bool   `json:"control"`
		Schedulable bool   `json:"schedulable"`
		Workloads   *[]struct {
			Role    string `json:"role"`
			Running uint   `json:"running"`
			Ready   uint   `json:"ready"`
		} `json:"workloads,omitempty"`
	} `json:"nodes"`
	Services []struct {
		Role    string   `json:"role"`
		Desired uint     `json:"desired"`
		Ready   uint     `json:"ready"`
		Managed bool     `json:"managed"`
		RPS     *float64 `json:"rps"`
	} `json:"services"`
	Connections *struct {
		Pool     uint `json:"pool"`
		Budget   uint `json:"budget"`
		Required uint `json:"required"`
	} `json:"connections,omitempty"`
	Compute *struct {
		Min      uint    `json:"min"`
		Max      uint    `json:"max"`
		Pending  string  `json:"pending"`
		Month    string  `json:"month"`
		Reserved uint64  `json:"reserved"`
		Monthly  *uint64 `json:"monthly"`
	} `json:"compute,omitempty"`
	Database *struct {
		Links []struct {
			Name string  `json:"name"`
			Mode string  `json:"mode"`
			Lag  *uint64 `json:"lag"`
		} `json:"links,omitempty"`
		Pool     string   `json:"pool"`
		Primary  string   `json:"primary"`
		Replicas []string `json:"replicas"`
		Phase    string   `json:"phase"`
		Failures uint     `json:"failures"`
	} `json:"database,omitempty"`
	Events []struct {
		At     int64  `json:"at"`
		Action string `json:"action"`
		Node   string `json:"node"`
		Source string `json:"source"`
	} `json:"events"`
}

func elasticHandler(path string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		fail := func() { writeError(w, 503, "ELASTIC_UNAVAILABLE", "Elastic snapshot unavailable") }
		const limit = 262144
		info, err := os.Lstat(path)
		if err != nil || !filepath.IsAbs(path) || !info.Mode().IsRegular() || info.Size() > limit {
			fail()
			return
		}
		f, err := os.Open(path)
		if err != nil {
			fail()
			return
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, limit+1))
		if err != nil || len(data) > limit {
			fail()
			return
		}
		var s elasticSnapshot
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		now := time.Now().Unix()
		if dec.Decode(&s) != nil || dec.Decode(new(any)) != io.EOF || s.At <= 0 || s.At > now+30 || s.Application == "" || s.Cluster == "" || s.Namespace == "" || s.Nodes == nil || s.Events == nil || s.Services == nil || (s.Signal != "hold" && s.Signal != "up" && s.Signal != "down") || (s.Database != nil && s.Database.Replicas == nil) {
			fail()
			return
		}
		writeJSON(w, 200, struct {
			elasticSnapshot
			Stale bool `json:"stale"`
		}{s, now-s.At > 120})
	}
}
