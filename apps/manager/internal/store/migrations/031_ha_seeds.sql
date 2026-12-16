-- A failed or interrupted seed may already have produced PostgreSQL data.
-- Keep its identity even after the original etcd containers are stopped.
CREATE TABLE ha_seeds (
  id TEXT PRIMARY KEY CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
  server_id TEXT NOT NULL UNIQUE REFERENCES ha_servers(id) CHECK(server_id<>id),
  dcs_id TEXT NOT NULL REFERENCES ha_dcs(id) CHECK(dcs_id<>id),
  workspace_id TEXT NOT NULL REFERENCES ha_workspaces(id) CHECK(workspace_id<>id),
  manifest_sha256 TEXT NOT NULL CHECK(length(manifest_sha256)=64 AND manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
  state TEXT NOT NULL CHECK(state IN ('initializing','initialized')),
  -- PostgreSQL system identifiers are unsigned 64-bit integers. Preserve
  -- their full range without SQLite signed-integer or JSON float conversion.
  system_id TEXT NOT NULL,
  created_at_ns INTEGER NOT NULL,
  updated_at_ns INTEGER NOT NULL CHECK(updated_at_ns>=created_at_ns),
  CHECK((state='initializing' AND system_id='') OR
        (state='initialized' AND length(system_id) BETWEEN 1 AND 20
         AND system_id NOT GLOB '*[^0-9]*' AND substr(system_id,1,1)<>'0'
         AND (length(system_id)<20 OR system_id<='18446744073709551615')))
) STRICT;

CREATE TRIGGER ha_seed_no_replacement
BEFORE INSERT ON ha_seeds
WHEN NEW.state<>'initializing'
  OR EXISTS(SELECT 1 FROM ha_seeds WHERE id=NEW.id OR server_id=NEW.server_id)
  OR NOT EXISTS(
    SELECT 1 FROM ha_dcs d JOIN ha_workspaces w ON w.id=d.workspace_id
      JOIN ha_servers s ON s.id=d.server_id JOIN ha_trusts t ON t.id=d.trust_id
    WHERE d.id=NEW.dcs_id AND d.server_id=NEW.server_id AND d.state='running'
      AND d.manifest_sha256=NEW.manifest_sha256 AND d.workspace_id=NEW.workspace_id
      AND w.state='ready' AND s.state='prepared' AND t.state='installed')
BEGIN
  SELECT RAISE(IGNORE);
END;

CREATE TRIGGER ha_seed_identity_immutable
BEFORE UPDATE OF id,server_id,dcs_id,workspace_id,manifest_sha256,created_at_ns ON ha_seeds
BEGIN
  SELECT RAISE(ABORT,'immutable HA seed identity');
END;
CREATE TRIGGER ha_seed_complete_once
BEFORE UPDATE ON ha_seeds
WHEN OLD.state<>'initializing' OR NEW.state<>'initialized' OR NEW.updated_at_ns<OLD.updated_at_ns
BEGIN
  SELECT RAISE(ABORT,'invalid HA seed transition');
END;
CREATE TRIGGER ha_seed_keep_identity
BEFORE DELETE ON ha_seeds
BEGIN
  SELECT RAISE(ABORT,'HA seed identity cannot be reused');
END;

-- Keeping this workspace ready also pins the server and its key envelope
-- through ha_workspace_before_server_retirement. Trust can still rotate.
CREATE TRIGGER ha_seed_pin_workspace
BEFORE UPDATE OF state ON ha_workspaces
WHEN EXISTS(SELECT 1 FROM ha_seeds WHERE server_id=OLD.server_id AND workspace_id=OLD.id)
BEGIN
  SELECT RAISE(IGNORE);
END;
