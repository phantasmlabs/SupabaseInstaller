-- Version 019 allowed only the read-only heartbeat. Keep its timestamp and
-- version while replacing the column's CHECK. Never copy node credentials.
CREATE TEMP TABLE prior_node_heartbeats AS
  SELECT id,last_seen_ns FROM managed_nodes WHERE last_seen_ns IS NOT NULL;
UPDATE managed_nodes SET last_seen_ns=NULL,capability_version=0 WHERE last_seen_ns IS NOT NULL;
ALTER TABLE managed_nodes DROP COLUMN capability_version;
ALTER TABLE managed_nodes ADD COLUMN capability_version INTEGER NOT NULL DEFAULT 0 CHECK (
  (capability_version=0 AND last_seen_ns IS NULL) OR
  (capability_version BETWEEN 1 AND 3 AND last_seen_ns IS NOT NULL)
);
UPDATE managed_nodes SET last_seen_ns=h.last_seen_ns,capability_version=1
  FROM prior_node_heartbeats h WHERE managed_nodes.id=h.id;
DROP TABLE prior_node_heartbeats;

-- Keep evidence of a successful remote reconcile on the Manager too.
-- An empty replacement disk cannot prove that an installation is new.
ALTER TABLE project_deployments ADD COLUMN runtime_initialized INTEGER NOT NULL DEFAULT 0
  CHECK (runtime_initialized IN (0,1));
UPDATE project_deployments SET runtime_initialized=1 WHERE node_id<>'local';

-- Missing mappings and inactive nodes retain an unusable target. A later
-- enrollment must never authorize an operation queued before activation.
CREATE VIEW project_target_state AS
SELECT p.id AS project_id, p.slug,
       CASE WHEN typeof(d.mode)='text' THEN d.mode ELSE '' END AS mode,
       CASE WHEN typeof(d.node_id)='text' THEN d.node_id ELSE '' END AS node_id,
       CASE WHEN typeof(d.generation)='integer' THEN d.generation ELSE 0 END AS generation,
       CASE WHEN d.node_id='local' THEN 0 ELSE n.generation END AS node_generation
FROM projects p
LEFT JOIN project_deployments d ON d.project_id=p.id
LEFT JOIN managed_nodes n ON n.id=d.node_id AND n.state='active';

-- Only the operation owns the snapshot. Deleting a project detaches its
-- operations but must not repoint their historical identities.
CREATE TABLE operation_targets (
  operation_id TEXT PRIMARY KEY REFERENCES operations(id) ON DELETE CASCADE,
  project_id TEXT,
  slug TEXT,
  mode TEXT,
  node_id TEXT,
  generation INTEGER,
  node_generation INTEGER
) STRICT;

INSERT INTO operation_targets(operation_id,project_id,slug,mode,node_id,generation,node_generation)
SELECT o.id,o.project_id,t.slug,t.mode,t.node_id,t.generation,t.node_generation
FROM operations o LEFT JOIN project_target_state t ON t.project_id=o.project_id;

-- Capture all admission paths in the same transaction as INSERT, including
-- configuration, Functions and ordinary installation/lifecycle commands.
CREATE TRIGGER capture_operation_target AFTER INSERT ON operations BEGIN
  INSERT INTO operation_targets(operation_id,project_id,slug,mode,node_id,generation,node_generation)
  SELECT NEW.id,NEW.project_id,t.slug,t.mode,t.node_id,t.generation,t.node_generation
  FROM (SELECT 1) LEFT JOIN project_target_state t ON t.project_id=NEW.project_id;
END;
