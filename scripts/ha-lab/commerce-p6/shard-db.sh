#!/usr/bin/env bash
# Disposable P6 lab. Start AFTER db3.sh creates sbi-ab16 and batch-url is ready.
# Nodes A/B/C host (a,f), (b,d), (c,e) respectively. No host ports.
set -euo pipefail
test -x ./sql && test -s batch-url && test -s read_guard.sql || exit 1
test "$(docker network inspect -f '{{.Internal}}' sbi-ab16)" = true
for node in d e f; do
  # The fixture certificates include writer-{a,b,c} as alternate DNS names.
  case "$node" in
    d) alias=writer-b; cert=b ;;
    e) alias=writer-c; cert=c ;;
    f) alias=writer-a; cert=a ;;
  esac
  docker run -d --network sbi-ab16 --name "pg-ab16-$node" --network-alias "$alias" \
    --label "sbi.lab.node=$cert" --tmpfs /tmp:mode=1777 --user root --entrypoint /bin/sh \
    -v "$PWD/$cert:/cert:ro" -e "B=$node" public.ecr.aws/supabase/postgres:17.6.1.156 -ec '
    cp /cert/pg-* /tmp/
    chmod 0600 /tmp/pg-*
    chown postgres /tmp/pg-*
    export PGUSER=supabase_admin PGDATABASE=postgres PGHOST=/tmp
    if test "$B" = d; then
      su-exec postgres initdb -D /tmp/lab --auth=trust --no-locale -U supabase_admin
      echo "hostssl postgres authenticator,sbi_batch_writer samenet scram-sha-256" >>/tmp/lab/pg_hba.conf
      echo "hostssl replication repl samenet trust" >>/tmp/lab/pg_hba.conf
    else
      su-exec postgres pg_basebackup -D /tmp/lab -d "host=writer-b port=5432 user=repl application_name=$B sslmode=verify-full sslrootcert=/tmp/pg-ca.crt" -c fast -R -X stream
    fi
    su-exec postgres pg_ctl -D /tmp/lab -o "-k /tmp -c listen_addresses=* -c ssl=on -c ssl_cert_file=/tmp/pg-server.crt -c ssl_key_file=/tmp/pg-server.key -c max_wal_size=128MB -c min_wal_size=32MB -c wal_sender_timeout=4s -c shared_preload_libraries=pg_stat_statements -c pg_stat_statements.track=all" -w start
    touch /tmp/ready
    sleep 3600'
  for ((i=0; ; i++)); do
    if docker exec "pg-ab16-$node" test -f /tmp/ready; then break; fi
    if ((i >= 90)) || [[ $(docker inspect -f '{{.State.Running}}' "pg-ab16-$node") != true ]]; then
      docker logs "pg-ab16-$node"; exit 1
    fi
    sleep 1
  done
  if [[ $node == d ]]; then
    ./sql d <<'SQL'
CREATE ROLE anon; CREATE ROLE authenticated; CREATE ROLE service_role;
CREATE ROLE authenticator LOGIN NOINHERIT PASSWORD 'lablocal';
CREATE ROLE repl REPLICATION LOGIN;
GRANT anon,authenticated TO authenticator;
CREATE EXTENSION pg_stat_statements;
SQL
    python3 - <<'PY' | ./sql d
import re, urllib.parse
url = urllib.parse.urlsplit(open('batch-url').read().strip())
if url.username != 'sbi_batch_writer' or not re.fullmatch(r'[a-zA-Z0-9_-]+', url.password or ''):
    raise SystemExit("Expected lab batch-url with generated password")
print("CREATE ROLE sbi_batch_writer LOGIN NOINHERIT PASSWORD '%s';" % url.password)
PY
    grep -q "sender_host IN ('pg-a','pg-b','pg-c')" read_guard.sql
    sed "s/sender_host IN ('pg-a','pg-b','pg-c')/sender_host IN ('writer-b','writer-c','writer-a')/" read_guard.sql | ./sql d
  fi
done

./sql d <<'SQL'
ALTER SYSTEM SET synchronous_standby_names='FIRST 1 (e)';
SELECT pg_reload_conf();
SQL
for pair in a:b d:e; do
  leader=${pair%:*}
  sync=${pair#*:}
  ok=f
  for ((i=0;i<30;i++)); do
    ok=$(./sql "$leader" -XAtc "SELECT count(*)=2 AND count(*) FILTER (WHERE application_name='$sync' AND sync_state='sync')=1 AND current_setting('synchronous_commit')='on' AND current_setting('fsync')='on' AND current_setting('full_page_writes')='on' FROM pg_stat_replication WHERE state='streaming'")
    if [[ $ok == t ]]; then break; fi
    sleep 1
  done
  ./sql "$leader" -XAtc 'SELECT application_name,state,sync_state FROM pg_stat_replication'
  test "$ok" = t
done
test "$(./sql a -XAtc 'SELECT system_identifier FROM pg_control_system()')" != "$(./sql d -XAtc 'SELECT system_identifier FROM pg_control_system()')"
