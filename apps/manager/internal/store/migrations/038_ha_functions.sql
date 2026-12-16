-- One immutable ciphertext per server, function and source digest. Only the
-- selection is mutable, and only while no application can use the old version.
CREATE TABLE ha_function_versions (
 server_id TEXT NOT NULL REFERENCES ha_servers(id),
 name TEXT NOT NULL CHECK(length(name) BETWEEN 1 AND 63 AND name NOT IN ('main','health')
     AND name NOT GLOB '*[^a-z0-9-]*' AND name NOT LIKE '-%' AND name NOT LIKE '%-'),
 sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
 ciphertext BLOB NOT NULL CHECK(length(ciphertext) BETWEEN 1 AND 24576),
 created_at_ns INTEGER NOT NULL CHECK(created_at_ns>0),
 active INTEGER NOT NULL DEFAULT 0 CHECK(active IN (0,1)),
 PRIMARY KEY(server_id,name,sha256)
) STRICT;
CREATE UNIQUE INDEX ha_function_active ON ha_function_versions(server_id,name) WHERE active=1;

CREATE TRIGGER ha_function_stage
BEFORE INSERT ON ha_function_versions
WHEN NEW.active<>0
 OR NOT EXISTS(SELECT 1 FROM ha_servers WHERE id=NEW.server_id AND state='prepared')
 OR EXISTS(SELECT 1 FROM ha_function_versions WHERE server_id=NEW.server_id AND name=NEW.name AND sha256=NEW.sha256)
 OR (SELECT count(*) FROM ha_function_versions WHERE server_id=NEW.server_id)>=64
BEGIN
 SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_function_immutable
BEFORE UPDATE OF server_id,name,sha256,created_at_ns,ciphertext ON ha_function_versions
BEGIN
 SELECT RAISE(ABORT,'immutable HA function version');
END;
CREATE TRIGGER ha_function_pin_selection
BEFORE UPDATE OF active ON ha_function_versions
WHEN EXISTS(SELECT 1 FROM ha_apps a JOIN ha_primaries p ON a.primary_id=p.id
            WHERE p.server_id=OLD.server_id AND a.state<>'stopped')
 OR (NEW.active=1 AND (SELECT count(*) FROM ha_function_versions WHERE server_id=OLD.server_id AND active=1)>=8)
BEGIN
 SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_function_keep_version
BEFORE DELETE ON ha_function_versions
WHEN EXISTS(SELECT 1 FROM ha_servers WHERE id=OLD.server_id AND state='prepared')
BEGIN
 SELECT RAISE(ABORT,'HA function version still owned');
END;
CREATE TRIGGER ha_function_retire
AFTER UPDATE OF state ON ha_servers WHEN NEW.state='retired'
BEGIN
 DELETE FROM ha_function_versions WHERE server_id=NEW.id;
END;
