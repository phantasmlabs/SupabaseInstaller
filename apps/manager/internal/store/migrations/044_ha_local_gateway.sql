-- Legacy and all-seat routes still pin the complete application set.
ALTER TABLE ha_gateways ADD COLUMN local_only INTEGER NOT NULL DEFAULT 0 CHECK(local_only IN (0,1));
DROP TRIGGER IF EXISTS ha_gateway_pin_apps;
DROP TRIGGER IF EXISTS ha_gateway_freeze_apps;
DROP TRIGGER IF EXISTS ha_gateway_release_match;
CREATE TRIGGER ha_gateway_pin_apps BEFORE UPDATE OF state ON ha_apps
WHEN EXISTS(SELECT 1 FROM ha_gateways WHERE primary_id=OLD.primary_id AND state<>'stopped' AND (local_only=0 OR seat=OLD.seat))
BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER ha_gateway_freeze_apps BEFORE INSERT ON ha_apps
WHEN EXISTS(SELECT 1 FROM ha_gateways WHERE primary_id=NEW.primary_id AND state<>'stopped' AND (local_only=0 OR seat=NEW.seat))
BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER ha_gateway_release_match BEFORE INSERT ON ha_gateways
WHEN EXISTS(SELECT 1 FROM ha_apps a JOIN ha_app_releases r ON a.id=r.app_id
 JOIN ha_function_versions f ON f.server_id=r.server_id AND f.name=r.name AND f.sha256=r.sha256
 WHERE a.primary_id=NEW.primary_id AND (NEW.local_only=0 OR a.seat=NEW.seat) AND f.active=0)
BEGIN SELECT RAISE(IGNORE); END;
DROP TRIGGER IF EXISTS ha_gateway_no_replacement;
DROP TRIGGER IF EXISTS ha_gateway_identity_immutable;
CREATE TRIGGER ha_gateway_no_replacement
BEFORE INSERT ON ha_gateways
WHEN NEW.per_seat<>1 OR NEW.state<>'starting'
 OR EXISTS(SELECT 1 FROM ha_gateways WHERE primary_id=NEW.primary_id AND state<>'stopped' AND local_only<>NEW.local_only)
 OR EXISTS(SELECT 1 FROM ha_gateways WHERE id=NEW.id OR (primary_id=NEW.primary_id AND state<>'stopped' AND (per_seat=0 OR seat=NEW.seat)))
 OR EXISTS(SELECT 1 FROM ha_switches WHERE primary_id=NEW.primary_id AND state='switching')
 OR NOT EXISTS(SELECT 1 FROM ha_apps WHERE primary_id=NEW.primary_id AND state='running' AND seat=NEW.seat)
 OR (SELECT count(*) FROM ha_apps WHERE primary_id=NEW.primary_id AND state<>'stopped' AND (NEW.local_only=0 OR seat=NEW.seat))<>json_array_length(NEW.apps_json)
 OR EXISTS(SELECT 1 FROM ha_apps a WHERE a.primary_id=NEW.primary_id AND a.state<>'stopped' AND (NEW.local_only=0 OR a.seat=NEW.seat)
  AND (a.state<>'running' OR a.updated_at_ns>NEW.created_at_ns OR NOT EXISTS(
   SELECT 1 FROM json_each(NEW.apps_json) j WHERE json_extract(j.value,'$.id')=a.id AND json_extract(j.value,'$.seat')=a.seat)))
BEGIN
 SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_gateway_identity_immutable
BEFORE UPDATE OF id,primary_id,seat,per_seat,local_only,apps_json,created_at_ns ON ha_gateways
BEGIN
 SELECT RAISE(ABORT,'immutable HA gateway identity');
END;
