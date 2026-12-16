-- Planning leases are independent of projects and never create a deployment.
-- The parent owns the immutable evidence and a 15-minute wall-clock expiry.
CREATE TABLE ha_reservations (
  id TEXT PRIMARY KEY CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
  plan_json TEXT NOT NULL UNIQUE CHECK(json_valid(plan_json)),
  report_json TEXT NOT NULL CHECK(json_valid(report_json)),
  created_at_ns INTEGER NOT NULL,
  expires_at_ns INTEGER NOT NULL CHECK(expires_at_ns-created_at_ns=900000000000)
) STRICT;
CREATE INDEX ha_reservations_expiry ON ha_reservations(expires_at_ns);

CREATE TABLE ha_reserved_nodes (
  reservation_id TEXT NOT NULL REFERENCES ha_reservations(id) ON DELETE CASCADE,
  node_id TEXT NOT NULL REFERENCES managed_nodes(id),
  cores INTEGER NOT NULL CHECK(cores BETWEEN 1 AND 100000),
  memory_gib INTEGER NOT NULL CHECK(memory_gib BETWEEN 1 AND 100000),
  disk_gib INTEGER NOT NULL CHECK(disk_gib BETWEEN 1 AND 100000),
  PRIMARY KEY(reservation_id,node_id)
) STRICT;
CREATE INDEX ha_reserved_nodes_by_node ON ha_reserved_nodes(node_id);

CREATE TABLE ha_reserved_ports (
  reservation_id TEXT NOT NULL,
  node_id TEXT NOT NULL,
  port INTEGER NOT NULL CHECK(port BETWEEN 1 AND 65535),
  PRIMARY KEY(node_id,port),
  FOREIGN KEY(reservation_id,node_id) REFERENCES ha_reserved_nodes(reservation_id,node_id) ON DELETE CASCADE
) STRICT;
CREATE INDEX ha_reserved_ports_by_lease ON ha_reserved_ports(reservation_id,node_id);
