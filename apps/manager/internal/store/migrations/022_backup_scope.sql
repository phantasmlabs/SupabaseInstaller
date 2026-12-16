-- Existing jobs and their signed manifests are database-only, including
-- requests still queued or running at upgrade time.
ALTER TABLE database_backups ADD COLUMN scope TEXT NOT NULL DEFAULT ''
  CHECK (scope IN ('', 'local'));

CREATE TRIGGER immutable_database_backup_scope BEFORE UPDATE OF scope ON database_backups
WHEN OLD.scope <> NEW.scope
BEGIN SELECT RAISE(ABORT,'immutable database backup scope'); END;
