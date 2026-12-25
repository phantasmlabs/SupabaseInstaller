CREATE TABLE cluster_alert_policy (
 project TEXT PRIMARY KEY,
 revision INTEGER NOT NULL CHECK(revision > 0),
 latency_ms INTEGER NOT NULL CHECK(latency_ms BETWEEN 0 AND 3600000),
 storage_queue INTEGER NOT NULL CHECK(storage_queue BETWEEN 0 AND 1000000),
 realtime_connections INTEGER NOT NULL CHECK(realtime_connections BETWEEN 0 AND 10000000)
);
