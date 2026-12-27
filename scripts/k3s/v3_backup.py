"""Checkpoint a V3 primary before planned migration. Never transfer key material."""
import json
import re
from pathlib import PurePosixPath

from compute import require
import elastic_pg

# Bind the published directory to the exact writer term. Interrupted staging
# directories are private and never mistaken for complete backups.
SNAPSHOT = r"""
set -eu
export LC_ALL=C
umask 077
cd /store
test "$(cat owner)" = "$OWNER"
test "$OWNER" = "$1"
test ! -e data/standby.signal
test -d backups || mkdir backups
test ! -L backups
cd backups
exec 9< .
flock -n 9
dest="$2"
test ! -L "$dest"
verify() {
    test -f "$1/backup_label"
    test "$(pg_controldata "$1" | awk '/Database system identifier/ {print $NF}')" = "$2"
    pg_verifybackup --exit-on-error "$1" >/dev/null
    # A live primary backup covers one contiguous range on its own timeline.
    test "$(grep -c '"Timeline"' "$1/backup_manifest")" = 1
    grep '"Timeline"' "$1/backup_manifest"
    sha256sum "$1/backup_manifest" | cut -d ' ' -f1
}
if test -d "$dest"; then
    verify "$dest" "$3"
else
    stage=$(mktemp -d .base.XXXXXXXX)
    pg_basebackup -w -h /tmp -U sbi_stream -X stream -c fast --manifest-checksums=SHA256 -D "$stage"
    verify "$stage" "$3"
    mv -T "$stage" "$dest"
    sync -f .
fi
"""

CHECK = """
SELECT system_identifier, left(pg_walfile_name(pg_current_wal_flush_lsn()),8),
       pg_current_wal_flush_lsn()
FROM pg_control_system()
WHERE NOT pg_is_in_recovery() AND current_setting('fsync')='on'
  AND current_setting('full_page_writes')='on'
  AND current_setting('synchronous_commit') IN ('on','remote_apply')
  AND NOT EXISTS (SELECT FROM pg_tablespace WHERE spcname NOT IN ('pg_default','pg_global'))
  AND EXISTS (SELECT FROM pg_hba_file_rules WHERE type='local'
       AND database=ARRAY['replication'] AND user_name=ARRAY['sbi_stream']
       AND auth_method='trust' AND error IS NULL)
"""


def lsn(value):
    require(re.fullmatch(r"[0-9A-F]{1,8}/[0-9A-F]{1,8}",value),"invalid backup WAL address")
    high,low=value.split("/")
    return int(high,16)<<32 | int(low,16)


def backup(call,record,ref,*,before_capture=None):
    import core_pg
    require(re.fullmatch(r"[a-z0-9][a-z0-9-]{0,62}",ref),"invalid migration identifier")
    state=record["database"]["failover"]
    writer=state["primary"]
    system=record["database"]["replication"]["identity"]["system"]
    generation=state["generation"]
    require(type(generation) is int and generation>=0 and system.isdigit(),"invalid backup identity")
    dep=json.loads(call("get","deployment/"+writer,"-o","json"))
    spec=dep["spec"]["template"]["spec"]
    build={}
    if "runtimePostgres" in record:
        elastic_pg.verify_build(record,spec)
        build["runtimePostgres"]=record["runtimePostgres"]
    require(dep["metadata"]["uid"]==state["uid"] and
            dep["metadata"]["annotations"][elastic_pg.OWNER]==record["operation"] and
            spec["nodeName"]==state["anchor"]["name"] and
            any(v["name"]=="data" and v["hostPath"]["path"]==state["path"] for v in spec["volumes"]),
            "backup writer binding changed")

    def inspect():
        row=core_pg.sql(call,writer,"supabase_admin",CHECK).split("|")
        require(len(row)==3 and row[0]==system,
                "unsafe backup source, custom tablespaces or missing V3 local replication rule; check HA version")
        return int(row[1],16),lsn(row[2])

    timeline,_=inspect()
    if before_capture:
        before_capture(system)
    dest=f"g{generation}-{ref}"
    output=call("exec","deployment/"+writer,"-c","postgres","--","sh","-ec",SNAPSHOT,
                "backup",record["operation"],dest,system,timeout=3600)
    line,digest=output.decode().strip().splitlines()
    wal=json.loads(line)
    current,flush=inspect()
    start,end=wal["Start-LSN"],wal["End-LSN"]
    require(current==timeline==wal["Timeline"] and 0<lsn(start)<lsn(end)<=flush and
            re.fullmatch("[0-9a-f]{64}",digest),"invalid physical backup or WAL range")
    return dict(system=system,timeline=timeline,startLSN=start,endLSN=end,sha256=digest,
                path=str(PurePosixPath(state["path"])/"backups"/dest),
                generation=generation,node=spec["nodeName"],**build)
