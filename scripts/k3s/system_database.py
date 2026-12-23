"""Render a reviewed BGSGS psql artifact with a mandatory database identity check.

The operator pipes stdout to psql -X on a dedicated writer connection. No credentials
or kubeconfig are read here. The expected digest must come from the release record.
"""
import argparse
import hashlib
from pathlib import Path
import re
import sys

FILES = {'migrate':'shared-036.psql','schedule':'shared-clock.psql','health':'shared-health.sql'}


def render(action, raw, checksum, system_id, database, apply=False, require_recovery=False):
    if (not re.fullmatch('[0-9]{10,20}',system_id) or
            not re.fullmatch('[a-zA-Z0-9_-]{1,63}',database) or
            hashlib.sha256(raw).hexdigest()!=checksum):
        raise ValueError('unverified database or package')
    sql = raw.decode()
    begin = 'begin read only;' if action=='health' else 'begin;'
    lines = [line.strip() for line in sql.splitlines()]
    if lines.count(begin)!=1 or lines.count('commit;')!=1 or not sql.rstrip().endswith('commit;'):
        raise ValueError('expected one transaction')
    guard = f"""
set local search_path=pg_catalog;
do $identity$
begin
 if pg_is_in_recovery() or current_database()<>'{database}' or current_user<>'supabase_admin'
 or (select system_identifier::text from pg_control_system())<>'{system_id}'
 then raise exception 'wrong BGSGS database target'; end if;
end $identity$;
"""
    sql = sql.replace(begin,begin+guard,1)
    if require_recovery:
        if action != 'schedule':
            raise ValueError('recovery verification requires the schedule artifact')
        # Verify within the same transaction, including dry runs. Do not reset
        # pending watermarks or trust only the presence of a table from an old release.
        guard = """
do $recovery$
begin
 if (select count(*) from bgsgs_install.minute_cursor)<>3
 or (select count(*) from cron.job j join bgsgs_install.jobs b on b.name=j.jobname
 where j.active and j.username=current_user and j.database=current_database()
 and b.checksum=encode(sha256(convert_to(j.schedule||j.command,'UTF8')),'hex')
 and ((j.jobname='bgsgs-native-recovery' and j.schedule='5 seconds'
 and position('select bgsgs_install.recover_minutes();' in j.command)>0)
 or (j.jobname in ('bgsgs-native-alerts','bgsgs-native-network-expiry','bgsgs-native-metric-alerts')
 and exists(select from bgsgs_install.minute_cursor c where c.name=j.jobname)
 and j.schedule='* * * * *' and position('select bgsgs_install.run_minute('||quote_literal(j.jobname)||',' in j.command)>0)))<>4
 or exists(select from pg_roles r where rolname in ('bgsgs_edge','anon','authenticated','service_role')
 and (has_function_privilege(r.oid,'bgsgs_install.recover_minutes()','EXECUTE')
 or has_function_privilege(r.oid,'bgsgs_install.run_minute(text,timestamptz,boolean)','EXECUTE')
 or has_table_privilege(r.oid,'bgsgs_install.minute_receipts','INSERT,UPDATE,DELETE,TRUNCATE')
 or has_table_privilege(r.oid,'bgsgs_install.minute_cursor','INSERT,UPDATE,DELETE,TRUNCATE')))
 then raise exception 'unverified BGSGS minute recovery'; end if;
end $recovery$;
"""
        sql=sql.rstrip()[:-len('commit;')]+guard+'commit;\n'
    if action!='health' and not apply:
        sql=sql.rstrip()[:-len('commit;')]+'rollback;\n'
    return '\\set ON_ERROR_STOP on\n'+sql


if __name__=='__main__':
    p=argparse.ArgumentParser(description=__doc__)
    p.add_argument('action',choices=FILES)
    p.add_argument('--directory',type=Path,required=True)
    p.add_argument('--checksum',required=True)
    p.add_argument('--system-id',required=True)
    p.add_argument('--database',required=True)
    p.add_argument('--apply',action='store_true',help='commit the reviewed transaction instead of rehearsal')
    p.add_argument('--require-recovery',action='store_true',help='verify BGSGS minute recovery, ownership and ACLs before committing')
    args=p.parse_args()
    sys.stdout.write(render(args.action,(args.directory/FILES[args.action]).read_bytes(),
        args.checksum,args.system_id,args.database,args.apply,args.require_recovery))
