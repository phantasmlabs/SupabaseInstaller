"""Opt-in, recipient-bound event replay. Never installs a trigger on business tables."""
import argparse
import hashlib
import hmac
import json
from pathlib import Path
import sys

if __name__=="__main__":
    sys.path.insert(0,str(Path(__file__).resolve().parent))

import checkpoint
from compute import require
import core_pg
import v3_recovery

DDL=Path(__file__).with_name("realtime_events.sql")

# A physical backup already covers committed rows. Bind recovery verification
# to the ordered log, per-user high-water marks and access policy as well.
# Hash each row before aggregation to avoid moving payloads to the Manager.
INVENTORY="""json_build_object(
 'version',1,
 'marker',obj_description('sbi_event_log'::regnamespace,'pg_namespace'),
 'rls',(SELECT relrowsecurity FROM pg_class WHERE oid='sbi_event_log.events'::regclass),
 'events',(SELECT count(*) FROM sbi_event_log.events),
 'digest',(SELECT encode(sha256(convert_to(coalesce(string_agg(
 encode(sha256(convert_to(jsonb_build_array(recipient,position,event_id,topic,payload,
 extract(epoch FROM recorded_at))::text,'UTF8')),'hex'),''
 ORDER BY recipient,position),''),'UTF8')),'hex') FROM sbi_event_log.events),
 'heads',(SELECT encode(sha256(convert_to(coalesce(string_agg(recipient::text||':'||position::text,','
 ORDER BY recipient),''),'UTF8')),'hex') FROM sbi_event_log.heads),
 'valid',NOT EXISTS (SELECT 1 FROM sbi_event_log.heads h LEFT JOIN
 (SELECT recipient,max(position) last,count(*) n FROM sbi_event_log.events GROUP BY recipient) e
 ON e.recipient=h.recipient WHERE h.position IS DISTINCT FROM e.last OR h.position IS DISTINCT FROM e.n))"""


def marker(r):
    return "sbi-event-log-v1:"+hashlib.sha256(json.dumps(v3_recovery.bind(r),sort_keys=True).encode()).hexdigest()


def present(call,r):
    writer=r["database"]["failover"]["primary"]
    answer=core_pg.sql(call,writer,"supabase_admin","""SELECT CASE
       WHEN to_regnamespace('sbi_event_log') IS NOT NULL
       THEN coalesce(obj_description(to_regnamespace('sbi_event_log'),'pg_namespace'),'conflict')
       WHEN EXISTS(SELECT FROM pg_proc WHERE pronamespace='public'::regnamespace
           AND proname IN ('sbi_read_events','sbi_publish_event')) THEN 'conflict'
       ELSE 'absent' END WHERE NOT pg_is_in_recovery()""")
    require(answer in ("absent",marker(r)),"unrecognized replay schema or RPC")
    if answer=="absent":
        return False
    verify_access(call,r)
    return True


def access_sql():
    expected=DDL.read_text()
    def body(marker):
        parts=expected.split("$"+marker+"$")
        require(len(parts)==3,"invalid replay source")
        return hashlib.sha256(parts[1].encode()).hexdigest()
    return f"""((SELECT relrowsecurity FROM pg_class WHERE oid='sbi_event_log.events'::regclass)
      AND (SELECT nspowner='supabase_admin'::regrole FROM pg_namespace WHERE nspname='sbi_event_log')
      AND NOT EXISTS (SELECT FROM pg_namespace n,aclexplode(coalesce(n.nspacl,acldefault('n',n.nspowner))) acl
          WHERE n.nspname='sbi_event_log' AND acl.grantee<>n.nspowner
            AND NOT (acl.grantee='authenticated'::regrole AND acl.privilege_type='USAGE' AND NOT acl.is_grantable))
      AND NOT EXISTS (SELECT FROM pg_class c,aclexplode(coalesce(c.relacl,acldefault('r',c.relowner))) acl
          WHERE c.relnamespace='sbi_event_log'::regnamespace AND c.relname IN ('events','heads')
            AND acl.grantee<>c.relowner AND NOT (c.relname='events' AND acl.grantee='authenticated'::regrole
            AND acl.privilege_type='SELECT' AND NOT acl.is_grantable))
      AND NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid IN
          ('sbi_event_log.heads'::regclass,'sbi_event_log.events'::regclass) AND attacl IS NOT NULL)
      AND NOT EXISTS (SELECT FROM pg_trigger WHERE tgrelid IN
          ('sbi_event_log.heads'::regclass,'sbi_event_log.events'::regclass) AND NOT tgisinternal)
      AND NOT EXISTS (SELECT FROM pg_proc p,aclexplode(coalesce(p.proacl,acldefault('f',p.proowner))) acl
          WHERE p.pronamespace='public'::regnamespace AND p.proname IN ('sbi_read_events','sbi_publish_event')
            AND acl.grantee<>p.proowner AND (acl.is_grantable OR acl.grantee<>CASE p.proname
              WHEN 'sbi_read_events' THEN 'authenticated'::regrole ELSE 'service_role'::regrole END))
      AND (SELECT count(*)=1 AND bool_and(polname='recipient_only' AND polcmd='r'
          AND pg_get_expr(polqual,polrelid)='(recipient = auth.uid())' AND polpermissive AND polroles=ARRAY['authenticated'::regrole::oid]) FROM pg_policy
          WHERE polrelid='sbi_event_log.events'::regclass)
      AND NOT has_table_privilege('anon','sbi_event_log.events','SELECT,INSERT,UPDATE,DELETE')
      AND NOT has_table_privilege('authenticated','sbi_event_log.events','INSERT,UPDATE,DELETE,TRUNCATE')
      AND NOT has_function_privilege('anon','public.sbi_read_events(uuid,text,uuid,integer)','EXECUTE')
      AND has_function_privilege('authenticated','public.sbi_read_events(uuid,text,uuid,integer)','EXECUTE')
      AND NOT has_function_privilege('authenticated','public.sbi_publish_event(uuid,uuid,text,jsonb)','EXECUTE')
      AND NOT has_function_privilege('anon','public.sbi_publish_event(uuid,uuid,text,jsonb)','EXECUTE')
      AND has_function_privilege('service_role','public.sbi_publish_event(uuid,uuid,text,jsonb)','EXECUTE')
      AND NOT has_table_privilege('authenticated','sbi_event_log.heads','SELECT,INSERT,UPDATE,DELETE,TRUNCATE')
      AND has_table_privilege('authenticated','sbi_event_log.events','SELECT')
      AND NOT has_schema_privilege('authenticated','sbi_event_log','CREATE')
      AND NOT has_schema_privilege('anon','sbi_event_log','USAGE,CREATE')
      AND (SELECT count(*)=2 AND bool_and(proowner='supabase_admin'::regrole
          AND proconfig=ARRAY['search_path=pg_catalog']
          AND prolang=(SELECT oid FROM pg_language WHERE lanname='plpgsql')
          AND prosecdef=(proname='sbi_publish_event')
          AND encode(sha256(convert_to(prosrc,'UTF8')),'hex')=CASE WHEN proname='sbi_publish_event'
              THEN '{body("emit")}' ELSE '{body("read")}' END)
          FROM pg_proc WHERE pronamespace='public'::regnamespace AND proname IN ('sbi_read_events','sbi_publish_event'))
      AND (SELECT count(*)=2 AND bool_and(relowner='supabase_admin'::regrole AND relrowsecurity
           AND relkind='r' AND relpersistence='p') FROM pg_class
           WHERE relnamespace='sbi_event_log'::regnamespace AND relname IN ('heads','events')))"""


