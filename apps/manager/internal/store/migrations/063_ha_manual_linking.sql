ALTER TABLE ha_auth_origins ADD COLUMN manual_linking INTEGER NOT NULL DEFAULT 0 CHECK (manual_linking IN (0,1));
