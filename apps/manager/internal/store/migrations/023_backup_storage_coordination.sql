-- Keep every existing local point and in-flight request uncoordinated.
ALTER TABLE database_backups ADD COLUMN coordinate_storage INTEGER NOT NULL DEFAULT 0
  CHECK (coordinate_storage IN (0,1) AND (coordinate_storage=0 OR scope='local'));

CREATE TRIGGER immutable_backup_storage_coordination BEFORE UPDATE OF coordinate_storage ON database_backups
WHEN OLD.coordinate_storage <> NEW.coordinate_storage
BEGIN SELECT RAISE(ABORT,'immutable backup storage coordination'); END;
