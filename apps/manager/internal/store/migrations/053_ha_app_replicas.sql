-- Only pre-migration runs inherit both counts from the immutable placement.
ALTER TABLE ha_apps ADD COLUMN rest_count INTEGER NOT NULL DEFAULT 0 CHECK(rest_count BETWEEN 0 AND 100);
ALTER TABLE ha_apps ADD COLUMN functions_count INTEGER NOT NULL DEFAULT 0 CHECK(functions_count BETWEEN 0 AND 100);
CREATE TRIGGER ha_app_replicas_reserved BEFORE INSERT ON ha_apps
WHEN NOT EXISTS (
 SELECT 1 FROM ha_primaries p JOIN ha_servers s ON s.id=p.server_id,
 json_each(s.manifest_json,'$.members') m
 WHERE p.id=NEW.primary_id AND json_extract(m.value,'$.seat')=NEW.seat
 AND NEW.rest_count BETWEEN 1 AND json_extract(m.value,'$.replicas.postgrest')
 AND NEW.functions_count BETWEEN 1 AND json_extract(m.value,'$.replicas.functions')
)
BEGIN
 SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_app_replicas_immutable BEFORE UPDATE OF rest_count,functions_count ON ha_apps
BEGIN
 SELECT RAISE(ABORT,'immutable application replicas');
END;
