-- Only for the disposable, empty PG17 joint controller fixture.
-- Run before the pinned tenant dump. The isolated bootstrap owner never logs in.
\set ON_ERROR_STOP on
BEGIN;
CREATE ROLE supabase_admin NOLOGIN SUPERUSER;
CREATE ROLE anon NOLOGIN;
CREATE ROLE authenticated NOLOGIN;
CREATE ROLE service_role NOLOGIN;
CREATE ROLE dashboard_user NOLOGIN;
GRANT anon, authenticated, service_role TO supabase_admin WITH ADMIN OPTION;
CREATE SCHEMA extensions;
CREATE SCHEMA auth;
CREATE FUNCTION auth.uid() RETURNS uuid LANGUAGE sql STABLE AS $$
    SELECT (nullif(current_setting('request.jwt.claims', true), '')::jsonb->>'sub')::uuid
$$;
GRANT USAGE ON SCHEMA auth, public TO authenticated;
CREATE TABLE public.events (
    id int PRIMARY KEY,
    owner_id uuid NOT NULL
);
ALTER TABLE public.events ENABLE ROW LEVEL SECURITY;
GRANT SELECT ON public.events TO authenticated;
CREATE POLICY read_own ON public.events FOR SELECT TO authenticated USING (owner_id = auth.uid());
CREATE ROLE lab_client LOGIN NOINHERIT;
GRANT authenticated TO lab_client;
GRANT USAGE ON SCHEMA public TO lab_client;
GRANT INSERT ON public.events TO lab_client;
CREATE POLICY inject_events ON public.events FOR INSERT TO lab_client WITH CHECK (true);
CREATE PUBLICATION supabase_realtime FOR TABLE public.events;
COMMIT;
SET ROLE supabase_admin;
