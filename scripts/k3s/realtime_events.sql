-- Applied only by the explicitly confirmed, project-bound event installer.
-- No existing tables, publication memberships or business triggers are changed.
CREATE SCHEMA sbi_event_log;
REVOKE ALL ON SCHEMA sbi_event_log FROM PUBLIC, anon, authenticated, service_role;
CREATE TABLE sbi_event_log.heads (
    recipient uuid PRIMARY KEY,
    position bigint NOT NULL DEFAULT 0 CHECK(position >= 0)
);
CREATE TABLE sbi_event_log.events (
    recipient uuid NOT NULL REFERENCES sbi_event_log.heads(recipient),
    position bigint NOT NULL CHECK(position > 0),
    event_id uuid NOT NULL,
    topic text NOT NULL CHECK(topic ~ '^[a-z][a-z0-9._-]{0,63}$'),
    payload jsonb NOT NULL CHECK(jsonb_typeof(payload)='object' AND octet_length(payload::text)<=65536),
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY(recipient,position),
    UNIQUE(recipient,event_id)
);
REVOKE ALL ON sbi_event_log.events, sbi_event_log.heads FROM PUBLIC,anon,authenticated,service_role;
ALTER TABLE sbi_event_log.heads ENABLE ROW LEVEL SECURITY;
ALTER TABLE sbi_event_log.events ENABLE ROW LEVEL SECURITY;
CREATE POLICY recipient_only ON sbi_event_log.events FOR SELECT TO authenticated
    USING (recipient=auth.uid());
GRANT USAGE ON SCHEMA sbi_event_log TO authenticated;
GRANT SELECT ON sbi_event_log.events TO authenticated;

-- Serialize by recipient inside the business transaction. A sequence or
-- timestamp alone can let a later commit hide an earlier uncommitted event.
CREATE FUNCTION public.sbi_publish_event(p_recipient uuid,p_event_id uuid,p_topic text,p_payload jsonb)
RETURNS text LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $emit$
DECLARE existing sbi_event_log.events%ROWTYPE;
        cursor_value bigint;
BEGIN
    INSERT INTO sbi_event_log.heads(recipient) VALUES(p_recipient) ON CONFLICT DO NOTHING;
    SELECT position INTO STRICT cursor_value FROM sbi_event_log.heads
        WHERE recipient=p_recipient FOR UPDATE;
    SELECT * INTO existing FROM sbi_event_log.events WHERE recipient=p_recipient AND event_id=p_event_id;
    IF FOUND THEN
        IF existing.topic IS DISTINCT FROM p_topic OR existing.payload IS DISTINCT FROM p_payload THEN
            RAISE EXCEPTION 'event identity conflict' USING ERRCODE='23505';
        END IF;
        RETURN existing.position::text;
    END IF;
    cursor_value := cursor_value+1;
    INSERT INTO sbi_event_log.events(recipient,position,event_id,topic,payload)
       VALUES(p_recipient,cursor_value,p_event_id,p_topic,p_payload);
    UPDATE sbi_event_log.heads SET position=cursor_value WHERE recipient=p_recipient;
    RETURN cursor_value::text;
END;
$emit$;
-- The Supabase image grants postgres EXECUTE by default in public. Restrict
-- only these new RPCs, in the same transaction, before checking their ACLs.
REVOKE ALL ON FUNCTION public.sbi_publish_event(uuid,uuid,text,jsonb) FROM PUBLIC,postgres,anon,authenticated,service_role;
GRANT EXECUTE ON FUNCTION public.sbi_publish_event(uuid,uuid,text,jsonb) TO service_role;

CREATE FUNCTION public.sbi_read_events(p_recipient uuid,p_after text DEFAULT '0',p_previous uuid DEFAULT NULL,p_limit integer DEFAULT 100)
RETURNS TABLE(cursor_value text,event_id uuid,topic text,payload jsonb,recorded_at timestamptz)
LANGUAGE plpgsql SECURITY INVOKER STABLE SET search_path=pg_catalog AS $read$
DECLARE recipient_id uuid:=auth.uid();
BEGIN
    IF recipient_id IS NULL OR recipient_id IS DISTINCT FROM p_recipient OR p_after IS NULL OR p_after !~ '^(0|[1-9][0-9]{0,18})$'
        OR p_limit IS NULL OR p_limit NOT BETWEEN 1 AND 200 THEN
        RAISE EXCEPTION 'invalid event cursor or recipient' USING ERRCODE='22023';
    END IF;
    IF p_after='0' AND p_previous IS NOT NULL OR p_after<>'0' AND NOT EXISTS(SELECT FROM sbi_event_log.events e
        WHERE e.recipient=recipient_id AND e.position=p_after::bigint AND e.event_id=p_previous) THEN
        RAISE EXCEPTION 'cursor does not belong to this history' USING ERRCODE='22023';
    END IF;
    RETURN QUERY SELECT e.position::text,e.event_id,e.topic,e.payload,e.recorded_at
      FROM sbi_event_log.events e WHERE e.recipient=recipient_id AND e.position>p_after::bigint
      ORDER BY e.position LIMIT p_limit;
END;
$read$;
REVOKE ALL ON FUNCTION public.sbi_read_events(uuid,text,uuid,integer) FROM PUBLIC,postgres,anon,authenticated,service_role;
GRANT EXECUTE ON FUNCTION public.sbi_read_events(uuid,text,uuid,integer) TO authenticated;
NOTIFY pgrst, 'reload schema';
