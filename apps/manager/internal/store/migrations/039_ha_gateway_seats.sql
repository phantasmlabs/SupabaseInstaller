-- Existing operations keep their original container identity and must be
-- stopped before any per-seat operation is admitted for this primary.
ALTER TABLE ha_gateways ADD COLUMN per_seat INTEGER NOT NULL DEFAULT 0 CHECK(per_seat IN (0,1));
DROP INDEX ha_gateway_active;
CREATE UNIQUE INDEX ha_gateway_active ON ha_gateways(primary_id,seat) WHERE state<>'stopped';
DROP TRIGGER ha_gateway_no_replacement;
DROP TRIGGER ha_gateway_identity_immutable;
CREATE TRIGGER ha_gateway_no_replacement
BEFORE INSERT ON ha_gateways
WHEN NEW.per_seat<>1 OR NEW.state<>'starting'
 OR EXISTS(SELECT 1 FROM ha_gateways WHERE id=NEW.id OR (primary_id=NEW.primary_id AND state<>'stopped' AND (per_seat=0 OR seat=NEW.seat)))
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
BEFORE UPDATE OF id,primary_id,seat,per_seat,apps_json,created_at_ns ON ha_gateways
BEGIN
 SELECT RAISE(ABORT,'immutable HA gateway identity');
END;
