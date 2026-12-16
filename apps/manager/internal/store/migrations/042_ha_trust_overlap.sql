-- The serving identity in ha_trusts remains unique. Candidates cannot be
-- referenced by DCS, reused as a new serving identity, or silently replaced.
CREATE TABLE ha_trust_rotations (
  id TEXT PRIMARY KEY CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
  current_id TEXT NOT NULL REFERENCES ha_trusts(id) CHECK(current_id<>id),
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
  a_pin TEXT NOT NULL DEFAULT '',
  b_pin TEXT NOT NULL DEFAULT '',
  c_pin TEXT NOT NULL DEFAULT '',
  CHECK((a_pin='' AND b_pin='' AND c_pin='') OR
        (state<>'installing' AND length(a_pin)=64 AND length(b_pin)=64 AND length(c_pin)=64
         AND (a_pin||b_pin||c_pin) NOT GLOB '*[^0-9a-f]*')),
  CHECK(state<>'installed' OR (a_state='verified' AND b_state='verified' AND c_state='verified')),
  CHECK(state<>'removed' OR (a_state='removed' AND b_state='removed' AND c_state='removed'))
) STRICT;
CREATE UNIQUE INDEX ha_one_candidate ON ha_trust_rotations(current_id) WHERE state<>'removed';
CREATE TRIGGER ha_rotation_no_replacement BEFORE INSERT ON ha_trust_rotations
WHEN EXISTS(SELECT 1 FROM ha_trust_rotations WHERE id=NEW.id OR (current_id=NEW.current_id AND state<>'removed'))
 OR EXISTS(SELECT 1 FROM ha_trusts WHERE id=NEW.id)
 OR NOT EXISTS(SELECT 1 FROM ha_trusts WHERE id=NEW.current_id AND server_id=NEW.server_id
   AND manifest_sha256=NEW.manifest_sha256 AND state='installed' AND expires_at_ns<NEW.expires_at_ns)
BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER ha_rotation_protect_id BEFORE INSERT ON ha_trusts
WHEN EXISTS(SELECT 1 FROM ha_trust_rotations WHERE id=NEW.id)
BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER ha_rotation_cleanup_first BEFORE UPDATE OF state ON ha_trusts
WHEN NEW.state<>'installed' AND EXISTS(SELECT 1 FROM ha_trust_rotations WHERE current_id=OLD.id AND state<>'removed')
BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER ha_rotation_immutable BEFORE UPDATE OF id,current_id,server_id,manifest_sha256,created_at_ns,expires_at_ns,a_sha256,b_sha256,c_sha256 ON ha_trust_rotations
BEGIN SELECT RAISE(ABORT,'immutable trust rotation identity'); END;
CREATE TRIGGER ha_rotation_transition BEFORE UPDATE ON ha_trust_rotations
WHEN OLD.state='removed' OR NEW.updated_at_ns<OLD.updated_at_ns
 OR (OLD.state='removing' AND NEW.state NOT IN ('removing','removed'))
 OR (OLD.state='installing' AND NEW.state='removed')
 OR (OLD.state='installed' AND NEW.state NOT IN ('installed','removing'))
 OR ((NEW.a_pin<>OLD.a_pin OR NEW.b_pin<>OLD.b_pin OR NEW.c_pin<>OLD.c_pin)
     AND (OLD.a_pin<>'' OR OLD.state<>'installed' OR NEW.state<>'installed'))
BEGIN SELECT RAISE(ABORT,'invalid trust rotation transition'); END;
CREATE TRIGGER ha_rotation_keep_identity BEFORE DELETE ON ha_trust_rotations
BEGIN SELECT RAISE(ABORT,'trust rotation ID cannot be reused'); END;
