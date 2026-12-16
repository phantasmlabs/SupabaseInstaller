-- An application belongs to one placement and primary run. The current leader
-- can change without replacing the application or its deployment identity.
CREATE TABLE ha_apps (
 id TEXT PRIMARY KEY CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
 primary_id TEXT NOT NULL REFERENCES ha_primaries(id) CHECK(primary_id<>id),
 seat TEXT NOT NULL CHECK(seat IN ('A','B','C')),
 state TEXT NOT NULL CHECK(state IN ('starting','running','stopping','stopped')),
 created_at_ns INTEGER NOT NULL,
 updated_at_ns INTEGER NOT NULL CHECK(updated_at_ns>=created_at_ns)
) STRICT;
CREATE UNIQUE INDEX ha_app_active ON ha_apps(primary_id,seat) WHERE state<>'stopped';
CREATE TRIGGER ha_app_no_replacement
BEFORE INSERT ON ha_apps
WHEN NEW.state<>'starting'
 OR EXISTS(SELECT 1 FROM ha_apps WHERE id=NEW.id OR
           (primary_id=NEW.primary_id AND seat=NEW.seat AND state<>'stopped'))
 OR (SELECT count(*) FROM ha_standbys WHERE primary_id=NEW.primary_id AND state='running' AND updated_at_ns<=NEW.created_at_ns)<>2
 OR (SELECT count(*) FROM ha_writers WHERE primary_id=NEW.primary_id AND state='running' AND updated_at_ns<=NEW.created_at_ns)<2
 OR EXISTS(
   SELECT 1 FROM ha_primaries r JOIN ha_servers s ON s.id=r.server_id,
        json_each(s.manifest_json,'$.members') m
   WHERE r.id=NEW.primary_id AND json_extract(m.value,'$.ports.writer')>0
     AND NOT EXISTS(SELECT 1 FROM ha_writers w
                    WHERE w.primary_id=r.id AND w.seat=json_extract(m.value,'$.seat')
                      AND w.state='running' AND w.updated_at_ns<=NEW.created_at_ns))
 OR EXISTS(SELECT 1 FROM ha_switches WHERE primary_id=NEW.primary_id AND state='switching')
BEGIN
 SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_app_identity_immutable
BEFORE UPDATE OF id,primary_id,seat,created_at_ns ON ha_apps
BEGIN
 SELECT RAISE(ABORT,'immutable HA app identity');
END;
CREATE TRIGGER ha_app_transition
BEFORE UPDATE ON ha_apps
WHEN NEW.updated_at_ns<OLD.updated_at_ns OR NOT (
 (OLD.state='starting' AND NEW.state IN ('running','stopping')) OR
 (OLD.state='running' AND NEW.state='stopping') OR
 (OLD.state='stopping' AND NEW.state='stopped'))
BEGIN
 SELECT RAISE(ABORT,'invalid HA app transition');
END;
CREATE TRIGGER ha_app_keep_identity
BEFORE DELETE ON ha_apps
BEGIN
 SELECT RAISE(ABORT,'HA app identity cannot be reused');
END;
-- Pin all writers until all applications have acknowledged shutdown,
-- including the case where an Agent has lost the initial start reply.
CREATE TRIGGER ha_app_pin_writers
BEFORE UPDATE OF state ON ha_writers
WHEN EXISTS(SELECT 1 FROM ha_apps WHERE primary_id=OLD.primary_id AND state<>'stopped')
BEGIN
 SELECT RAISE(IGNORE);
END;
