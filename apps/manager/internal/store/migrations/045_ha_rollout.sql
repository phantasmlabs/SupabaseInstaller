-- Preserve the intended placement even in the gap between stop and start.
CREATE TABLE ha_rollout_seats (
 server_id TEXT NOT NULL REFERENCES ha_servers(id),
 primary_id TEXT NOT NULL REFERENCES ha_primaries(id),
 seat TEXT NOT NULL CHECK(seat IN ('A','B','C')),
 name TEXT NOT NULL,
 previous TEXT NOT NULL,
 target TEXT NOT NULL CHECK(target<>previous),
 gateway INTEGER NOT NULL CHECK(gateway IN (0,1)),
 PRIMARY KEY(server_id,seat)
) STRICT;
