-- A single durable drain owner per server. The checkpoint pins the original
-- request as well as replacement IDs so a different batch cannot resume it.
CREATE TABLE ha_scale_batches (
 server_id TEXT PRIMARY KEY REFERENCES ha_servers(id),
 primary_id TEXT NOT NULL REFERENCES ha_primaries(id),
 checkpoint TEXT NOT NULL CHECK(json_valid(checkpoint))
) STRICT;
CREATE TRIGGER ha_scale_freeze_release BEFORE INSERT ON ha_release_change
WHEN EXISTS (SELECT 1 FROM ha_scale_batches WHERE server_id=NEW.server_id)
BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER ha_scale_freeze_active BEFORE UPDATE OF active ON ha_function_versions
WHEN EXISTS (SELECT 1 FROM ha_scale_batches WHERE server_id=NEW.server_id)
BEGIN SELECT RAISE(IGNORE); END;
-- A retired primary cannot be resumed, and its historical request must
-- never authorize changes on a later primary.
CREATE TRIGGER ha_scale_retired AFTER UPDATE OF state ON ha_primaries
WHEN NEW.state='stopped'
BEGIN DELETE FROM ha_scale_batches WHERE primary_id=NEW.id; END;
