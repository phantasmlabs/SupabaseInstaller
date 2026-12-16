# A config volume and a data volume are permanently paired. This container
# cannot initialize PostgreSQL or erase a partial or divergent clone.
set -o pipefail
umask 077
test "$PGDATA" = /var/lib/postgresql/data
run=/run/supabase-ha
config=/standby-config
key=$config/pgsodium_root.key
marker=$config/.ha-standby
until test -s "$run/patroni.json"; do
    test "$SECONDS" -lt 25
    sleep .2
done
test -s "$run/root.key"
test ! -L "$marker"
test ! -L "$key"
test ! -L "$PGDATA/global"
test ! -L "$PGDATA/global/pg_control"
test ! -L "$PGDATA/PG_VERSION"
test ! -e "$PGDATA/postmaster.pid"
system_id() {
    LC_ALL=C pg_controldata "$PGDATA" | awk -F ': *' '/^Database system identifier:/ {print $2}'
}
if test -f "$marker"; then
    test -f "$key"
    cmp -s "$run/root.key" "$key"
    test "$(cat "$marker")" = "$2 $1 $(sha256sum "$key")"
    test "$(system_id)" = "$1"
    test -f "$PGDATA/standby.signal"
    LC_ALL=C pg_controldata "$PGDATA" | grep -E '^Database cluster state: +shut down in recovery$' >/dev/null
else
    test -z "$(ls -A "$PGDATA")"
    test -z "$(ls -A "$config")"
    # The key and credentials arrive on a private stdin pipe, not in
    # container metadata. Do not copy an archive, configuration or CA from A.
    cp -a /etc/postgresql-custom/. "$config/"
    install -m 0600 -o postgres -g postgres "$run/root.key" "$key"
    chown postgres:postgres "$config" "$PGDATA"
    chmod 0700 "$config" "$PGDATA"
    install -m 0600 -o postgres -g postgres /source/pg-ca.crt "$run/pg-ca.crt"
    chown postgres:postgres "$run"
    export PGPASSWORD="$(python3 -c 'import json;print(json.load(open("/run/supabase-ha/patroni.json"))["postgresql"]["authentication"]["replication"]["password"])')"
    test -n "$PGPASSWORD"
    export PGCONNECT_TIMEOUT=5 PGSSLMODE=verify-full PGSSLROOTCERT="$run/pg-ca.crt"
    identity=$(su-exec postgres psql -XqAtw -v ON_ERROR_STOP=1 -d 'host=pg-a port=5432 user=ha_repl replication=true' -c IDENTIFY_SYSTEM)
    test "${identity%%|*}" = "$1"
    timeout 75 su-exec postgres pg_basebackup --host=pg-a --port=5432 --username=ha_repl --no-password \
        --pgdata="$PGDATA" --wal-method=stream --checkpoint=fast --no-clean
    unset PGPASSWORD PGCONNECT_TIMEOUT PGSSLMODE PGSSLROOTCERT
    test "$(system_id)" = "$1"
    test "$(cat "$PGDATA/PG_VERSION")" = 17
    su-exec postgres touch "$PGDATA/standby.signal"
    echo "$2 $1 $(sha256sum "$key")" > "$marker.pending"
    sync
    mv "$marker.pending" "$marker"
    sync
fi
mv /etc/postgresql-custom /standby-original-config
ln -s "$config" /etc/postgresql-custom
