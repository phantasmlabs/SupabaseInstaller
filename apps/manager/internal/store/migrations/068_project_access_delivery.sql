-- A directory role is an upper bound. Only an explicit project grant gives access.
ALTER TABLE admins ADD COLUMN access_revision INTEGER NOT NULL DEFAULT 0 CHECK(access_revision >= 0);
CREATE TABLE manager_project_access (
 admin_id TEXT NOT NULL REFERENCES admins(id) ON DELETE CASCADE,
 project TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('cluster','compose')),
 role TEXT NOT NULL CHECK(role IN ('viewer','auditor')),
 PRIMARY KEY(admin_id,project)
) STRICT;
-- Before 068 staff routes could only see the one bound cluster. Never
-- infer a Compose grant or choose a binding from an ambiguous catalog.
INSERT INTO manager_project_access(admin_id,project,kind,role)
 SELECT a.id,b.id,'cluster',a.role FROM admins a CROSS JOIN k3s_social_bindings b
 WHERE a.role IN ('viewer','auditor') AND (SELECT count(*) FROM k3s_social_bindings)=1
 AND length(b.fingerprint)=32 AND b.id GLOB 'ha.k3s-*'
 AND NOT EXISTS(SELECT 1 FROM projects p WHERE p.id=b.id);
CREATE TRIGGER project_access_compose_drop AFTER DELETE ON projects BEGIN
 DELETE FROM manager_project_access WHERE kind='compose' AND project=OLD.id;
END;
CREATE TRIGGER project_access_cluster_drop AFTER DELETE ON k3s_social_bindings BEGIN
 DELETE FROM manager_project_access WHERE kind='cluster' AND project=OLD.id;
END;
ALTER TABLE cluster_alert_policy ADD COLUMN connections_pct INTEGER NOT NULL DEFAULT 90 CHECK(connections_pct BETWEEN 1 AND 100);
ALTER TABLE cluster_alert_policy ADD COLUMN lag_mib INTEGER NOT NULL DEFAULT 64 CHECK(lag_mib BETWEEN 1 AND 1048576);
ALTER TABLE cluster_alert_policy ADD COLUMN disk_pct INTEGER NOT NULL DEFAULT 10 CHECK(disk_pct BETWEEN 1 AND 100);
ALTER TABLE cluster_alert_policy ADD COLUMN cert_days INTEGER NOT NULL DEFAULT 14 CHECK(cert_days BETWEEN 1 AND 365);
ALTER TABLE cluster_alert_policy ADD COLUMN error_pct INTEGER NOT NULL DEFAULT 1 CHECK(error_pct BETWEEN 1 AND 100);
ALTER TABLE cluster_alert_policy ADD COLUMN backup_hours INTEGER NOT NULL DEFAULT 24 CHECK(backup_hours BETWEEN 1 AND 8760);
ALTER TABLE cluster_alert_policy ADD COLUMN storage_jobs INTEGER NOT NULL DEFAULT 0 CHECK(storage_jobs BETWEEN 0 AND 1000000);
CREATE TABLE cluster_alert_delivery (
 project TEXT PRIMARY KEY REFERENCES k3s_social_bindings(id) ON DELETE CASCADE,
 revision INTEGER NOT NULL CHECK(revision>0),
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 envelope_version INTEGER, nonce BLOB, ciphertext BLOB,
 CHECK((enabled=1 AND envelope_version IS NOT NULL AND nonce IS NOT NULL AND ciphertext IS NOT NULL)
 OR (enabled=0 AND envelope_version IS NULL AND nonce IS NULL AND ciphertext IS NULL))
) STRICT;
