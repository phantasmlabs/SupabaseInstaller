-- Freeze the exact application set until the Agent confirms removal.
CREATE TABLE ha_gateways (
 id TEXT PRIMARY KEY CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
 primary_id TEXT NOT NULL REFERENCES ha_primaries(id) CHECK(primary_id<>id),
 seat TEXT NOT NULL CHECK(seat IN ('A','B','C')),
 apps_json TEXT NOT NULL CHECK(json_valid(apps_json) AND json_type(apps_json)='array' AND json_array_length(apps_json) BETWEEN 1 AND 3),
 state TEXT NOT NULL CHECK(state IN ('starting','running','stopping','stopped')),
 created_at_ns INTEGER NOT NULL,
 updated_at_ns INTEGER NOT NULL CHECK(updated_at_ns>=created_at_ns)
) STRICT;
CREATE UNIQUE INDEX ha_gateway_active ON ha_gateways(primary_id) WHERE state<>'stopped';
CREATE TRIGGER ha_gateway_no_replacement
BEFORE INSERT ON ha_gateways
WHEN NEW.state<>'starting'
 OR EXISTS(SELECT 1 FROM ha_gateways WHERE id=NEW.id OR (primary_id=NEW.primary_id AND state<>'stopped'))
 OR EXISTS(SELECT 1 FROM ha_switches WHERE primary_id=NEW.primary_id AND state='switching')
 OR NOT EXISTS(SELECT 1 FROM ha_apps WHERE primary_id=NEW.primary_id AND state='running' AND seat=NEW.seat)
 OR (SELECT count(*) FROM ha_apps WHERE primary_id=NEW.primary_id AND state<>'stopped')<>json_array_length(NEW.apps_json)
 OR EXISTS(SELECT 1 FROM ha_apps a WHERE a.primary_id=NEW.primary_id AND a.state<>'stopped'
  AND (a.state<>'running' OR a.updated_at_ns>NEW.created_at_ns OR NOT EXISTS(
   SELECT 1 FROM json_each(NEW.apps_json) j WHERE json_extract(j.value,'$.id')=a.id AND json_extract(j.value,'$.seat')=a.seat)))
BEGIN
 SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_gateway_identity_immutable
BEFORE UPDATE OF id,primary_id,seat,apps_json,created_at_ns ON ha_gateways
BEGIN
 SELECT RAISE(ABORT,'immutable HA gateway identity');
END;
CREATE TRIGGER ha_gateway_transition
BEFORE UPDATE ON ha_gateways
WHEN NEW.updated_at_ns<OLD.updated_at_ns OR NOT (
 (OLD.state='starting' AND NEW.state IN ('running','stopping')) OR
 (OLD.state='running' AND NEW.state='stopping') OR
 (OLD.state='stopping' AND NEW.state='stopped'))
BEGIN
 SELECT RAISE(ABORT,'invalid HA gateway transition');
END;
CREATE TRIGGER ha_gateway_keep_identity
BEFORE DELETE ON ha_gateways
BEGIN
 SELECT RAISE(ABORT,'HA gateway identity cannot be reused');
END;
CREATE TRIGGER ha_gateway_pin_apps
BEFORE UPDATE OF state ON ha_apps
WHEN EXISTS(SELECT 1 FROM ha_gateways WHERE primary_id=OLD.primary_id AND state<>'stopped')
BEGIN
 SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_gateway_freeze_apps
BEFORE INSERT ON ha_apps
WHEN EXISTS(SELECT 1 FROM ha_gateways WHERE primary_id=NEW.primary_id AND state<>'stopped')
BEGIN
 SELECT RAISE(IGNORE);
END;
