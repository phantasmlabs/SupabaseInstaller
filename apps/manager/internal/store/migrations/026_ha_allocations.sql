-- An allocation pins the original three sets of claims without extending the
-- lease. The immutable record remains after its active reference is released.
CREATE TABLE ha_allocations (
  id TEXT PRIMARY KEY CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
  stage_id TEXT NOT NULL UNIQUE REFERENCES ha_stages(id),
  active_reservation_id TEXT UNIQUE REFERENCES ha_reservations(id) ON DELETE RESTRICT,
  state TEXT NOT NULL CHECK(state IN ('allocated','released')),
  created_at_ns INTEGER NOT NULL,
  snapshot_json TEXT NOT NULL CHECK(json_valid(snapshot_json)),
  CHECK((state='allocated' AND active_reservation_id IS NOT NULL AND active_reservation_id=id)
     OR (state='released' AND active_reservation_id IS NULL))
) STRICT;
CREATE INDEX ha_allocations_active ON ha_allocations(created_at_ns DESC,id) WHERE state='allocated';

-- Do not derive permanent ownership from expiry timestamps or caller clocks.
CREATE VIEW ha_claims AS
SELECT r.*, (a.active_reservation_id IS NOT NULL) AS allocated
FROM ha_reservations r LEFT JOIN ha_allocations a ON a.active_reservation_id=r.id;

CREATE TRIGGER ha_allocation_identity_immutable
BEFORE UPDATE OF id,stage_id,created_at_ns,snapshot_json ON ha_allocations
BEGIN
  SELECT RAISE(ABORT,'immutable HA allocation');
END;
CREATE TRIGGER ha_allocation_release_after_cleanup
BEFORE UPDATE OF state,active_reservation_id ON ha_allocations
WHEN OLD.state<>'allocated' OR NEW.state<>'released' OR NOT EXISTS(
  SELECT 1 FROM ha_stages WHERE id=OLD.stage_id AND reservation_id=OLD.id AND state='discarded'
)
BEGIN
  SELECT RAISE(ABORT,'HA allocation cannot be released');
END;
CREATE TRIGGER ha_allocation_keep_identity
BEFORE DELETE ON ha_allocations
BEGIN
  SELECT RAISE(ABORT,'HA allocation identity cannot be reused');
END;
