package httpapi

import (
	"regexp"
	"time"
)

type liveContainer struct {
	Name     string `json:"name"`
	Ready    bool   `json:"ready"`
	Restarts uint   `json:"restarts"`
	Digest   string `json:"digest"`
}
type livePod struct {
	Node       string          `json:"node"`
	Pod        string          `json:"pod"`
	Ready      bool            `json:"ready"`
	Services   []string        `json:"services"`
	Containers []liveContainer `json:"containers"`
}
type liveDeployment struct {
	Name    string    `json:"name"`
	Desired uint      `json:"desired"`
	Pods    []livePod `json:"pods"`
}
type realtimeObservation struct {
	Phase           string  `json:"phase"`
	Slots           *uint   `json:"slots,omitempty"`
	Retained        *uint64 `json:"retainedBytes,omitempty"`
	Lag             *uint64 `json:"lagBytes,omitempty"`
	CertificateDays *int    `json:"certificateDays,omitempty"`
}

func (r *realtimeObservation) valid() bool {
	if r == nil {
		return true
	}
	switch r.Phase {
	case "unverified", "transition":
		return r.Slots == nil && r.Retained == nil && r.Lag == nil && r.CertificateDays == nil
	case "single", "maintenance", "paired":
		return r.Slots != nil && *r.Slots <= 2 && r.Retained != nil && r.Lag != nil &&
			(r.Phase == "paired") == (r.CertificateDays != nil) && (r.Phase != "paired" || *r.Slots == 2)
	}
	return false
}

type liveOperations struct {
	Realtime        *realtimeObservation `json:"realtime,omitempty"`
	LegacyMetrics   bool                 `json:"legacyMetrics,omitempty"`
	NodeDisks       map[string]*float64  `json:"nodeDisks,omitempty"`
	MetricsMissing  bool                 `json:"metricsMissing"`
	Workloads       []liveDeployment     `json:"workloads"`
	Signals         map[string]float64   `json:"signals"`
	Used            uint                 `json:"used"`
	Usable          uint                 `json:"usable"`
	Peak            *uint                `json:"peak,omitempty"`
	OverBudget      bool                 `json:"overBudget"`
	Lag             *uint64              `json:"lagBytes"`
	Disk            float64              `json:"diskFree"`
	CertificateDays *int                 `json:"certificateDays,omitempty"`
}

var digestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var resourceRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,252}$`)

func (h *clusterHealth) validOperations(known func(string) bool) bool {
	x := h.Operations
	if x == nil {
		return true
	}
	if !x.Realtime.valid() || h.Blocked != "" || h.InventoryUnavailable || len(x.Workloads) == 0 || len(x.Workloads) > 64 || x.Disk < 0 || x.Disk > 100 || x.Usable == 0 || x.OverBudget != (x.Peak == nil) {
		return false
	}
	for name, free := range x.NodeDisks {
		if !known(name) || free != nil && (*free < 0 || *free > 100) {
			return false
		}
	}
	for k, v := range x.Signals {
		switch k {
		case "restRps", "restLatencyMs", "storageQueue", "storageJobs", "storageBacklog", "functionsActive", "realtimeConnections", "gatewayErrors":
		default:
			return false
		}
		if v < 0 || v > 1e12 || k == "gatewayErrors" && v > 100 {
			return false
		}
	}
	seen := map[string]bool{}
	for _, d := range x.Workloads {
		if !resourceRE.MatchString(d.Name) || seen[d.Name] {
			return false
		}
		seen[d.Name] = true
		for _, p := range d.Pods {
			if !resourceRE.MatchString(p.Pod) || seen[p.Pod] || (p.Node != "" && !known(p.Node)) {
				return false
			}
			seen[p.Pod] = true
			for _, svc := range p.Services {
				if !resourceRE.MatchString(svc) {
					return false
				}
			}
			for _, c := range p.Containers {
				if !aliyunDNSLabel.MatchString(c.Name) || (c.Digest != "" && !digestRE.MatchString(c.Digest)) {
					return false
				}
			}
		}
	}
	return true
}
func (h *clusterHealth) alarms(now int64) []string {
	return h.alarmsWith(now, defaultLimits())
}
func (h *clusterHealth) alarmsWith(now int64, l infrastructureLimits) []string {
	var alerts []string
	add := func(b bool, code string) {
		if b {
			alerts = append(alerts, code)
		}
	}
	if h == nil || h.At < now-60 || h.At > now+5 {
		return []string{"sample"}
	}
	add(h.Blocked != "", "verification")
	add(h.Quorum == "failed", "quorum")
	add(h.Gateway == "degraded" || h.External == "failed" || h.External == "stale" || (h.ExternalAt != 0 && h.ExternalAt < now-60), "gateway")
	add(h.Controller == "vacant" || h.Controller == "busy" || h.Controller == "recorded" && h.Heartbeat == 0 ||
		(h.Heartbeat != 0 && (h.Heartbeat < now-60 || h.Heartbeat > now+5)), "controller")
	add(h.Blocked == "sync" || h.Sync != nil && h.Expected != nil && *h.Sync != *h.Expected, "replication")
	add(h.InventoryUnavailable, "inventory")
	add(h.ExternalCertificateDays != nil && *h.ExternalCertificateDays <= l.Certificate, "externalCertificate")
	if x := h.Operations; x != nil {
		add(x.MetricsMissing, "metrics")
		if r := x.Realtime; r != nil {
			add(r.Phase == "unverified" || r.Phase == "transition", "realtimePeer")
			add(r.CertificateDays != nil && *r.CertificateDays <= min(l.Certificate, 7), "peerCertificate")
			add(r.Retained != nil && *r.Retained >= min(uint64(l.WAL), 64)<<20 ||
				r.Lag != nil && *r.Lag >= 1<<20, "realtimeWAL")
		}
		add(x.OverBudget || float64(x.Used)*100 >= float64(x.Usable)*float64(l.Connections), "connections")
		add(x.Lag != nil && *x.Lag >= uint64(l.WAL)<<20, "wal")
		add(x.Disk < float64(l.Disk), "disk")
		low, missing := false, false
		for _, v := range x.NodeDisks {
			if v == nil {
				missing = true
			} else if *v < float64(l.Disk) {
				low = true
			}
		}
		add(low, "nodeDisk")
		add(missing, "diskSample")
		add(x.CertificateDays != nil && *x.CertificateDays <= l.Certificate, "certificate")
		add(x.Signals["gatewayErrors"] >= float64(l.Errors), "errors")
		for _, d := range x.Workloads {
			var ready uint
			for _, p := range d.Pods {
				if p.Ready {
					ready++
				}
			}
			if ready < d.Desired {
				alerts = append(alerts, "replicas")
				break
			}
		}
	}
	return alerts
}

type drillReceipt struct {
	Status     string     `json:"status"`
	StartedAt  time.Time  `json:"startedAt"`
	VerifiedAt *time.Time `json:"verifiedAt,omitempty"`
	RPO        *float64   `json:"rpoSeconds,omitempty"`
	RTO        *float64   `json:"rtoSeconds,omitempty"`
	Within     *bool      `json:"withinObjectives,omitempty"`
}

func backupAlerts(jobs []clusterJob, drill *drillReceipt, now time.Time) []string {
	return backupAlertsWith(jobs, drill, now, defaultLimits())
}
func backupAlertsWith(jobs []clusterJob, drill *drillReceipt, now time.Time, l infrastructureLimits) []string {
	var alerts []string
	if drill != nil && (drill.Status == "FAILED" || drill.Within != nil && !*drill.Within) {
		alerts = append(alerts, "drill")
	}
	latest := time.Time{}
	for i, j := range jobs {
		if i == 0 && j.Status == "FAILED" {
			alerts = append(alerts, "backup")
		}
		if j.Status == "SUCCEEDED" && j.Verified && (j.BackupID != "" || j.Scope == "joint") && j.CreatedAt.After(latest) {
			latest = j.CreatedAt
		}
	}
	if latest.IsZero() || latest.After(now.Add(5*time.Second)) || now.Sub(latest) > time.Duration(l.Backup)*time.Hour {
		alerts = append(alerts, "expired")
	}
	return alerts
}
