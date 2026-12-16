-- Explicit consent to revoke the original DCS certificate deployment.
-- This never authorizes workspace, volume, seed, envelope or allocation removal.
ALTER TABLE ha_maintenance ADD COLUMN cleanup INTEGER NOT NULL DEFAULT 0
 CHECK(cleanup IN (0,1) AND (cleanup=0 OR shutdown=1));
