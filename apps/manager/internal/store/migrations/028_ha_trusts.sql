-- One immutable delivery identity for the three seats of a prepared Server.
-- The Server manifest already owns the seat-to-node mapping. Keep only the
-- payload digests, never the certificate bundles or their private keys.
CREATE TABLE ha_trusts (
  id TEXT PRIMARY KEY CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
  server_id TEXT NOT NULL REFERENCES ha_servers(id) CHECK(server_id<>id),
  manifest_sha256 TEXT NOT NULL CHECK(length(manifest_sha256)=64 AND manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
  state TEXT NOT NULL CHECK(state IN ('installing','installed','removing','removed')),
  created_at_ns INTEGER NOT NULL,
  updated_at_ns INTEGER NOT NULL CHECK(updated_at_ns>=created_at_ns),
  expires_at_ns INTEGER NOT NULL CHECK(expires_at_ns>created_at_ns AND expires_at_ns%1000000000=0),
  a_sha256 TEXT NOT NULL CHECK(length(a_sha256)=64 AND a_sha256 NOT GLOB '*[^0-9a-f]*'),
  b_sha256 TEXT NOT NULL CHECK(length(b_sha256)=64 AND b_sha256 NOT GLOB '*[^0-9a-f]*'),
  c_sha256 TEXT NOT NULL CHECK(length(c_sha256)=64 AND c_sha256 NOT GLOB '*[^0-9a-f]*'),
  a_state TEXT NOT NULL CHECK(a_state IN ('pending','verified','removed')),
  b_state TEXT NOT NULL CHECK(b_state IN ('pending','verified','removed')),
  c_state TEXT NOT NULL CHECK(c_state IN ('pending','verified','removed')),
  fresh_report_json TEXT NOT NULL CHECK(json_valid(fresh_report_json)),
  CHECK(state IN ('removing','removed') OR
        (updated_at_ns<expires_at_ns AND a_state<>'removed' AND b_state<>'removed' AND c_state<>'removed')),
  CHECK(state<>'installed' OR (a_state='verified' AND b_state='verified' AND c_state='verified')),
  CHECK(state<>'removed' OR (a_state='removed' AND b_state='removed' AND c_state='removed'))
) STRICT;

-- Expiration does not prove a remote copy was erased.
CREATE UNIQUE INDEX ha_trust_active_server ON ha_trusts(server_id) WHERE state<>'removed';

CREATE TRIGGER ha_trust_no_replacement
BEFORE INSERT ON ha_trusts
WHEN EXISTS(SELECT 1 FROM ha_trusts WHERE id=NEW.id OR (server_id=NEW.server_id AND state<>'removed'))
BEGIN
  SELECT RAISE(IGNORE);
END;
CREATE TRIGGER ha_trust_identity_immutable
BEFORE UPDATE OF id,server_id,manifest_sha256,created_at_ns,expires_at_ns,a_sha256,b_sha256,c_sha256,fresh_report_json ON ha_trusts
BEGIN
  SELECT RAISE(ABORT,'immutable HA trust identity');
END;
CREATE TRIGGER ha_trust_state_transition
BEFORE UPDATE ON ha_trusts
WHEN OLD.state='removed' OR NEW.updated_at_ns<OLD.updated_at_ns
 OR (OLD.state='installing' AND NEW.state='removed')
 OR (OLD.state='installed' AND NEW.state<>'removing')
 OR (OLD.state='removing' AND NEW.state NOT IN ('removing','removed'))
BEGIN
  SELECT RAISE(ABORT,'invalid HA trust transition');
END;
CREATE TRIGGER ha_trust_keep_identity
BEFORE DELETE ON ha_trusts
BEGIN
  SELECT RAISE(ABORT,'HA trust identity cannot be reused');
END;
CREATE TRIGGER ha_trust_before_server_retirement
BEFORE UPDATE OF state ON ha_servers
WHEN NEW.state='retired' AND EXISTS(SELECT 1 FROM ha_trusts WHERE server_id=OLD.id AND state<>'removed')
BEGIN
  SELECT RAISE(ABORT,'remove HA trust before retirement');
END;
