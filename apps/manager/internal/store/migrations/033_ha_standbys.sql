-- Each seat has at most one active run. A stopped run keeps its identity so
-- delayed requests cannot affect a new clone or restart on the same seat.
CREATE TABLE ha_standbys (
 id TEXT PRIMARY KEY CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
 primary_id TEXT NOT NULL REFERENCES ha_primaries(id) CHECK(primary_id<>id),
 seat TEXT NOT NULL CHECK(seat IN ('B','C')),
 state TEXT NOT NULL CHECK(state IN ('starting','running','stopping','stopped')),
 created_at_ns INTEGER NOT NULL,
 updated_at_ns INTEGER NOT NULL CHECK(updated_at_ns>=created_at_ns)
) STRICT;
CREATE UNIQUE INDEX ha_standby_active ON ha_standbys(primary_id,seat) WHERE state<>'stopped';
CREATE TRIGGER ha_standby_no_replacement
BEFORE INSERT ON ha_standbys
WHEN NEW.state<>'starting'
 OR EXISTS(SELECT 1 FROM ha_standbys WHERE id=NEW.id OR
           (primary_id=NEW.primary_id AND seat=NEW.seat AND state<>'stopped'))
 OR NOT EXISTS (SELECT 1 FROM ha_primaries WHERE id=NEW.primary_id AND state='running' AND updated_at_ns<=NEW.created_at_ns)
BEGIN
 SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_standby_identity_immutable
BEFORE UPDATE OF id,primary_id,seat,created_at_ns ON ha_standbys
BEGIN
 SELECT RAISE(ABORT,'immutable HA standby identity');
END;
CREATE TRIGGER ha_standby_transition
BEFORE UPDATE ON ha_standbys
WHEN NEW.updated_at_ns<OLD.updated_at_ns OR NOT (
 (OLD.state='starting' AND NEW.state IN ('running','stopping')) OR
 (OLD.state='running' AND NEW.state='stopping') OR
 (OLD.state='stopping' AND NEW.state='stopped'))
BEGIN
 SELECT RAISE(ABORT,'invalid HA standby transition');
END;
CREATE TRIGGER ha_standby_keep_identity
BEFORE DELETE ON ha_standbys
BEGIN
 SELECT RAISE(ABORT,'HA standby identity cannot be reused');
END;
CREATE TRIGGER ha_standby_pin_primary
BEFORE UPDATE OF state ON ha_primaries
WHEN EXISTS(SELECT 1 FROM ha_standbys WHERE primary_id=OLD.id AND state<>'stopped')
BEGIN
 SELECT RAISE(IGNORE);
END;
