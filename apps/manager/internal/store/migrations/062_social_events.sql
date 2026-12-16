CREATE TABLE social_events (
  seq INTEGER PRIMARY KEY,
  scope TEXT NOT NULL,
  provider TEXT NOT NULL,
  stage TEXT NOT NULL,
  result TEXT NOT NULL,
  elapsed_ms INTEGER NOT NULL,
  occurred_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE INDEX social_events_scope ON social_events(scope,provider,seq DESC);
CREATE TRIGGER social_events_limit AFTER INSERT ON social_events BEGIN
  DELETE FROM social_events WHERE scope=NEW.scope AND provider=NEW.provider AND seq <=
    (SELECT seq FROM social_events WHERE scope=NEW.scope AND provider=NEW.provider ORDER BY seq DESC LIMIT 1 OFFSET 1000);
END;
CREATE TRIGGER social_events_drop AFTER DELETE ON social_login BEGIN
  DELETE FROM social_events WHERE scope=OLD.project_id AND 'social:'||provider=OLD.provider;
END;
CREATE TRIGGER ha_social_events_drop AFTER DELETE ON ha_social_login BEGIN
  DELETE FROM social_events WHERE scope='ha.'||OLD.server_id AND 'social:'||provider=OLD.provider;
END;
