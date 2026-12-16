ALTER TABLE ha_apps ADD COLUMN auth_count INTEGER NOT NULL DEFAULT 0 CHECK(auth_count BETWEEN 0 AND 100);
ALTER TABLE ha_apps ADD COLUMN storage_count INTEGER NOT NULL DEFAULT 0 CHECK(storage_count BETWEEN 0 AND 100);
ALTER TABLE ha_apps ADD COLUMN supavisor_count INTEGER NOT NULL DEFAULT 0 CHECK(supavisor_count BETWEEN 0 AND 100);
ALTER TABLE ha_apps ADD COLUMN storage_backend TEXT NOT NULL DEFAULT '';
CREATE TRIGGER ha_app_services_immutable
BEFORE UPDATE OF auth_count,storage_count,supavisor_count,storage_backend ON ha_apps
BEGIN
 SELECT RAISE(ABORT,'immutable application services');
END;
CREATE TRIGGER ha_app_shared_storage BEFORE INSERT ON ha_apps
WHEN NEW.storage_count>0 AND EXISTS(SELECT 1 FROM ha_apps a WHERE a.primary_id=NEW.primary_id AND a.state<>'stopped' AND a.storage_count>0 AND a.storage_backend<>NEW.storage_backend)
BEGIN
 SELECT RAISE(IGNORE);
END;