def inventory():
    return INVENTORY[:-1]+",'access',"+access_sql()+")"


def verify_access(call,r):
    proof=core_pg.sql(call,r["database"]["failover"]["primary"],"supabase_admin",
        "SET search_path=pg_catalog; SELECT "+access_sql()+" AND NOT pg_is_in_recovery()")
    require(proof=="t","replay permissions changed")


def install(call,root,confirm=None,unchanged=lambda:True):
    r=root.get("evolution",{}).get("ha",root)
    require(root.get("installed") and not root.get("migration") and not root.get("runtimeScaling") and
            root.get("runtimeRelease",{}).get("phase") in (None,"complete","reverted") and
            root.get("evolution",{}).get("phase") in (None,"complete") and
            v3_recovery.bind(root)==v3_recovery.bind(r),"unstable project")
    r=v3_recovery.source(call,r)
    guard=v3_recovery.verify_bound_writer(call,r)
    exists=present(call,r)
    sql=DDL.read_text()
    state=r["database"]["failover"]
    plan=dict(binding=v3_recovery.bind(r),writer=state["primary"],writerUID=state["uid"],
              system=r["database"]["replication"]["identity"]["system"],
              action="installed" if exists else "create",sqlSHA256=hashlib.sha256(sql.encode()).hexdigest())
    digest=hashlib.sha256(json.dumps(plan,sort_keys=True).encode()).hexdigest()
    if confirm is None:
        return dict(plan,sha256=digest)
    require(not exists and "realtimePair" not in r and hmac.compare_digest(confirm,digest)
            and unchanged() and v3_recovery.source(call,r)==r,"replay plan changed")
    # Refuse an identity change inside the same session before any DDL. The
    # guard's final SELECT is evaluated by psql without exposing credentials.
    setting,select=guard.split(";",1)
    require(setting.strip()=="SET search_path=pg_catalog" and select.rstrip().endswith(";"),"unexpected guard")
    statement=("BEGIN; SET LOCAL lock_timeout='3s'; SET LOCAL search_path=pg_catalog;\n"
               "SELECT 1 / (coalesce((SELECT verified FROM ("+select.strip()[:-1]+
               ") AS proof(verified)),false)::int);\n"+sql+"\nCOMMENT ON SCHEMA sbi_event_log IS '"+
               marker(r)+"';\nSELECT 1 / coalesce("+access_sql()+",false)::int;\nCOMMIT;")
    require(core_pg.sql(call,state["primary"],"supabase_admin",statement)=="1\n1" and unchanged()
            and v3_recovery.source(call,r)==r and present(call,r),"event registration requires reconciliation")
    return dict(plan,action="installed")


if __name__=="__main__":
    import release
    parser=argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    parser.add_argument("--state",type=Path,required=True)
    parser.add_argument("--authorize-cluster",required=True)
    parser.add_argument("--kubeconfig",required=True)
    parser.add_argument("--apply",metavar="PREVIEW_SHA256")
    args=parser.parse_args()
    require(args.state.is_absolute(),"absolute project directory required")
    with checkpoint.runtime_reader(args.state):
        root=checkpoint.snapshot(args.state)
        require(root["identity"]["cluster"]==args.authorize_cluster,"cluster mismatch")
        call=release.kubectl(args.kubeconfig,root["namespace"])
        result=install(call,root,args.apply,lambda:checkpoint.snapshot(args.state)==root)
        print(json.dumps(result,sort_keys=True))
