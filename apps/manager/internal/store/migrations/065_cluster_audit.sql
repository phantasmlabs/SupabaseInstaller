CREATE TABLE IF NOT EXISTS cluster_audit (
 id TEXT PRIMARY KEY, project TEXT NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL,
 started INTEGER NOT NULL, finished INTEGER, outcome TEXT NOT NULL, details TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS cluster_audit_history ON cluster_audit(project,started DESC);
CREATE TABLE IF NOT EXISTS cluster_alert_state (
 project TEXT NOT NULL, source TEXT NOT NULL, sampled INTEGER NOT NULL, alarms TEXT NOT NULL,
 PRIMARY KEY(project,source)
);
