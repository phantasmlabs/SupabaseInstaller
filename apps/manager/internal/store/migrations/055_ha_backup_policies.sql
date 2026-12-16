-- Desired schedules only. Applying a timer and verifying a backup are separate operations.
CREATE TABLE ha_backup_policies (
  server_id TEXT PRIMARY KEY REFERENCES ha_servers(id),
  system_id TEXT NOT NULL CHECK(length(system_id) BETWEEN 1 AND 20
    AND system_id NOT GLOB '*[^0-9]*' AND substr(system_id,1,1)<>'0'
    AND (length(system_id)<20 OR system_id<='18446744073709551615')),
  revision INTEGER NOT NULL CHECK(revision BETWEEN 1 AND 9007199254740991),
  enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
  time_utc TEXT NOT NULL CHECK(time_utc GLOB '[0-2][0-9]:[0-5][0-9]' AND time_utc<'24:00')
) STRICT;
