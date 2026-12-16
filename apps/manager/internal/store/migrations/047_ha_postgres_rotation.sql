-- A pending RPC may already have reloaded SQL even if its receipt was lost.
-- Never discard the staged credentials until the entire walk is reversed.
CREATE TABLE ha_postgres_rotations (
  next_id TEXT PRIMARY KEY REFERENCES ha_trust_rotations(id),
  verified INTEGER NOT NULL DEFAULT 0 CHECK(verified BETWEEN 0 AND 9),
  pending INTEGER NOT NULL DEFAULT 0 CHECK(pending IN (-1,0,1) AND verified+pending BETWEEN 0 AND 9),
  revision INTEGER NOT NULL DEFAULT 0 CHECK(revision>=0),
  lease_until_ns INTEGER NOT NULL DEFAULT 0 CHECK(lease_until_ns>=0 AND (pending<>0 OR lease_until_ns=0))
) STRICT;
CREATE TRIGGER ha_postgres_keep_candidate BEFORE UPDATE OF state ON ha_trust_rotations
WHEN NEW.state<>'installed' AND EXISTS (
 SELECT 1 FROM ha_postgres_rotations WHERE next_id=OLD.id AND (verified<>0 OR pending<>0))
BEGIN SELECT RAISE(IGNORE); END;
