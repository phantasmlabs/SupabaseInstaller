-- The backup belongs to an immutable project identity, never to a reused
-- slug. Keep the index and operation history when removing a live project.
CREATE TABLE database_backups (
  operation_id TEXT PRIMARY KEY REFERENCES operations(id),
  project_id TEXT NOT NULL,
  slug TEXT NOT NULL,
  revision INTEGER NOT NULL CHECK (revision > 0),
  manifest_json TEXT CHECK (manifest_json IS NULL OR json_valid(manifest_json)),
  created_at TEXT NOT NULL
) STRICT;
CREATE INDEX database_backups_by_project ON database_backups(project_id, created_at DESC);
CREATE TRIGGER immutable_database_backup BEFORE UPDATE ON database_backups
WHEN OLD.manifest_json IS NOT NULL OR OLD.operation_id <> NEW.operation_id
 OR OLD.project_id <> NEW.project_id OR OLD.slug <> NEW.slug
 OR OLD.revision <> NEW.revision OR OLD.created_at <> NEW.created_at
BEGIN SELECT RAISE(ABORT,'immutable database backup'); END;
