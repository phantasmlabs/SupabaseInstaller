-- Apply on the writable postgres database as supabase_admin. Keep the owner,
-- grants and OID of the original functions used in existing RLS policies.
BEGIN;
SET LOCAL lock_timeout = '3s';
SET LOCAL search_path = pg_catalog;

DO $migration$
DECLARE
  item record;
  body text;
BEGIN
  IF current_database() <> 'postgres' OR pg_is_in_recovery() THEN
    RAISE EXCEPTION 'Expected the writable postgres database';
  END IF;
  FOR item IN
    SELECT * FROM (VALUES ('uid', 'sub', 'uuid'), ('role', 'role', 'text'),
                          ('email', 'email', 'text')) AS h(helper, claim, result)
  LOOP
    SELECT regexp_replace(lower(p.prosrc), '[[:space:];]', '', 'g') INTO STRICT body
      FROM pg_proc p
      WHERE p.oid = format('auth.%I()', item.helper)::regprocedure
        AND p.proowner = 'supabase_auth_admin'::regrole
        AND p.prorettype = item.result::regtype
        AND NOT p.prosecdef;
    -- Only replace the legacy scalar-only definitions from the pinned image.
    -- A GoTrue migration or a custom policy may already provide these helpers.
    IF body = format('selectnullif(current_setting(%L,true),'''')::%s',
                     'request.jwt.claim.' || item.claim, item.result)
       OR (item.result = 'text' AND body = format('selectnullif(current_setting(%L,true),'''')',
                                                'request.jwt.claim.' || item.claim)) THEN
      EXECUTE format($ddl$
        CREATE OR REPLACE FUNCTION auth.%I() RETURNS %s
        LANGUAGE sql STABLE SECURITY INVOKER AS $helper$
          SELECT CASE WHEN nullif(current_setting('request.jwt.claims', true), '') IS NULL
            THEN nullif(current_setting(%L, true), '')
            ELSE nullif(current_setting('request.jwt.claims', true)::jsonb ->> %L, '')
          END::%s
        $helper$
      $ddl$, item.helper, item.result, 'request.jwt.claim.' || item.claim, item.claim, item.result);
    END IF;
  END LOOP;
END
$migration$;

-- Probe as the application role and fail atomically if the recognized
-- helpers cannot resolve either format. All settings end with this transaction.
SET LOCAL ROLE authenticated;
DO $checks$
DECLARE
  example constant uuid := '789df52d-88bd-464e-ada1-429a45d27544';
BEGIN
  PERFORM set_config('request.jwt.claims', '', true);
  PERFORM set_config('request.jwt.claim.sub', '', true);
  IF auth.uid() IS NOT NULL THEN RAISE EXCEPTION 'Unexpected anonymous subject'; END IF;
  PERFORM set_config('request.jwt.claim.sub', example::text, true);
  IF auth.uid() IS DISTINCT FROM example THEN RAISE EXCEPTION 'Legacy subject unavailable'; END IF;
  PERFORM set_config('request.jwt.claim.sub', '', true);
  PERFORM set_config('request.jwt.claims', json_build_object('sub', example, 'role', 'authenticated',
                      'email', 'sbi@example.test')::text, true);
  IF auth.uid() IS DISTINCT FROM example OR auth.role() IS DISTINCT FROM 'authenticated'
     OR auth.email() IS DISTINCT FROM 'sbi@example.test' THEN
    RAISE EXCEPTION 'PostgREST JSON claims unavailable';
  END IF;
END
$checks$;
COMMIT;
