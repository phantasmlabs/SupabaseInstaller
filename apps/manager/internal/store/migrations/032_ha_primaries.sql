-- The seed identifies the database across reboots. The DCS operation can
-- change between starts, so each start pins its own quorum until shutdown.
CREATE TABLE ha_primaries (
  id TEXT PRIMARY KEY CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
  server_id TEXT NOT NULL REFERENCES ha_servers(id) CHECK(server_id<>id),
  seed_id TEXT NOT NULL REFERENCES ha_seeds(id) CHECK(seed_id<>id),
  dcs_id TEXT NOT NULL REFERENCES ha_dcs(id) CHECK(dcs_id<>id),
  state TEXT NOT NULL CHECK(state IN ('starting','running','stopping','stopped')),
  created_at_ns INTEGER NOT NULL,
  updated_at_ns INTEGER NOT NULL CHECK(updated_at_ns>=created_at_ns)
) STRICT;
CREATE UNIQUE INDEX ha_primary_active ON ha_primaries(server_id) WHERE state<>'stopped';

CREATE TRIGGER ha_primary_no_replacement
BEFORE INSERT ON ha_primaries
WHEN NEW.state<>'starting'
  OR EXISTS(SELECT 1 FROM ha_primaries WHERE id=NEW.id OR (server_id=NEW.server_id AND state<>'stopped'))
  OR NOT EXISTS (
    SELECT 1 FROM ha_seeds p JOIN ha_dcs d ON d.server_id=p.server_id
    WHERE p.id=NEW.seed_id AND p.server_id=NEW.server_id AND p.state='initialized'
      AND d.id=NEW.dcs_id AND d.state='running' AND d.workspace_id=p.workspace_id
      AND d.manifest_sha256=p.manifest_sha256
      AND NEW.created_at_ns>=p.updated_at_ns AND NEW.created_at_ns>=d.updated_at_ns)
BEGIN
  SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_primary_identity_immutable
BEFORE UPDATE OF id,server_id,seed_id,dcs_id,created_at_ns ON ha_primaries
BEGIN
  SELECT RAISE(ABORT,'immutable HA primary identity');
END;
CREATE TRIGGER ha_primary_transition
BEFORE UPDATE ON ha_primaries
WHEN NEW.updated_at_ns<OLD.updated_at_ns OR NOT (
  (OLD.state='starting' AND NEW.state IN ('running','stopping')) OR
  (OLD.state='running' AND NEW.state='stopping') OR
  (OLD.state='stopping' AND NEW.state='stopped'))
BEGIN
  SELECT RAISE(ABORT,'invalid HA primary transition');
END;
CREATE TRIGGER ha_primary_keep_identity
BEFORE DELETE ON ha_primaries
BEGIN
  SELECT RAISE(ABORT,'HA primary identity cannot be reused');
END;
CREATE TRIGGER ha_primary_pin_dcs
BEFORE UPDATE OF state ON ha_dcs
WHEN EXISTS(SELECT 1 FROM ha_primaries WHERE dcs_id=OLD.id AND state<>'stopped')
BEGIN
  SELECT RAISE(IGNORE);
END;
