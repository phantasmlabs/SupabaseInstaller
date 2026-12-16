-- Existing application pins must retain their original identity for cleanup.
ALTER TABLE ha_apps ADD COLUMN require_jwt INTEGER NOT NULL DEFAULT 0 CHECK(require_jwt IN (0,1));
CREATE TRIGGER ha_app_jwt_immutable
BEFORE UPDATE OF require_jwt ON ha_apps
BEGIN
 SELECT RAISE(ABORT,'immutable application authentication mode');
END;
CREATE TRIGGER ha_app_jwt_selection
BEFORE INSERT ON ha_apps
WHEN NEW.require_jwt <> EXISTS(
 SELECT 1 FROM ha_primaries p JOIN ha_function_versions f ON f.server_id=p.server_id
 WHERE p.id=NEW.primary_id AND f.active=1
) OR EXISTS(SELECT 1 FROM ha_apps b WHERE b.primary_id=NEW.primary_id AND b.state<>'stopped' AND b.require_jwt<>NEW.require_jwt)
BEGIN
 SELECT RAISE(IGNORE);
END;
