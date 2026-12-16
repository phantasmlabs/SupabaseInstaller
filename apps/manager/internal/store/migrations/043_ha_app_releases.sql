-- Before this migration selection was immutable while any app was live.
CREATE TABLE ha_app_releases (
 app_id TEXT NOT NULL REFERENCES ha_apps(id),
 server_id TEXT NOT NULL,
 name TEXT NOT NULL,
 sha256 TEXT NOT NULL,
 PRIMARY KEY(app_id,name),
 FOREIGN KEY(server_id,name,sha256) REFERENCES ha_function_versions(server_id,name,sha256)
) STRICT;
CREATE INDEX ha_release_by_version ON ha_app_releases(server_id,name,sha256);
CREATE VIEW ha_desired_releases AS
 SELECT a.id AS app_id,p.server_id,f.name,f.sha256
 FROM ha_apps a JOIN ha_primaries p ON p.id=a.primary_id
 JOIN ha_function_versions f ON f.server_id=p.server_id AND f.active=1
 WHERE a.state<>'stopped';
INSERT INTO ha_app_releases SELECT * FROM ha_desired_releases;
CREATE TRIGGER ha_capture_release AFTER INSERT ON ha_apps
BEGIN
 INSERT INTO ha_app_releases SELECT NEW.id,p.server_id,f.name,f.sha256 FROM ha_primaries p
 JOIN ha_function_versions f ON f.server_id=p.server_id AND f.active=1 WHERE p.id=NEW.primary_id;
END;
CREATE TRIGGER ha_release_stopped AFTER UPDATE OF state ON ha_apps WHEN NEW.state='stopped'
BEGIN
 DELETE FROM ha_app_releases WHERE app_id=NEW.id;
END;
CREATE TRIGGER ha_release_immutable BEFORE UPDATE ON ha_app_releases
BEGIN SELECT RAISE(ABORT,'immutable app release'); END;
CREATE TRIGGER ha_release_keep BEFORE DELETE ON ha_app_releases
WHEN EXISTS(SELECT 1 FROM ha_apps WHERE id=OLD.app_id AND state<>'stopped')
BEGIN SELECT RAISE(ABORT,'live app release'); END;

-- This authorization exists only inside the transaction changing one digest.
CREATE TABLE ha_release_change (
 server_id TEXT PRIMARY KEY REFERENCES ha_servers(id),
 name TEXT NOT NULL, previous TEXT NOT NULL, target TEXT NOT NULL CHECK(previous<>target),
 FOREIGN KEY(server_id,name,previous) REFERENCES ha_function_versions(server_id,name,sha256),
 FOREIGN KEY(server_id,name,target) REFERENCES ha_function_versions(server_id,name,sha256)
) STRICT;
DROP TRIGGER ha_function_pin_selection;
CREATE TRIGGER ha_function_pin_selection BEFORE UPDATE OF active ON ha_function_versions
WHEN (NEW.active=1 AND (SELECT count(*) FROM ha_function_versions WHERE server_id=OLD.server_id AND active=1)>=8)
 OR (EXISTS(SELECT 1 FROM ha_apps a JOIN ha_primaries p ON a.primary_id=p.id
            WHERE p.server_id=OLD.server_id AND a.state<>'stopped')
 AND NOT EXISTS(SELECT 1 FROM ha_release_change c WHERE c.server_id=OLD.server_id AND c.name=OLD.name
   AND OLD.sha256=CASE NEW.active WHEN 1 THEN c.target ELSE c.previous END))
BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER ha_gateway_release_match BEFORE INSERT ON ha_gateways
WHEN EXISTS(SELECT 1 FROM ha_apps a JOIN ha_app_releases r ON a.id=r.app_id
 JOIN ha_function_versions f ON f.server_id=r.server_id AND f.name=r.name AND f.sha256=r.sha256
 WHERE a.primary_id=NEW.primary_id AND f.active=0)
BEGIN SELECT RAISE(IGNORE); END;
