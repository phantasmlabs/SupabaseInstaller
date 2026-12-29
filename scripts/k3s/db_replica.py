"""Provision a dedicated PostgreSQL 16 standby. Caller owns election and fencing."""
import re
import time


_HOST = re.compile(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?")
_PSQL = ("psql", "-XAtqw", "-v", "ON_ERROR_STOP=1", "-h", "/var/run/postgresql",
         "-p", "5432", "-U", "postgres", "-d", "postgres", "-c")
_SOURCE = """SELECT system_identifier FROM pg_control_system()
 WHERE NOT pg_is_in_recovery() AND current_setting('server_version_num')::int / 10000 = 16
 AND NOT EXISTS (SELECT FROM pg_tablespace WHERE spcname NOT IN ('pg_default','pg_global'))"""

# Never empty a target. Stage under the same volume and retain the stopped
# generation even after success. The supervisor must never auto-start PGDATA.
_INSTALL = r"""
set -euo pipefail
umask 077
export LC_ALL=C PGCONNECT_TIMEOUT=5
unset PGPASSWORD
host=$1 member=$2 sysid=$3 rejoin=$4
root=/var/lib/postgresql/data
test "$PGDATA" = "$root/pgdata"
test "$(realpath -e "$root")" = "$root"
cd "$root"
exec 9<.
flock -n 9
test ! -L pgdata
identity() {
    test "$(cat "$1/PG_VERSION")" = 16
    test "$(pg_controldata "$1" | awk '/^Database system identifier:/ {print $NF}')" = "$sysid"
}
start() {
    pg_ctl -D "$PGDATA" -w -t 60 -l "$root/sbi-start.log" start 9>&- >/dev/null
}
stopped() {
    # After a container crash, postmaster.pid can outlive the PID namespace.
    # The caller must fence the old member before requesting rejoin.
    if test -e pgdata/postmaster.pid; then
        test "$rejoin" = yes
        read -r pid <pgdata/postmaster.pid
        [[ "$pid" =~ ^[1-9][0-9]*$ ]]
        test ! -e "/proc/$pid"
        test -r /proc/self/comm
        for comm in /proc/[0-9]*/comm; do
            if read -r name <"$comm"; then
                test "$name" != postgres
            fi
        done
    fi
}
if test -e pgdata; then
    test -d pgdata
    if test -n "$(ls -A pgdata)"; then
        identity pgdata
        if pg_ctl -D "$PGDATA" status >/dev/null; then
            echo running
            exit 0
        fi
        stopped
        if test -f pgdata/standby.signal && test -f pgdata/sbi-origin &&
           test "$(cat pgdata/sbi-origin)" = "$sysid $host $member" && test "$rejoin" = no; then
            start
            echo restarted
            exit 0
        fi
        test "$rejoin" = yes
    fi
fi

stage=$(mktemp -d "$root/.sbi-replica.XXXXXXXX")
mkdir "$stage/new"
# Archive output avoids following source tablespace paths on this machine.
conn="host=$host port=5432 user=replicator application_name=$member connect_timeout=5"
pg_basebackup -w -d "$conn" -Ft -D "$stage/archive" -X stream -c fast --manifest-checksums=SHA256
cd "$stage/archive"
test "$(ls -A)" = "$(printf 'backup_manifest\nbase.tar\npg_wal.tar')"
for archive in base.tar pg_wal.tar; do
    tar -tvf "$archive" | awk 'substr($0,1,1)!~/^[-d]$/ {exit 1}'
done
tar -xf base.tar -C ../new
tar -xf pg_wal.tar -C ../new/pg_wal
mv backup_manifest ../new/
cd "$stage/new"
pg_verifybackup --exit-on-error . >/dev/null
identity .
test -f backup_label
test ! -e postmaster.pid
test ! -e recovery.signal
test ! -e standby.signal
printf "\nprimary_conninfo = '%s'\nprimary_slot_name = ''\nsynchronous_standby_names = ''\nlisten_addresses = '*'\n" "$conn" >>postgresql.auto.conf
printf '%s %s %s\n' "$sysid" "$host" "$member" >sbi-origin
touch standby.signal
test "$(postgres -D "$PWD" -C data_directory)" = "$PWD"
sync -f .
cd "$root"
rm "$stage/archive/base.tar" "$stage/archive/pg_wal.tar"
rmdir "$stage/archive"
if test -e pgdata; then
    stopped
    mv -T pgdata "$stage/previous"
fi
mv -T "$stage/new" pgdata
sync -f .
start
echo seeded
"""


def seed(run, target, source, rejoin=False):
    """Return the system identifier after verifying both ends of streaming.

    rejoin=True is reserved for a stopped, externally fenced member. An
    existing running server is always probed and never stopped or replaced.
    """
    if (type(rejoin) is not bool or target == source or
            not all(isinstance(n, str) and _HOST.fullmatch(n) for n in (target, source))):
        raise ValueError("expected distinct database node names")
    sysid = run(source, *_PSQL, _SOURCE).strip()
    if not re.fullmatch(r"[1-9][0-9]{0,19}", sysid):
        raise ValueError("expected PostgreSQL 16 primary with default tablespaces")
    state = run(target, "bash", "-c", _INSTALL, "replica", source, target, sysid,
                "yes" if rejoin else "no").strip()
    if state not in ("seeded", "running", "restarted"):
        raise ValueError("unknown replica start result")
    receiver = f"""SELECT system_identifier FROM pg_control_system()
      WHERE pg_is_in_recovery() AND current_setting('transaction_read_only')='on'
      AND EXISTS (SELECT FROM pg_stat_wal_receiver WHERE status='streaming'
                  AND sender_host='{source}' AND sender_port=5432)"""
    sender = _SOURCE + f""" AND (SELECT count(*) FROM pg_stat_replication
      WHERE usename='replicator' AND application_name='{target}' AND state='streaming')=1"""
    for attempt in range(41):
        if (run(target, *_PSQL, receiver).strip() == sysid and
                run(source, *_PSQL, sender).strip() == sysid):
            return sysid
        if attempt < 40:
            time.sleep(0.25)
    raise ValueError("standby did not confirm streaming from expected primary")
