-- Handoff is possible only after all managed consumers have stopped. The
-- candidate's key files stay on the nodes, never in this journal.
ALTER TABLE ha_postgres_rotations ADD COLUMN joint INTEGER NOT NULL DEFAULT 0 CHECK(joint IN (0,1));
CREATE TABLE ha_trust_handoffs (
 current_id TEXT PRIMARY KEY REFERENCES ha_trusts(id),
 next_id TEXT NOT NULL UNIQUE REFERENCES ha_trust_rotations(id),
 run_id TEXT REFERENCES ha_dcs(id),
 hold_id TEXT,
 report_json TEXT NOT NULL CHECK(json_valid(report_json)),
 CHECK((run_id IS NULL)=(hold_id IS NULL))
) STRICT;

-- Only this exact candidate can survive erasure of the old roots.
DROP TRIGGER ha_rotation_cleanup_first;
CREATE TRIGGER ha_rotation_cleanup_first BEFORE UPDATE OF state ON ha_trusts
WHEN NEW.state<>'installed' AND EXISTS(SELECT 1 FROM ha_trust_rotations r
 WHERE r.current_id=OLD.id AND r.state<>'removed'
 AND NOT EXISTS(SELECT 1 FROM ha_trust_handoffs h WHERE h.current_id=OLD.id AND h.next_id=r.id))
BEGIN SELECT RAISE(IGNORE); END;

CREATE TRIGGER ha_handoff_pin BEFORE UPDATE ON ha_trust_rotations
WHEN EXISTS(SELECT 1 FROM ha_trust_handoffs h JOIN ha_trusts t ON t.id=h.current_id
 WHERE h.next_id=OLD.id AND t.state<>'removed')
BEGIN SELECT RAISE(IGNORE); END;

DROP TRIGGER ha_rotation_protect_id;
CREATE TRIGGER ha_rotation_protect_id BEFORE INSERT ON ha_trusts
WHEN EXISTS(SELECT 1 FROM ha_trust_rotations WHERE id=NEW.id)
 AND NOT EXISTS(SELECT 1 FROM ha_trust_handoffs h
 JOIN ha_trust_rotations r ON r.id=h.next_id AND r.current_id=h.current_id
 JOIN ha_trusts t ON t.id=h.current_id AND t.state='removed'
 WHERE h.next_id=NEW.id AND r.state='installed' AND NEW.state='installed'
 AND r.server_id=NEW.server_id AND r.manifest_sha256=NEW.manifest_sha256
 AND r.created_at_ns=NEW.created_at_ns AND r.expires_at_ns=NEW.expires_at_ns
 AND r.a_sha256=NEW.a_sha256 AND r.b_sha256=NEW.b_sha256 AND r.c_sha256=NEW.c_sha256)
BEGIN SELECT RAISE(IGNORE); END;

-- Atomically transfer ownership of the verified node files from the
-- staging record to the serving record on the last old-root receipt.
CREATE TRIGGER ha_handoff_activate AFTER UPDATE OF state ON ha_trusts
WHEN NEW.state='removed' AND EXISTS(SELECT 1 FROM ha_trust_handoffs WHERE current_id=NEW.id)
BEGIN
 INSERT INTO ha_trusts(id,server_id,manifest_sha256,state,created_at_ns,updated_at_ns,expires_at_ns,
  a_sha256,b_sha256,c_sha256,a_state,b_state,c_state,fresh_report_json)
 SELECT r.id,r.server_id,r.manifest_sha256,r.state,r.created_at_ns,r.updated_at_ns,r.expires_at_ns,
  r.a_sha256,r.b_sha256,r.c_sha256,r.a_state,r.b_state,r.c_state,h.report_json
 FROM ha_trust_rotations r JOIN ha_trust_handoffs h ON r.id=h.next_id WHERE h.current_id=NEW.id;
 SELECT CASE WHEN changes()<>1 THEN RAISE(ABORT,'trust handoff failed') END;
 UPDATE ha_trust_rotations SET state='removing' WHERE current_id=NEW.id AND state='installed';
 UPDATE ha_trust_rotations SET state='removed',a_state='removed',b_state='removed',c_state='removed'
 WHERE current_id=NEW.id AND state='removing';
 SELECT CASE WHEN changes()<>1 THEN RAISE(ABORT,'trust staging retirement failed') END;
END;

-- At the final joint checkpoint protect the staged copy until it has
-- become the serving deployment within the same transaction.
DROP TRIGGER ha_postgres_keep_candidate;
CREATE TRIGGER ha_postgres_keep_candidate BEFORE UPDATE OF state ON ha_trust_rotations
WHEN NEW.state<>'installed' AND EXISTS (
 SELECT 1 FROM ha_postgres_rotations p WHERE p.next_id=OLD.id AND (p.verified<>0 OR p.pending<>0)
 AND NOT (p.joint=1 AND p.verified=9 AND p.pending=0 AND EXISTS (
  SELECT 1 FROM ha_trust_handoffs h JOIN ha_trusts t ON t.id=h.next_id
  WHERE h.next_id=p.next_id AND t.state='installed')))
BEGIN SELECT RAISE(IGNORE); END;
