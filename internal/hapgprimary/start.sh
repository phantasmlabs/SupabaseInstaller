# The entrypoint never runs initdb. A separate exec supplies a single
# configuration via stdin only after the Agent inspects this container.
set -o pipefail
umask 077
test "$PGDATA" = /var/lib/postgresql/data
test ! -e "$PGDATA/postmaster.pid"
test "$(cat "$PGDATA/PG_VERSION")" = 17
test -s /etc/postgresql-custom/pgsodium_root.key
test "$(LC_ALL=C pg_controldata "$PGDATA" | awk -F ': *' '/^Database system identifier:/ {print $2}')" = "$1"
run=/run/supabase-ha
mkdir -p "$run/tls" /var/run/postgresql /etc/postgresql-custom/ha-archive
chown postgres:postgres /var/run/postgresql /etc/postgresql-custom/ha-archive
for file in server-ca.crt client.crt client.key pg-ca.crt pg-server.crt pg-server.key; do
    install -o postgres -g postgres -m 0600 "/source/$file" "$run/tls/$file"
done
# Only physical replication accepts remote SQL connections.
cat > "$run/pg_hba.conf" <<'HBA'
local replication ha_repl scram-sha-256
local all supabase_admin scram-sha-256
local all all reject
hostssl all supabase_admin 127.0.0.1/32 scram-sha-256
hostssl replication ha_repl all scram-sha-256
host replication all all reject
host all all all reject
HBA
until test -s "$run/patroni.json"; do
    test "$SECONDS" -lt 25
    sleep .2
done
chown postgres:postgres "$run" "$run/tls" "$run/pg_hba.conf" "$run/patroni.json"
export PYTHONPATH=/opt/lab PYTHONDONTWRITEBYTECODE=1
exec su-exec postgres python3 -m patroni "$run/patroni.json"
