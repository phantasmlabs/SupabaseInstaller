-- Runtime provider registrations have their own lifecycle independent of
-- Compose configuration revisions and their secret rollback snapshots.
CREATE TABLE IF NOT EXISTS social_login (
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  provider TEXT NOT NULL,
  envelope_version INTEGER NOT NULL,
  nonce BLOB NOT NULL,
  ciphertext BLOB NOT NULL,
  PRIMARY KEY (project_id, provider)
);
