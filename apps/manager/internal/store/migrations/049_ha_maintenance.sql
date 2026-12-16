-- Maintenance outlives the etcd run. A new hold always gets a fresh ID.
CREATE TABLE ha_maintenance (
 server_id TEXT PRIMARY KEY REFERENCES ha_servers(id),
 id TEXT NOT NULL UNIQUE CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
 run_id TEXT NOT NULL CHECK(length(run_id)=32 AND run_id NOT GLOB '*[^0-9a-f]*'),
 created_at_ns INTEGER NOT NULL
) STRICT;
