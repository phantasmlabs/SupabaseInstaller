-- An attempt owns its original reservation snapshot. Deliberately do not
-- cascade from short-lived planning leases: a remote cleanup can take longer.
CREATE TABLE ha_stages (
  id TEXT PRIMARY KEY CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
  reservation_id TEXT NOT NULL CHECK(length(reservation_id)=32 AND reservation_id NOT GLOB '*[^0-9a-f]*'),
  state TEXT NOT NULL CHECK(state IN ('staging','staged','discarding','discarded')),
  created_at_ns INTEGER NOT NULL,
  updated_at_ns INTEGER NOT NULL CHECK(updated_at_ns>=created_at_ns),
  expires_at_ns INTEGER NOT NULL CHECK(expires_at_ns>created_at_ns),
  members_json TEXT NOT NULL CHECK(json_valid(members_json) AND json_array_length(members_json)=3),
  reservation_json TEXT NOT NULL CHECK(json_valid(reservation_json)),
  -- Finalization rechecks claims against the latest sample from Begin.
  fresh_report_json TEXT NOT NULL CHECK(json_valid(fresh_report_json))
) STRICT;

CREATE UNIQUE INDEX ha_stage_active_reservation ON ha_stages(reservation_id)
  WHERE state<>'discarded';

-- Keep terminal attempts as tombstones, including their immutable identity.
CREATE TRIGGER ha_stage_identity_immutable
BEFORE UPDATE OF id,reservation_id,created_at_ns,expires_at_ns,reservation_json,fresh_report_json ON ha_stages
BEGIN
  SELECT RAISE(ABORT,'immutable HA staging identity');
END;
