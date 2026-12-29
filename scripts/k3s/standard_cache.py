"""Opt-in shared anonymous reads. PostgreSQL is the authority, including on cache hits."""
import json
import re
import core_pg
from standard_entry import require

IMAGE = 'docker.io/sbi/standard-cache:v1'


def validate(table):
    require(isinstance(table,str) and re.fullmatch('[a-z][a-z0-9_]{0,62}',table)
            and not table.startswith(('sbi_','pg_')) and table!='rpc')
    return table


def sql(record,table):
    validate(table)
    op=record['operation']
    require(re.fullmatch('[a-f0-9]{32}',op))
    # Never replace user objects. Fail closed if the relation, trigger, schema,
    # grants, or visibility contract change. Only direct non-inherited tables.
    return f"""
BEGIN;
SET LOCAL lock_timeout='3s';
SET LOCAL search_path=pg_catalog;
LOCK TABLE ONLY public."{table}" IN SHARE ROW EXCLUSIVE MODE;
DO $install$
DECLARE target oid := 'public."{table}"'::regclass;
BEGIN
 IF NOT EXISTS (SELECT FROM pg_class WHERE oid=target AND relkind='r'
    AND NOT relrowsecurity AND NOT relispartition AND relpersistence='p'
    AND relowner=(SELECT oid FROM pg_roles WHERE rolname IN ('postgres','supabase_admin') AND oid=relowner)
    AND has_table_privilege('anon',oid,'SELECT'))
    OR EXISTS (SELECT FROM pg_inherits WHERE inhparent=target OR inhrelid=target)
 THEN RAISE EXCEPTION 'Only approved anonymous base tables can be cached'; END IF;
 IF to_regnamespace('sbi_read_cache') IS NOT NULL THEN
   IF obj_description('sbi_read_cache'::regnamespace,'pg_namespace') IS DISTINCT FROM '{op}:{table}'
      OR NOT EXISTS (SELECT FROM pg_namespace WHERE nspname='sbi_read_cache' AND nspowner=current_user::regrole)
   THEN RAISE EXCEPTION 'Cache binding conflict'; END IF;
   RETURN;
 END IF;
 CREATE SCHEMA sbi_read_cache;
 REVOKE ALL ON SCHEMA sbi_read_cache FROM PUBLIC, anon, authenticated, service_role;
 COMMENT ON SCHEMA sbi_read_cache IS '{op}:{table}';
 CREATE TABLE sbi_read_cache.generation (
   singleton boolean PRIMARY KEY CHECK(singleton), rel oid NOT NULL, stamp uuid NOT NULL, columns_hash text NOT NULL);
 REVOKE ALL ON sbi_read_cache.generation FROM PUBLIC, anon, authenticated, service_role;
 INSERT INTO sbi_read_cache.generation SELECT true,target,gen_random_uuid(),
   md5(string_agg(a.attname::text||':'||a.atttypid::text||':'||a.atttypmod::text,',' ORDER BY a.attnum))
   FROM pg_attribute a WHERE a.attrelid=target AND a.attnum>0 AND NOT a.attisdropped;
 CREATE FUNCTION sbi_read_cache.invalidate() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
 SET search_path=pg_catalog AS $body$
 BEGIN
   UPDATE sbi_read_cache.generation SET stamp=gen_random_uuid() WHERE rel=TG_RELID;
   IF NOT FOUND THEN RAISE EXCEPTION 'cache relation changed'; END IF;
   RETURN NULL;
 END $body$;
 REVOKE ALL ON FUNCTION sbi_read_cache.invalidate() FROM PUBLIC, anon, authenticated, service_role;
 CREATE TRIGGER sbi_cache_invalidate AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON public."{table}"
 FOR EACH STATEMENT EXECUTE FUNCTION sbi_read_cache.invalidate();
 ALTER TABLE public."{table}" ENABLE ALWAYS TRIGGER sbi_cache_invalidate;
 CREATE FUNCTION public.sbi_cache_version() RETURNS text LANGUAGE sql STABLE SECURITY DEFINER
 SET search_path=pg_catalog AS $body$
   SELECT g.stamp::text FROM sbi_read_cache.generation g JOIN pg_class c ON c.oid=g.rel
   WHERE NOT pg_is_in_recovery()
     AND c.oid=to_regclass('public."{table}"') AND c.relkind='r' AND NOT c.relrowsecurity
     AND has_schema_privilege('anon','public','USAGE') AND has_table_privilege('anon',c.oid,'SELECT')
     AND NOT EXISTS (SELECT FROM pg_inherits WHERE inhparent=c.oid OR inhrelid=c.oid)
     AND EXISTS (SELECT FROM pg_trigger WHERE tgrelid=c.oid AND tgname='sbi_cache_invalidate'
       AND tgenabled='A' AND tgfoid='sbi_read_cache.invalidate()'::regprocedure AND tgtype=60)
     AND g.columns_hash=(SELECT md5(string_agg(a.attname::text||':'||a.atttypid::text||':'||a.atttypmod::text,',' ORDER BY a.attnum))
       FROM pg_attribute a WHERE a.attrelid=g.rel AND a.attnum>0 AND NOT a.attisdropped)
 $body$;
 REVOKE ALL ON FUNCTION public.sbi_cache_version() FROM PUBLIC, authenticated, service_role;
 GRANT EXECUTE ON FUNCTION public.sbi_cache_version() TO anon;
END $install$;
DO $check$ BEGIN
 IF public.sbi_cache_version() IS NULL THEN RAISE EXCEPTION 'Cache version not verified'; END IF;
END $check$;
NOTIFY pgrst,'reload schema';
COMMIT;
"""


