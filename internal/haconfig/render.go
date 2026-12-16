// Package haconfig builds secret-free database configuration for an isolated
// three-member network. The result is a preview, never an install command.
// The executor must supply credentials, private network and independent volumes.
package haconfig

import (
	_ "embed"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"supabase-manager/internal/nodeidentity"
)

// MaxFailoverLagBytes is shared by Patroni and the node admission check.
const MaxFailoverLagBytes = 262144

//go:embed writer.json
var writer json.RawMessage

type Preview struct {
	Scope       string          `json:"scope"`
	Isolation   string          `json:"isolation"`
	Replication string          `json:"replication"`
	Members     [3]Member       `json:"members"`
	Writer      json.RawMessage `json:"writer"`
}

type Member struct {
	Seat           string         `json:"seat"`
	NodeID         string         `json:"nodeId"`
	Initialization string         `json:"initialization"`
	DataVolume     string         `json:"dataVolume"`
	ConfigVolume   string         `json:"configVolume"`
	EtcdVolume     string         `json:"etcdVolume"`
	EtcdArgs       []string       `json:"etcdArgs"`
	Patroni        map[string]any `json:"patroni"`
	WriterPort     int            `json:"writerPort,omitempty"`
}

type Placement struct {
	NodeID     string
	WriterPort int
}

var name = regexp.MustCompile("^[a-z][a-z0-9-]{0,62}$")

// Render is for initial placement only. A returning member must never
// use this bootstrap path to decide who owns writes.
func Render(scope, policy string, limit int, restoring bool, seats [3]Placement) (*Preview, error) {
	if !name.MatchString(scope) || strings.HasSuffix(scope, "-") || limit < 1 || limit > 100000 || (policy != "strict_sync" && policy != "async") {
		return nil, errors.New("invalid database plan")
	}
	var ids []string
	n := 0
	for _, m := range seats {
		if !nodeidentity.ValidName(m.NodeID) || m.NodeID == "local" || slices.Contains(ids, m.NodeID) || m.WriterPort < 0 || m.WriterPort > 65535 {
			return nil, errors.New("invalid member")
		}
		ids = append(ids, m.NodeID)
		if m.WriterPort > 0 {
			n++
		}
	}
	if n < 2 {
		return nil, errors.New("missing redundant writer")
	}
	p := &Preview{Scope: scope, Isolation: "lab-only, private service aliases, credentials omitted", Replication: policy, Writer: slices.Clone(writer)}
	hosts := []string{"dcs-a:2379", "dcs-b:2379", "dcs-c:2379"}
	peers := "dcs-a=http://dcs-a:2380,dcs-b=http://dcs-b:2380,dcs-c=http://dcs-c:2380"
	for i, m := range seats {
		suffix := string(rune('a' + i))
		node, dcs := "pg-"+suffix, "dcs-"+suffix
		initial := "standby_clone"
		if i == 0 {
			initial = "bootstrap"
			if restoring {
				initial = "restore"
			}
		}
		p.Members[i] = Member{Seat: strings.ToUpper(suffix), NodeID: m.NodeID, Initialization: initial, WriterPort: m.WriterPort,
			DataVolume: scope + "-data-" + suffix, ConfigVolume: scope + "-config-" + suffix, EtcdVolume: scope + "-etcd-" + suffix,
			EtcdArgs: []string{"--name", dcs, "--data-dir", "/dcs", "--initial-cluster-token", scope,
				"--listen-client-urls", "http://0.0.0.0:2379", "--advertise-client-urls", "http://" + dcs + ":2379",
				"--listen-peer-urls", "http://0.0.0.0:2380", "--initial-advertise-peer-urls", "http://" + dcs + ":2380",
				"--initial-cluster", peers, "--heartbeat-interval", "200", "--election-timeout", "2000",
				"--quota-backend-bytes", "134217728", "--log-level", "warn"},
			Patroni: patroni(scope, node, hosts, limit, policy == "strict_sync")}
	}
	return p, nil
}

func patroni(scope, node string, hosts []string, limit int, strict bool) map[string]any {
	params := map[string]any{
		"hot_standby_feedback": "on", "sync_replication_slots": "on", "wal_level": "logical",
		"shared_buffers": "48MB", "max_connections": limit, "wal_log_hints": "on", "wal_keep_size": "48MB",
		"max_wal_size": "256MB", "min_wal_size": "32MB", "max_replication_slots": 10, "max_wal_senders": 10,
		"checkpoint_completion_target": 0.1, "archive_mode": "on",
		"archive_command": "test -f /etc/postgresql-custom/ha-archive/%f || cp %p /etc/postgresql-custom/ha-archive/%f",
		"hba_file":        "/etc/postgresql/pg_hba.conf", "ident_file": "/etc/postgresql/pg_ident.conf",
		"log_min_messages": "warning", "logging_collector": "off",
	}
	dcs := map[string]any{"ttl": 30, "loop_wait": 2, "retry_timeout": 4, "check_timeline": true,
		"maximum_lag_on_failover": MaxFailoverLagBytes, "synchronous_mode": strict,
		"postgresql": map[string]any{"use_pg_rewind": false, "use_slots": true, "parameters": params}}
	if strict {
		dcs["synchronous_mode_strict"] = true
		dcs["synchronous_node_count"] = 1
		dcs["primary_stop_timeout"] = 3
	}
	return map[string]any{
		"scope": scope, "name": node,
		"restapi":   map[string]string{"listen": "0.0.0.0:8008", "connect_address": node + ":8008"},
		"etcd3":     map[string]any{"hosts": slices.Clone(hosts)},
		"bootstrap": map[string]any{"dcs": dcs},
		"postgresql": map[string]any{"listen": "0.0.0.0:5432", "connect_address": node + ":5432",
			"data_dir": "/var/lib/postgresql/data", "custom_conf": "/etc/postgresql/postgresql.conf", "pgpass": "/tmp/ha.pgpass", "parameters": params},
	}
}
