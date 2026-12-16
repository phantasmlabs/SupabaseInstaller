-- Do not change active receipts when the operator edits the environment.
CREATE TABLE ha_auth_origins (
 app_id TEXT PRIMARY KEY REFERENCES ha_apps(id) ON DELETE CASCADE,
 api TEXT NOT NULL, site TEXT NOT NULL
) STRICT;
CREATE TABLE ha_social_login (
 server_id TEXT NOT NULL REFERENCES ha_servers(id) ON DELETE CASCADE,
 provider TEXT NOT NULL, envelope_version INTEGER NOT NULL,
 nonce BLOB NOT NULL, ciphertext BLOB NOT NULL,
 PRIMARY KEY(server_id,provider)
) STRICT;
CREATE TRIGGER ha_social_retire AFTER UPDATE OF state ON ha_servers
WHEN NEW.state='retired' BEGIN
 DELETE FROM ha_social_login WHERE server_id=NEW.id;
END;
