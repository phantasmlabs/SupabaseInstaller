-- A K3s installation is not a Compose project or a legacy HA reservation.
CREATE TABLE k3s_social_bindings (
 id TEXT PRIMARY KEY, fingerprint BLOB NOT NULL
) STRICT;
CREATE TABLE k3s_social_login (
 project_id TEXT NOT NULL REFERENCES k3s_social_bindings(id) ON DELETE CASCADE,
 provider TEXT NOT NULL, envelope_version INTEGER NOT NULL,
 nonce BLOB NOT NULL, ciphertext BLOB NOT NULL,
 PRIMARY KEY(project_id, provider)
) STRICT;
CREATE TRIGGER k3s_social_events_drop AFTER DELETE ON k3s_social_login BEGIN
 DELETE FROM social_events WHERE scope=OLD.project_id AND 'social:'||provider=OLD.provider;
END;
