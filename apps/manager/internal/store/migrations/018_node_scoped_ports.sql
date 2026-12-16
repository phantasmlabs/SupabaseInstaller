-- Use the owning deployment, including for databases already upgraded to
-- 017. LEFT JOIN + NOT NULL makes a missing/invalid owner abort the whole
-- migration, rather than dropping its reservation or assigning it to local.
CREATE TABLE port_allocations_by_node (
  node_id TEXT NOT NULL CHECK (typeof(node_id)='text' AND length(trim(node_id)) > 0),
  port INTEGER NOT NULL,
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  kind TEXT NOT NULL,
  created_at TEXT NOT NULL,
  PRIMARY KEY(node_id, port),
  UNIQUE(project_id, kind)
);

INSERT INTO port_allocations_by_node(node_id, port, project_id, kind, created_at)
SELECT d.node_id, a.port, a.project_id, a.kind, a.created_at
FROM port_allocations a LEFT JOIN project_deployments d
  ON d.project_id=a.project_id AND d.mode IN ('standalone','ha')
  AND typeof(d.generation)='integer' AND d.generation > 0;

DROP TABLE port_allocations;
ALTER TABLE port_allocations_by_node RENAME TO port_allocations;

CREATE TABLE configuration_reservations_by_node (
  node_id TEXT NOT NULL CHECK (typeof(node_id)='text' AND length(trim(node_id)) > 0),
  generation INTEGER NOT NULL CHECK (typeof(generation)='integer' AND generation > 0),
  resource_kind TEXT NOT NULL,
  resource_key TEXT NOT NULL,
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  operation_id TEXT NOT NULL REFERENCES operations(id) ON DELETE CASCADE,
  revision INTEGER NOT NULL,
  created_at TEXT NOT NULL,
  PRIMARY KEY(node_id, resource_kind, resource_key),
  UNIQUE(project_id, operation_id, resource_kind, resource_key)
);

INSERT INTO configuration_reservations_by_node(node_id, generation, resource_kind, resource_key, project_id, operation_id, revision, created_at)
SELECT d.node_id, d.generation, r.resource_kind, r.resource_key, r.project_id, r.operation_id, r.revision, r.created_at
FROM configuration_reservations r LEFT JOIN project_deployments d
  ON d.project_id=r.project_id AND d.mode IN ('standalone','ha');

DROP TABLE configuration_reservations;
ALTER TABLE configuration_reservations_by_node RENAME TO configuration_reservations;

-- DNS is shared across nodes. The node and generation on each row also
-- bind publication and rollback to the target that acquired the reservation.
CREATE UNIQUE INDEX configuration_reserved_domain
  ON configuration_reservations(resource_key) WHERE resource_kind='domain';
