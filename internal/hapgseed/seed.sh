# Passed as a constant bash -euc program. Only the input lines contain
# credentials. Never enable tracing or print the database startup stream.
set -o pipefail
umask 077
action=$1
proof=$2
limit=$3
config=/seed-config
marker=$config/.ha-seed
key=$config/pgsodium_root.key
test "$PGDATA" = /var/lib/postgresql/data
test ! -L "$marker"
test ! -L "$key"
test ! -L "$PGDATA/global"
test ! -L "$PGDATA/global/pg_control"
offline_id() {
    test -s "$key" && test -f "$key" && test -f "$PGDATA/global/pg_control" || return 1
    test ! -e "$PGDATA/postmaster.pid" || return 1
    test -f "$PGDATA/PG_VERSION" && test ! -L "$PGDATA/PG_VERSION" && test "$(cat "$PGDATA/PG_VERSION")" = 17 || return 1
    local control
    control=$(LC_ALL=C pg_controldata "$PGDATA") || return 1
    grep -Eq '^Database cluster state: +shut down$' <<<"$control" || return 1
    awk -F ': *' '/^Database system identifier:/ {print $2}' <<<"$control"
}
if test -e "$marker"; then
    test -f "$marker"
    system=$(offline_id)
    test -n "$system"
    test "$(cat "$marker")" = "$proof $system $(sha256sum "$key")"
    echo "$system"
    exit 0
fi
test "$action" = initialize
contents=$(ls -A "$PGDATA")
test -z "$contents"
contents=$(ls -A "$config")
test -z "$contents"
IFS= read -r POSTGRES_PASSWORD
IFS= read -r JWT_SECRET
IFS= read -r replication_password
IFS= read -r pool_metadata_password
export POSTGRES_PASSWORD JWT_SECRET JWT_EXP=3600 PGPORT=5432
# PostgreSQL requires exclusive key access. Never change the Agent files or
# write the private key to the database or configuration volume.
install -o postgres -g postgres -m 0600 /seed-certs/pg-server.key /seed-tls/server.key
install -o postgres -g postgres -m 0600 /seed-certs/pg-server.crt /seed-tls/server.crt
printf 'hostnossl all all all reject\nhostnossl replication all all reject\n' > /seed-tls/pg_hba.conf
printf 'hostssl replication ha_repl 127.0.0.1/32 scram-sha-256\nhost all ha_repl all reject\n' >> /seed-tls/pg_hba.conf
cat /etc/postgresql/pg_hba.conf >> /seed-tls/pg_hba.conf
chown postgres:postgres /seed-tls/pg_hba.conf /seed-tls
# Preserve the upstream config tree without allowing Docker to populate
# either volume before its contents have been checked.
cp -a /etc/postgresql-custom/. "$config/"
chown postgres:postgres "$config"
chmod 700 "$config"
mv /etc/postgresql-custom /seed-original-config
ln -s "$config" /etc/postgresql-custom
/usr/local/bin/docker-entrypoint.sh postgres -c config_file=/etc/postgresql/postgresql.conf \
  -c shared_buffers=48MB -c max_connections="$limit" -c checkpoint_completion_target=0.1 \
  -c ssl=on -c ssl_min_protocol_version=TLSv1.2 -c ssl_cert_file=/seed-tls/server.crt \
  -c ssl_key_file=/seed-tls/server.key -c hba_file=/seed-tls/pg_hba.conf \
  -c logging_collector=off >/dev/null 2>&1 &
pid=$!
trap 'kill -INT "$pid" 2>/dev/null || true' EXIT
export PGPASSWORD="$POSTGRES_PASSWORD" PGCONNECT_TIMEOUT=2
export PGHOSTADDR=127.0.0.1 PGSSLMODE=verify-full PGSSLROOTCERT=/seed-certs/pg-ca.crt
sql() { psql -XqAtw -v ON_ERROR_STOP=1 -h pg-a -p 5432 -U supabase_admin -d postgres "$@"; }
# The initdb temporary server listens only on the local socket.
until sql -c 'SELECT 1' >/dev/null 2>&1; do
    kill -0 "$pid"
    test "$SECONDS" -lt 85
    sleep .5
done
test "$(sql -c 'SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()')" = t
if PGSSLMODE=disable sql -c 'SELECT 1' >/dev/null 2>&1; then exit 1; fi
# The private REST tier can start before GoTrue runs its migrations. Existing
# volumes exit at the marker check above and are never modified by a probe.
sql >/dev/null <<<"$4"
sql >/dev/null <<<"$5"
HA_POOL_PASSWORD="$pool_metadata_password" HA_REPLICATION_PASSWORD="$replication_password" sql >/dev/null <<'SQL'
\getenv password POSTGRES_PASSWORD
\getenv replication HA_REPLICATION_PASSWORD
\getenv pool_password HA_POOL_PASSWORD
BEGIN;
SET LOCAL password_encryption = 'scram-sha-256';
ALTER ROLE supabase_admin PASSWORD :'password';
ALTER ROLE supabase_auth_admin PASSWORD :'password';
ALTER ROLE supabase_functions_admin PASSWORD :'password';
ALTER ROLE supabase_storage_admin PASSWORD :'password';
ALTER ROLE pgbouncer PASSWORD :'password';
ALTER ROLE authenticator PASSWORD :'password';
CREATE ROLE ha_repl LOGIN REPLICATION PASSWORD :'replication';
CREATE ROLE ha_pool_meta LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION PASSWORD :'pool_password';
GRANT CONNECT ON DATABASE _supabase TO ha_pool_meta;
COMMIT;
\connect _supabase
CREATE SCHEMA IF NOT EXISTS _supavisor;
ALTER SCHEMA _supavisor OWNER TO ha_pool_meta;
ALTER ROLE ha_pool_meta IN DATABASE _supabase SET search_path TO _supavisor, pg_catalog;
CHECKPOINT;
SQL
test "$(sql <<'SQL'
\getenv jwt JWT_SECRET
SELECT NOT pg_is_in_recovery()
 AND current_setting('app.settings.jwt_secret') = :'jwt'
 AND (SELECT count(*) FROM pg_namespace WHERE nspname IN ('auth','graphql_public') AND pg_get_userbyid(nspowner)='supabase_admin')=2
 AND (SELECT count(*) FROM pg_proc WHERE pronamespace='auth'::regnamespace AND proname IN ('uid','role','email') AND pronargs=0 AND pg_get_userbyid(proowner)='supabase_auth_admin')=3
 AND EXISTS(SELECT FROM pg_database WHERE datname='_supabase')
 AND EXISTS(SELECT FROM pg_roles WHERE rolname='ha_repl' AND rolreplication AND rolcanlogin);
SQL
)" = t
system=$(sql -c 'SELECT system_identifier FROM pg_control_system()')
# Use a physical replication connection, without opening a slot or streaming WAL.
identify() {
    psql -XqAtw -v ON_ERROR_STOP=1 -d 'host=pg-a port=5432 user=ha_repl replication=true' -c IDENTIFY_SYSTEM
}
identity=$(PGPASSWORD="$replication_password" identify)
test "${identity%%|*}" = "$system"
if PGSSLMODE=disable PGPASSWORD="$replication_password" identify >/dev/null 2>&1; then exit 1; fi
if PGPASSWORD="$POSTGRES_PASSWORD" identify >/dev/null 2>&1; then exit 1; fi
kill -INT "$pid"
wait "$pid"
trap - EXIT
test -n "$system"
test "$(offline_id)" = "$system"
echo "$proof $system $(sha256sum "$key")" > "$marker.tmp"
sync
mv "$marker.tmp" "$marker"
sync
echo "$system"