def install(call,record,table):
    state=record['evolution']['ha']['database']['failover']
    require(state['phase']=='watch' and state.get('armed'))
    import standard_gateway
    name=record['name']+'-rest'
    dep=standard_gateway.owned(call,record,'deployment',name)
    mark='supabase-manager.io/cache-schema'
    revision=record['operation']+'-'+table
    core_pg.sql(call,state['primary'],'supabase_admin',sql(record,table))
    # V3 uses transaction pooling and disables LISTEN. A single rolling
    # schema reload also covers interrupted installs on subsequent retries.
    if dep['spec']['template']['metadata'].get('annotations',{}).get(mark)!=revision:
        patch=dict(metadata=dict(resourceVersion=dep['metadata']['resourceVersion']),
                   spec=dict(template=dict(metadata=dict(annotations={mark:revision}))))
        call('patch','deployment/'+name,'--type=merge','-p',json.dumps(patch))
    call('rollout','status','deployment/'+name,'--timeout=80s',timeout=85)


def sidecar(record,cache,rest):
    redis=cache['redis']
    env=dict(REST_ADDR=rest, CACHE_TABLE=validate(cache['table']),CACHE_SCOPE=record['operation'],
             LISTEN_ADDR='127.0.0.1:8080',SENTINELS=','.join(redis['sentinels']),
             REDIS_SERVERS=','.join(redis['servers']),REDIS_MASTER=redis['master'])
    variables=[dict(name=k,value=v) for k,v in env.items()]
    for k,secret,key in [('ANON_KEY',record['name']+'-storage-keys','anon'),
                          ('REDIS_PASSWORD',redis['secret'],'password'),
                          ('SENTINEL_PASSWORD',redis['secret'],'password')]:
        variables.append(dict(name=k,valueFrom=dict(secretKeyRef=dict(name=secret,key=key))))
    return dict(name='read-cache',image=IMAGE,imagePullPolicy='Never',command=['/cache'],env=variables,
        resources=dict(requests=dict(cpu='10m',memory='16Mi'),limits=dict(memory='64Mi')),
        securityContext=dict(readOnlyRootFilesystem=True,allowPrivilegeEscalation=False,
                             capabilities=dict(drop=['ALL'])))


def route(table,anon,rest):
    validate(table)
    # Only a canonical GET may enter a retryable location. All other
    # methods retain the original single-attempt proxy configuration.
    return f"""
 set $sbi_cache 0;
 if ($request_method = GET) {{ set $sbi_cache 1; }}
 if ($request_uri != "/rest/v1/{table}") {{ set $sbi_cache 0; }}
 if ($sbi_auth != "Bearer {anon}") {{ set $sbi_cache 0; }}
 if ($sbi_forward_key != "{anon}") {{ set $sbi_cache 0; }}
 if ($sbi_valid = 0) {{ set $sbi_cache 0; }}
 error_page 418 = @shared_read;
 if ($sbi_cache = 1) {{ return 418; }}
 location @shared_read {{
  recursive_error_pages on;
  error_page 502 503 504 = @uncached_read;
  proxy_intercept_errors on;
  proxy_connect_timeout 1s;
  proxy_read_timeout 5s;
  proxy_next_upstream off;
  proxy_set_header Authorization $sbi_auth;
  proxy_set_header apikey $sbi_forward_key;
  proxy_set_header Connection close;
  rewrite ^ /{table} break;
  proxy_pass http://127.0.0.1:8080;
 }}
 location @uncached_read {{
  proxy_next_upstream off;
  proxy_set_header Authorization $sbi_auth;
  proxy_set_header apikey $sbi_forward_key;
  rewrite ^ /{table} break;
  proxy_pass http://{rest};
 }}
"""
