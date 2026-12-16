-- Only a protected drain authorizes the matching seat's recovery.
ALTER TABLE ha_rollout_seats ADD COLUMN drained_id TEXT NOT NULL DEFAULT '';
