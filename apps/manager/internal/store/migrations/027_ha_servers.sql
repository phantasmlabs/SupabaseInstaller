-- A Server is a durable identity, independent of any running project. The
-- original claim row exists until the administrator releases its allocation.
CREATE TABLE ha_servers (
  id TEXT PRIMARY KEY REFERENCES ha_allocations(id),
  active_id TEXT UNIQUE REFERENCES ha_reservations(id) ON DELETE SET NULL,
  slug TEXT NOT NULL CHECK(length(slug) BETWEEN 1 AND 63),
  http_host TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('prepared','retired')),
  created_at_ns INTEGER NOT NULL,
  manifest_json TEXT NOT NULL CHECK(json_valid(manifest_json)),
  envelope_version INTEGER,
  nonce BLOB,
  ciphertext BLOB,
  CHECK((state='prepared' AND envelope_version IS 1 AND nonce IS NOT NULL
         AND length(nonce)=12 AND nonce<>zeroblob(12) AND ciphertext IS NOT NULL AND length(ciphertext)>16)
     OR (state='retired' AND envelope_version IS NULL AND nonce IS NULL AND ciphertext IS NULL)),
  CHECK((active_id IS NOT NULL AND active_id=id) OR (active_id IS NULL AND state='retired'))
) STRICT;

CREATE UNIQUE INDEX ha_server_slug ON ha_servers(slug) WHERE active_id IS NOT NULL;
CREATE UNIQUE INDEX ha_server_domain ON ha_servers(http_host) WHERE active_id IS NOT NULL AND http_host<>'';

-- SQLite's INSERT OR REPLACE can otherwise delete the old row without
-- invoking a DELETE trigger. A conflicting insert must affect zero rows.
CREATE TRIGGER ha_server_no_replacement
BEFORE INSERT ON ha_servers
WHEN EXISTS(SELECT 1 FROM ha_servers WHERE id=NEW.id
 OR (active_id IS NOT NULL AND (slug=NEW.slug OR (http_host<>'' AND http_host=NEW.http_host))))
BEGIN
  SELECT RAISE(IGNORE);
END;

-- Retirement is the only allowed change to an existing envelope.
CREATE TRIGGER ha_server_envelope_immutable
BEFORE UPDATE OF envelope_version,nonce,ciphertext ON ha_servers
WHEN OLD.state<>'prepared' OR NEW.state<>'retired'
BEGIN
  SELECT RAISE(ABORT,'immutable HA server credentials');
END;
CREATE TRIGGER ha_server_identity_immutable
BEFORE UPDATE OF id,slug,http_host,created_at_ns,manifest_json ON ha_servers
BEGIN
  SELECT RAISE(ABORT,'immutable HA server');
END;
CREATE TRIGGER ha_server_retirement_final
BEFORE UPDATE OF state ON ha_servers
WHEN OLD.state<>'prepared' OR NEW.state<>'retired'
BEGIN
  SELECT RAISE(ABORT,'invalid HA server transition');
END;
CREATE TRIGGER ha_server_release_names
BEFORE UPDATE OF active_id ON ha_servers
WHEN NEW.active_id IS NOT NULL OR OLD.state<>'retired' OR NOT EXISTS(
  SELECT 1 FROM ha_allocations WHERE id=OLD.id AND state='released'
)
BEGIN
  SELECT RAISE(ABORT,'HA server still owns its names');
END;
CREATE TRIGGER ha_server_before_allocation_release
BEFORE UPDATE OF state ON ha_allocations
WHEN NEW.state='released' AND EXISTS(SELECT 1 FROM ha_servers WHERE id=OLD.id AND state='prepared')
BEGIN
  SELECT RAISE(ABORT,'HA server must first be retired');
END;
CREATE TRIGGER ha_server_keep_identity
BEFORE DELETE ON ha_servers
BEGIN
  SELECT RAISE(ABORT,'HA server identity cannot be reused');
END;
