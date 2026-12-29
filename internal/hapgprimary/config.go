package hapgprimary

import (
	_ "embed"
	"encoding/json"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgseed"
)

//go:embed start.sh
var startScript string

//go:embed check.py
var checkBody string

//go:embed rest.py
var restScript string

var checkScript = restScript + "\n" + checkBody

const runtimeDir = "/run/supabase-ha"

// Transform the authenticated workspace template in memory. Never change
// the existing workspace digest, or persist a credential in the workspace.
func config(q contracts.HAPrimaryRequest) ([]byte, error) { return Runner{}.config(q) }
func (r Runner) config(q contracts.HAPrimaryRequest) ([]byte, error) {
	w := q.DCS.Workspace
	files, err := w.Files()
	if err != nil {
		return nil, err
	}
	var cfg map[string]any
	if err = json.Unmarshal(files["patroni.json"], &cfg); err != nil {
		return nil, err
	}
	if w.Seat != "A" {
		// Only an explicit switch may enable a B/C candidate.
		cfg["tags"] = map[string]any{"nofailover": true, "noloadbalance": true}
	}
	rest := cfg["restapi"].(map[string]any)
	// Patroni must probe the *other* members during a switchover. Use
	// private HTTPS for status, but keep administration loopback-only.
	rest["listen"] = "0.0.0.0:8008"
	rest["connect_address"] = cfg["name"].(string) + ":8008"
	rest["certfile"] = runtimeDir + "/tls/pg-server.crt"
	rest["keyfile"] = runtimeDir + "/tls/pg-server.key"
	rest["allowlist"] = []string{"127.0.0.1/32"}
	rest["allowlist_include_members"] = false
	// Without a separate ctl identity Patroni sends the administrator's
	// password with outbound status probes, including to peer members.
	cfg["ctl"] = map[string]any{"cacert": runtimeDir + "/tls/pg-ca.crt", "insecure": false, "auth": "status:"}
	rest["authentication"] = map[string]string{"username": "admin", "password": q.Password}
	pg := cfg["postgresql"].(map[string]any)
	pg["use_unix_socket"] = true
	// Patroni also probes its own timeline over a replication connection.
	// The SQL certificate deliberately has no localhost or IP SAN.
	pg["use_unix_socket_repl"] = true
	pg["pgpass"] = runtimeDir + "/pgpass"
	pg["authentication"] = map[string]any{
		"superuser":   map[string]string{"username": "supabase_admin", "password": q.Password},
		"replication": map[string]string{"username": "ha_repl", "password": hapgseed.ReplicationPassword(q.Password, w.ManifestSHA256), "sslmode": "verify-full", "sslrootcert": runtimeDir + "/tls/pg-ca.crt"},
	}
	bootstrap := cfg["bootstrap"].(map[string]any)
	bootstrap["method"] = "disabled"
	bootstrap["disabled"] = map[string]string{"command": "/bin/false"}
	pg["create_replica_methods"] = []string{"disabled"}
	pg["disabled"] = map[string]string{"command": "/bin/false"}
	params := pg["parameters"].(map[string]any)
	params["ssl"] = "on"
	params["ssl_min_protocol_version"] = "TLSv1.2"
	params["ssl_key_file"] = runtimeDir + "/tls/pg-server.key"
	params["ssl_cert_file"] = runtimeDir + "/tls/pg-server.crt"
	params["hba_file"] = runtimeDir + "/pg_hba.conf"
	if r.WriterAccess {
		params["hba_file"] = runtimeDir + "/writer_hba.conf"
	}
	params["unix_socket_directories"] = "/var/run/postgresql"
	bootstrap["dcs"].(map[string]any)["postgresql"].(map[string]any)["parameters"] = params
	return json.Marshal(cfg)
}

// Keep the existing container command and its identity unchanged. Only an
// explicitly opted-in Agent installs the additional HBA file in tmpfs before
// publishing Patroni's configuration. Never grant remote administrator SQL.
func (r Runner) load(script string) string {
	if !r.WriterAccess {
		return script
	}
	return `umask 077
cat >/run/supabase-ha/writer_hba.conf <<'HBA'
local replication ha_repl scram-sha-256
local all supabase_admin scram-sha-256
local all all reject
hostssl all supabase_admin 127.0.0.1/32 scram-sha-256
hostssl replication ha_repl all scram-sha-256
host replication all all reject
hostssl postgres authenticator all scram-sha-256
hostssl postgres supabase_auth_admin all scram-sha-256
hostssl postgres supabase_storage_admin all scram-sha-256
hostssl _supabase ha_pool_meta all scram-sha-256
hostssl postgres ha_job_scheduler all scram-sha-256
hostssl postgres ha_realtime all scram-sha-256
hostssl postgres sbi_cache_watcher samenet scram-sha-256
hostssl postgres sbi_batch_writer samenet scram-sha-256
hostssl postgres sbi_order_reader samenet scram-sha-256
host all all all reject
HBA
chown postgres:postgres /run/supabase-ha/writer_hba.conf
` + script
}
