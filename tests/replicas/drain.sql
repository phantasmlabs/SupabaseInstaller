-- This allow-list applies only to the lab's three internal PostgREST peers.
-- The test controller alone writes it. A restarted peer is initially excluded.
CREATE TABLE public.lab_ready (peer inet PRIMARY KEY);
REVOKE ALL ON public.lab_ready FROM PUBLIC, anon, authenticated, service_role;
CREATE FUNCTION public.ready() RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = pg_catalog AS $$
BEGIN
  IF NOT EXISTS (SELECT FROM public.lab_ready WHERE peer = inet_client_addr()) THEN
    RAISE sqlstate 'PT503' USING message = 'draining';
  END IF;
  RETURN true;
END;
$$;
REVOKE EXECUTE ON FUNCTION public.ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.ready() TO anon;
