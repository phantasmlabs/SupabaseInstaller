-- A separate, terminal authorization. Runtime cleanup alone never unlocks data.
CREATE TABLE ha_data_purges (
 server_id TEXT PRIMARY KEY REFERENCES ha_servers(id),
 hold_id TEXT NOT NULL UNIQUE,
 run_id TEXT NOT NULL UNIQUE REFERENCES ha_dcs(id),
 workspace_id TEXT NOT NULL UNIQUE REFERENCES ha_workspaces(id),
 seed_id TEXT NOT NULL UNIQUE REFERENCES ha_seeds(id),
 receipts INTEGER NOT NULL DEFAULT 0 CHECK(receipts BETWEEN 0 AND 7)
) STRICT;

DROP TRIGGER ha_seed_pin_workspace;
CREATE TRIGGER ha_seed_pin_workspace
BEFORE UPDATE OF state ON ha_workspaces
WHEN EXISTS(SELECT 1 FROM ha_seeds WHERE server_id=OLD.server_id AND workspace_id=OLD.id)
 AND NOT EXISTS(SELECT 1 FROM ha_data_purges p JOIN ha_maintenance h
 ON h.server_id=p.server_id AND h.id=p.hold_id AND h.run_id=p.run_id
 WHERE p.server_id=OLD.server_id AND p.workspace_id=OLD.id AND p.receipts=7)
BEGIN
 SELECT RAISE(IGNORE);
END;
