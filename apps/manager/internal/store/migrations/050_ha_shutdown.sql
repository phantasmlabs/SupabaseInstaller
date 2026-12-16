-- Holding maintenance only prevents starts. Stopping services requires a
-- second explicit authorization for this hold and the original DCS run.
ALTER TABLE ha_maintenance ADD COLUMN shutdown INTEGER NOT NULL DEFAULT 0 CHECK(shutdown IN (0,1));
